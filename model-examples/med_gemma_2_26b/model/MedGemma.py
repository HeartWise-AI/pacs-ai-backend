"""MedGemma 2 (Gemma 4) chest X-ray report generation, loaded with bitsandbytes quantization.

The same file is used by med_gemma_2_4b and med_gemma_2_26b; config.json picks the behaviour.

Two parts of MedGemma 2 are not handled by ``BitsAndBytesConfig`` in transformers 5.16.1, which only
replaces ``nn.Linear`` modules:

* The 26B MoE stores its 128 experts per layer as fused 3-D ``nn.Parameter`` tensors (about 45.6 GiB
  of its 48 GiB). Its decoder layers are built with :class:`ExpertsPlaceholder` so transformers skips
  those tensors, then each expert is read from the safetensors files and quantized to NF4 on its
  layer's GPU by :class:`Nf4Experts`. Nothing is mapped to "disk" or "cpu".
* The 4B (E4B) has a 5.25 GiB per-layer embedding table (PLE) that is an ``nn.Embedding`` lookup, which
  bitsandbytes does not quantize. With ``perLayerEmbeddingsOnCpu`` it is kept in host memory
  (:class:`CpuScaledEmbedding`): only the looked-up rows go to the GPU, which is how Gemma E-models are
  meant to run on small devices.

Placement (:func:`plan_placement`): every decoder layer is one device-map entry on one GPU (its
quantized experts and its ``layer_scalar`` included), the embeddings, vision encoder and head are on
the first GPU, and the planned weight bytes per GPU (at their quantized sizes) must fit in the GPU's
budget (:func:`gpu_budgets`), or loading fails with :class:`GpuMemoryError`. With
``splitAcrossGpus`` the layers are split across every visible GPU; otherwise only the first is used.

The audio encoder of the 4B is never used for chest X-rays, so it is not built and never loaded.
"""
from __future__ import annotations

import json
import logging
import re
from contextlib import contextmanager
from dataclasses import dataclass, field
from itertools import chain
from pathlib import Path

import numpy as np
import torch
from PIL import Image
from torch import nn

QUANTIZATION_MODES = ("bf16", "int8", "nf4")
SOFT_TOKEN_BUDGETS = (70, 140, 280, 560, 1120)
# MedGemma 2 single 2-D images were trained and evaluated at the 1,120 soft-token budget (model card).
DEFAULT_MAX_SOFT_TOKENS = 1120
DEFAULT_MAX_NEW_TOKENS = 2000
# Model-card sampling (Gemma 4 defaults). Used only when config.json sets "sampling": true.
CARD_SAMPLING = {"temperature": 1.0, "top_p": 0.95, "top_k": 64}
# Kept in BF16: the output head (tied to the input embedding), the vision encoder and its projection,
# and the MoE router, whose top-k choice is sensitive to small errors. Patterns follow
# transformers' should_convert_module (matched from the start of the module name).
NOT_QUANTIZED = ("lm_head", "model.vision_tower", "model.embed_vision", r".*\.router")
# Modules a chest X-ray request never runs (4B audio encoder): not built, their weights are skipped.
UNUSED_MODULES = ("model.audio_tower", "model.embed_audio")
LANGUAGE_MODEL = "model.language_model"
PER_LAYER_EMBEDDINGS = f"{LANGUAGE_MODEL}.embed_tokens_per_layer"
NF4_BLOCKSIZE = 64
MIB = 2**20
# GPU memory kept free for activations, the KV cache and the CUDA context; the rest is the weight budget.
# The first GPU also runs the vision encoder on 1,120 soft tokens (10,080 patches) and the prefill.
# Measured on the 26B NF4 at 1,120 image tokens: see README "GPU memory".
FIRST_GPU_RESERVE_MIB = 3072
OTHER_GPU_RESERVE_MIB = 1536


def quantization_config(quantization: str, double_quant: bool = False):
    """Return the transformers quantization config for a config.json ``quantization`` value."""
    if quantization not in QUANTIZATION_MODES:
        raise ValueError(f"quantization must be one of {QUANTIZATION_MODES}, got {quantization!r}")
    if quantization == "bf16":
        return None
    from transformers import BitsAndBytesConfig

    # fp32_cpu_offload only allows "disk"/"cpu" entries in the device map; nothing quantizable is
    # placed there (they are the MoE experts, the PLE table and unused audio modules).
    common = {"llm_int8_skip_modules": list(NOT_QUANTIZED), "llm_int8_enable_fp32_cpu_offload": True}
    if quantization == "int8":
        # bitsandbytes 0.50 logs "inputs will be cast from torch.bfloat16 to float16" on every int8 matmul
        # (about 300 lines per generated token with the 4B); the cast is expected, the log is not.
        logging.getLogger("bitsandbytes.autograd._functions").setLevel(logging.ERROR)
        return BitsAndBytesConfig(load_in_8bit=True, **common)
    return BitsAndBytesConfig(
        load_in_4bit=True,
        bnb_4bit_quant_type="nf4",
        bnb_4bit_compute_dtype=torch.bfloat16,
        bnb_4bit_use_double_quant=double_quant,
        **common,
    )


def generation_kwargs(max_new_tokens: int, sampling: bool = False) -> dict:
    """Greedy decoding unless sampling is enabled.

    generation_config.json of both checkpoints sets do_sample=true, so greedy decoding must be
    requested explicitly.
    """
    kwargs = {"max_new_tokens": max_new_tokens, "do_sample": bool(sampling)}
    if sampling:
        kwargs.update(CARD_SAMPLING)
    return kwargs


def build_messages(prompt: str, image: Image.Image | None) -> list[dict]:
    """One user turn; the image comes before the text (model card best practice)."""
    content = []
    if image is not None:
        content.append({"type": "image", "image": image})
    content.append({"type": "text", "text": prompt})
    return [{"role": "user", "content": content}]


def rescale_to_uint8(image: Image.Image) -> Image.Image:
    """Min-max rescale to 0-255, unchanged from MedGemma 1.5."""
    img_array = np.array(image, dtype=np.float32)
    img_min, img_max = img_array.min(), img_array.max()
    if img_max > img_min:
        img_array = (img_array - img_min) / (img_max - img_min) * 255
    return Image.fromarray(img_array.astype(np.uint8))


class GpuMemoryError(RuntimeError):
    """The model does not fit in the visible GPUs. Raised instead of offloading anything to disk or CPU."""


class ExpertsPlaceholder(nn.Module):
    """Stands in for Gemma4TextExperts while transformers loads the 26B.

    The fused expert tensors are then not loaded at all (no parameter to load them into),
    so every decoder layer stays one device-map entry on one GPU and nothing is mapped to "disk"; the
    experts are read from the safetensors files afterwards and quantized by :class:`Nf4Experts` on
    their layer's GPU.
    """

    _keys_to_ignore_on_load_unexpected = [r"\.experts\.(gate_up_proj|down_proj)$"]
    # Nothing to initialize (Gemma4PreTrainedModel._init_weights would look for the fused tensors).
    _is_hf_initialized = True

    def __init__(self, config):
        super().__init__()
        self.num_experts = config.num_experts
        self.hidden_dim = config.hidden_size
        self.intermediate_dim = config.moe_intermediate_size
        from transformers.activations import ACT2FN

        self.act_fn = ACT2FN[config.hidden_activation]

    @property
    def expert_parameters(self) -> int:
        return self.num_experts * 3 * self.intermediate_dim * self.hidden_dim

    def forward(self, *args, **kwargs):
        raise RuntimeError("MoE experts were not quantized after loading")


@contextmanager
def experts_not_loaded():
    """Build Gemma 4 decoder layers with :class:`ExpertsPlaceholder` instead of the fused BF16 experts."""
    from transformers.models.gemma4 import modeling_gemma4

    original = modeling_gemma4.Gemma4TextExperts
    modeling_gemma4.Gemma4TextExperts = ExpertsPlaceholder
    try:
        yield
    finally:
        modeling_gemma4.Gemma4TextExperts = original


def bytes_per_weight(quantization: str, double_quant: bool = False) -> float:
    """Bytes per weight of a quantized matrix, including the bitsandbytes scales.

    int8 (LLM.int8): one byte per weight (+ one fp32 scale per output row, added by the caller).
    nf4: half a byte per weight + one absmax per 64-weight block: fp32 (4/64), or with double
    quantization one byte per block plus an fp32 constant per 256 blocks (1/64 + 4/16384).
    """
    if quantization == "bf16":
        return 2.0
    if quantization == "int8":
        return 1.0
    if quantization == "nf4":
        return 0.5 + (1 / NF4_BLOCKSIZE + 4 / (NF4_BLOCKSIZE * 256) if double_quant else 4 / NF4_BLOCKSIZE)
    raise ValueError(f"quantization must be one of {QUANTIZATION_MODES}, got {quantization!r}")


def module_bytes(module: nn.Module, prefix: str, quantization: str, double_quant: bool = False) -> float:
    """GPU bytes of ``module`` once loaded: quantized ``nn.Linear`` weights at their quantized size
    (``NOT_QUANTIZED`` modules stay BF16), MoE experts at NF4 size, every other tensor at its dtype size."""
    from transformers.quantizers.quantizers_utils import should_convert_module

    per_weight = bytes_per_weight(quantization, double_quant)
    total = 0.0
    for name, sub in module.named_modules(prefix=prefix):
        if isinstance(sub, ExpertsPlaceholder):
            total += sub.expert_parameters * bytes_per_weight("nf4", double_quant)
        quantized = (
            quantization != "bf16" and isinstance(sub, nn.Linear)
            and should_convert_module(name, list(NOT_QUANTIZED))
        )
        for tensor_name, tensor in chain(sub.named_parameters(recurse=False), sub.named_buffers(recurse=False)):
            if quantized and tensor_name == "weight":
                total += tensor.numel() * per_weight
                if quantization == "int8":
                    total += tensor.shape[0] * 4
            else:
                total += tensor.numel() * tensor.element_size()
    return total


def split_layers(layer_costs: list[float], budgets: list[float], first_device_overhead: float) -> list[int]:
    """Assign consecutive decoder layers to devices (returned as indices into ``budgets``).

    Each device gets a share of the model proportional to its budget (the first device also holds the
    embeddings and the vision encoder, ``first_device_overhead``). If that leaves a device over its
    budget, the layers are packed device by device instead. Raises :class:`GpuMemoryError` when the
    model does not fit; nothing is ever placed on the CPU or on disk.
    """
    if not budgets:
        raise GpuMemoryError("no GPU is visible")
    total = sum(layer_costs) + first_device_overhead

    def loads(assignment: list[int]) -> list[float]:
        used = [0.0] * len(budgets)
        used[0] += first_device_overhead
        for index, cost in zip(assignment, layer_costs):
            used[index] += cost
        return used

    def fits(assignment: list[int]) -> bool:
        return all(used <= budget for used, budget in zip(loads(assignment), budgets))

    # Proportional, contiguous: layer i goes to the device whose share contains the layer's midpoint.
    bounds = [total * sum(budgets[: k + 1]) / sum(budgets) for k in range(len(budgets))] if sum(budgets) > 0 else []
    proportional, running = [], first_device_overhead
    for cost in layer_costs:
        midpoint = running + cost / 2
        index = next((k for k, bound in enumerate(bounds) if midpoint <= bound), len(budgets) - 1)
        proportional.append(index)
        running += cost
    if fits(proportional):
        return proportional

    packed, index, used = [], 0, first_device_overhead
    for cost in layer_costs:
        while index < len(budgets) and used + cost > budgets[index]:
            index += 1
            used = 0.0
        if index == len(budgets):
            break
        packed.append(index)
        used += cost
    if len(packed) == len(layer_costs) and fits(packed):
        return packed

    raise GpuMemoryError(
        f"MedGemma needs {total / MIB:,.0f} MiB of weights but the {len(budgets)} visible GPU(s) have "
        f"{', '.join(f'{b / MIB:,.0f}' for b in budgets)} MiB available after the activation reserve. "
        "Free GPU memory, expose another GPU, or use a smaller quantization; nothing is offloaded to disk."
    )


@dataclass
class Placement:
    """Where each module goes, and the planned weight bytes per device (activation reserve excluded)."""

    device_map: dict
    devices: list
    budgets: list[float]
    planned_bytes: list[float]
    layer_devices: list = field(default_factory=list)


def plan_placement(model: nn.Module, devices: list, budgets: list[float], quantization: str,
                   double_quant: bool = False, split: bool = True, offloaded: tuple[str, ...] = ()) -> Placement:
    """Module-level device map with every decoder layer as one entry on one GPU.

    Embeddings, vision encoder, final norm and head go on the first device; decoder layers are split
    across ``devices`` (or all on the first one with ``split=False``) within ``budgets`` bytes each.
    ``offloaded`` modules (the 4B per-layer embedding table, replaced by a host-memory lookup right after
    loading) are mapped to "disk" so that transformers does not load them. Raises :class:`GpuMemoryError`
    if the weights do not fit.
    """
    if len(devices) != len(budgets):
        raise ValueError("one budget per device is required")
    if not split:
        devices, budgets = devices[:1], budgets[:1]
    names = {name for name, _ in model.named_modules()}
    missing = [name for name in offloaded if name not in names]
    if missing:
        raise ValueError(f"unknown modules for offloading: {missing}")
    tied = bool(getattr(model.config.get_text_config(), "tie_word_embeddings", False))
    language_model = model.get_submodule(LANGUAGE_MODEL)

    first = devices[0]
    device_map: dict = {}
    overhead = 0.0

    def assign_children(prefix: str, module: nn.Module, skip: str | None) -> None:
        nonlocal overhead
        for name, child in module.named_children():
            full = f"{prefix}{name}"
            if name == skip or full in offloaded:
                continue
            device_map[full] = first
            if not (tied and full == "lm_head"):  # tied to the input embedding: no extra memory
                overhead += module_bytes(child, full, quantization, double_quant)
        for name, tensor in chain(module.named_parameters(recurse=False), module.named_buffers(recurse=False)):
            device_map[f"{prefix}{name}"] = first
            overhead += tensor.numel() * tensor.element_size()

    assign_children("", model, "model")
    assign_children("model.", model.model, "language_model")
    assign_children(f"{LANGUAGE_MODEL}.", language_model, "layers")

    layers = list(language_model.layers)
    costs = [
        module_bytes(layer, f"{LANGUAGE_MODEL}.layers.{index}", quantization, double_quant)
        for index, layer in enumerate(layers)
    ]
    assignment = split_layers(costs, budgets, overhead)
    planned = [0.0] * len(devices)
    planned[0] += overhead
    for index, (cost, device_index) in enumerate(zip(costs, assignment)):
        device_map[f"{LANGUAGE_MODEL}.layers.{index}"] = devices[device_index]
        planned[device_index] += cost
    for name in offloaded:
        device_map[name] = "disk"
    return Placement(device_map, list(devices), list(budgets), planned, [devices[i] for i in assignment])


def gpu_budgets(free_total: list[tuple[int, int]], max_gpu_memory_mib: int | None = None,
                first_reserve_mib: int = FIRST_GPU_RESERVE_MIB,
                other_reserve_mib: int = OTHER_GPU_RESERVE_MIB) -> list[float]:
    """Weight budget per GPU, in bytes: free memory (capped at ``max_gpu_memory_mib``) minus the
    reserve for activations and the KV cache (larger on the first GPU, which runs the vision encoder)."""
    budgets = []
    for index, (free, total) in enumerate(free_total):
        usable = min(free, total)
        if max_gpu_memory_mib is not None:
            usable = min(usable, max_gpu_memory_mib * MIB)
        reserve = (first_reserve_mib if index == 0 else other_reserve_mib) * MIB
        budgets.append(max(usable - reserve, 0.0))
    return budgets


def visible_gpus() -> list[tuple[int, tuple[int, int]]]:
    """(index, (free bytes, total bytes)) of every visible GPU."""
    return [(index, torch.cuda.mem_get_info(index)) for index in range(torch.cuda.device_count())]


def check_placement(model: nn.Module, allowed_meta: tuple[str, ...] = ()) -> dict:
    """Fail loudly if a weight was left on the meta device or a decoder layer spans several devices.

    Returns the device of each decoder layer.
    """
    meta = [
        name for name, tensor in chain(model.named_parameters(), model.named_buffers())
        if tensor.device.type == "meta" and not name.startswith(allowed_meta)
    ]
    if meta:
        raise GpuMemoryError(f"{len(meta)} weights were not loaded (meta device), e.g. {meta[:3]}")
    layer_devices = {}
    for index, layer in enumerate(model.get_submodule(LANGUAGE_MODEL).layers):
        devices = {t.device for t in chain(layer.parameters(), layer.buffers()) if t.device.type != "meta"}
        if len(devices) != 1 or next(iter(devices)).type != "cuda":
            raise GpuMemoryError(f"decoder layer {index} is on {sorted(map(str, devices))}, expected one GPU")
        layer_devices[index] = next(iter(devices))
    return layer_devices


class CheckpointReader:
    """Read named tensors (or one slice of them) straight from the safetensors files."""

    def __init__(self, model_path: str | Path):
        self.model_path = Path(model_path)
        index = self.model_path / "model.safetensors.index.json"
        if index.is_file():
            self.weight_map = json.loads(index.read_text(encoding="utf-8"))["weight_map"]
        else:
            from safetensors import safe_open

            single = self.model_path / "model.safetensors"
            with safe_open(single, framework="pt") as handle:
                self.weight_map = dict.fromkeys(handle.keys(), "model.safetensors")
        self._handles = {}

    def _handle(self, key: str):
        from safetensors import safe_open

        filename = self.weight_map[key]
        if filename not in self._handles:
            self._handles[filename] = safe_open(self.model_path / filename, framework="pt")
        return self._handles[filename]

    def tensor(self, key: str) -> torch.Tensor:
        return self._handle(key).get_tensor(key)

    def slice(self, key: str):
        return self._handle(key).get_slice(key)

    def close(self) -> None:
        self._handles.clear()


class CpuScaledEmbedding(nn.Module):
    """Gemma 4 scaled embedding lookup executed in host memory; the rows are moved to the caller's device."""

    def __init__(self, weight: torch.Tensor, embed_scale: float):
        super().__init__()
        self.weight = nn.Parameter(weight.to("cpu"), requires_grad=False)
        self.scalar_embed_scale = embed_scale
        # Same rounding as Gemma4TextScaledWordEmbedding: fp32 scale cast to the weight dtype.
        self.register_buffer("embed_scale", torch.tensor(embed_scale), persistent=False)

    def forward(self, input_ids: torch.Tensor) -> torch.Tensor:
        rows = nn.functional.embedding(input_ids.to(self.weight.device), self.weight)
        return (rows * self.embed_scale.to(self.weight.dtype)).to(input_ids.device)


class Nf4Experts(nn.Module):
    """Drop-in replacement for Gemma4TextExperts with every expert matrix stored in NF4.

    Each expert is quantized on its own, so a forward pass only touches the selected experts
    (``bnb.matmul_4bit``: a 4-bit GEMV for one token, dequantize-and-matmul for a prompt).
    """

    def __init__(self, num_experts: int, act_fn, gate_up, down):
        super().__init__()
        self.num_experts = num_experts
        self.act_fn = act_fn
        self.register_buffer("gate_up_packed", gate_up[0], persistent=False)
        self.register_buffer("down_packed", down[0], persistent=False)
        self.gate_up_states = gate_up[1]
        self.down_states = down[1]

    @staticmethod
    def _quantize(tensor_slices, num_experts: int, device, double_quant: bool):
        import bitsandbytes.functional as F

        packed, states = None, []
        for expert in range(num_experts):
            weight = tensor_slices(expert).to(device=device, dtype=torch.bfloat16).contiguous()
            data, state = F.quantize_4bit(
                weight, blocksize=NF4_BLOCKSIZE, compress_statistics=double_quant, quant_type="nf4"
            )
            if packed is None:
                packed = torch.empty((num_experts, *data.shape), dtype=data.dtype, device=device)
            packed[expert].copy_(data)
            states.append(state)
            del weight, data
        return packed, states

    @classmethod
    def from_weights(cls, gate_up_proj, down_proj, act_fn, device, double_quant: bool = False):
        """``gate_up_proj``/``down_proj`` are [experts, out, in] tensors or safetensors slices."""
        num_experts = gate_up_proj.get_shape()[0] if hasattr(gate_up_proj, "get_shape") else gate_up_proj.shape[0]
        gate_up = cls._quantize(lambda e: gate_up_proj[e], num_experts, device, double_quant)
        down = cls._quantize(lambda e: down_proj[e], num_experts, device, double_quant)
        return cls(num_experts, act_fn, gate_up, down)

    def expert_weight(self, name: str, expert: int) -> torch.Tensor:
        """Dequantized BF16 weight of one expert (tests and debugging)."""
        import bitsandbytes.functional as F

        packed = getattr(self, f"{name}_packed")[expert]
        return F.dequantize_4bit(packed, getattr(self, f"{name}_states")[expert])

    def forward(self, hidden_states: torch.Tensor, top_k_index: torch.Tensor,
                top_k_weights: torch.Tensor) -> torch.Tensor:
        import bitsandbytes as bnb

        # Same routing loop as Gemma4TextExperts (eager), with 4-bit weights.
        final_hidden_states = torch.zeros_like(hidden_states)
        with torch.no_grad():
            expert_mask = torch.nn.functional.one_hot(top_k_index, num_classes=self.num_experts)
            expert_mask = expert_mask.permute(2, 1, 0)
            expert_hit = torch.greater(expert_mask.sum(dim=(-1, -2)), 0).nonzero()

        for expert_idx in expert_hit:
            expert = int(expert_idx[0])
            top_k_pos, token_idx = torch.where(expert_mask[expert])
            current_state = hidden_states[token_idx]
            gate, up = bnb.matmul_4bit(
                current_state, self.gate_up_packed[expert].t(), quant_state=self.gate_up_states[expert]
            ).chunk(2, dim=-1)
            current_hidden_states = self.act_fn(gate) * up
            current_hidden_states = bnb.matmul_4bit(
                current_hidden_states, self.down_packed[expert].t(), quant_state=self.down_states[expert]
            )
            current_hidden_states = current_hidden_states * top_k_weights[token_idx, top_k_pos, None]
            final_hidden_states.index_add_(0, token_idx, current_hidden_states.to(final_hidden_states.dtype))
        return final_hidden_states


@contextmanager
def _no_change():
    yield


@contextmanager
def _ignore_unused_checkpoint_keys():
    """Do not report the checkpoint tensors that are deliberately not loaded as unexpected keys: the audio
    encoder (not built, see ``_load_model``) and the fused MoE experts (quantized after loading)."""
    from transformers.models.gemma4.modeling_gemma4 import Gemma4ForConditionalGeneration

    original = Gemma4ForConditionalGeneration._keys_to_ignore_on_load_unexpected
    Gemma4ForConditionalGeneration._keys_to_ignore_on_load_unexpected = list(original or []) + [
        rf"^{re.escape(name)}\." for name in UNUSED_MODULES
    ] + ExpertsPlaceholder._keys_to_ignore_on_load_unexpected
    try:
        yield
    finally:
        Gemma4ForConditionalGeneration._keys_to_ignore_on_load_unexpected = original


def _detach_accelerate_hook(module: nn.Module) -> None:
    from accelerate.hooks import remove_hook_from_module

    remove_hook_from_module(module, recurse=True)


class MedGemma:
    def __init__(
        self,
        model_path: str,
        quantization: str = "bf16",
        double_quant: bool = False,
        per_layer_embeddings_on_cpu: bool = False,
        max_soft_tokens: int = DEFAULT_MAX_SOFT_TOKENS,
        max_new_tokens: int = DEFAULT_MAX_NEW_TOKENS,
        sampling: bool = False,
        split_across_gpus: bool = False,
        max_gpu_memory_mib: int | None = None,
    ):
        if max_soft_tokens not in SOFT_TOKEN_BUDGETS:
            raise ValueError(f"max_soft_tokens must be one of {SOFT_TOKEN_BUDGETS}")
        self.max_soft_tokens = max_soft_tokens
        self.max_new_tokens = max_new_tokens
        self.sampling = sampling
        self.model, self.placement = self._load_model(
            model_path, quantization, double_quant, per_layer_embeddings_on_cpu, split_across_gpus,
            max_gpu_memory_mib,
        )
        self.model.eval()
        from transformers import AutoProcessor

        self.processor = AutoProcessor.from_pretrained(model_path, local_files_only=True)
        self.input_device = self.model.get_input_embeddings().weight.device

    @staticmethod
    def _load_model(model_path: str, quantization: str, double_quant: bool, ple_on_cpu: bool,
                    split: bool, max_gpu_memory_mib: int | None):
        from accelerate import init_empty_weights
        from transformers import AutoConfig, AutoModelForImageTextToText

        if not torch.cuda.is_available():
            raise RuntimeError("MedGemma 2 requires a CUDA GPU")
        config = AutoConfig.from_pretrained(model_path, local_files_only=True)
        # The audio encoder (4B) is never used for chest X-rays: build the model without it, so its
        # checkpoint weights are skipped instead of being mapped to disk.
        config.audio_config = None
        quantize_experts = quantization == "nf4" and getattr(config.get_text_config(), "enable_moe_block", False)
        experts_context = experts_not_loaded if quantize_experts else _no_change

        with experts_context(), init_empty_weights():
            skeleton = AutoModelForImageTextToText.from_config(config, dtype=torch.bfloat16)
        names = {name for name, _ in skeleton.named_modules()}
        offloaded = (PER_LAYER_EMBEDDINGS,) if ple_on_cpu and PER_LAYER_EMBEDDINGS in names else ()
        if split and getattr(config.get_text_config(), "num_kv_shared_layers", 0):
            raise ValueError("this model shares KV states across layers; it cannot be split across GPUs")

        gpus = visible_gpus()
        devices = [device for device, _ in gpus]
        budgets = gpu_budgets([memory for _, memory in gpus], max_gpu_memory_mib)
        placement = plan_placement(skeleton, devices, budgets, quantization, double_quant, split, offloaded)
        del skeleton
        gib = 2**30
        for device, planned, budget in zip(placement.devices, placement.planned_bytes, placement.budgets):
            layers = [i for i, d in enumerate(placement.layer_devices) if d == device]
            span = f"layers {layers[0]}-{layers[-1]}" if layers else "no decoder layers"
            print(f"MedGemma placement: cuda:{device} {planned / gib:.2f} GiB of weights planned "
                  f"(budget {budget / gib:.2f} GiB), {span}")

        with experts_context(), _ignore_unused_checkpoint_keys():
            model = AutoModelForImageTextToText.from_pretrained(
                model_path,
                config=config,
                dtype=torch.bfloat16,
                device_map=placement.device_map,
                quantization_config=quantization_config(quantization, double_quant),
                local_files_only=True,
            )

        reader = CheckpointReader(model_path)
        try:
            language_model = model.get_submodule(LANGUAGE_MODEL)
            if offloaded:
                old = language_model.embed_tokens_per_layer
                _detach_accelerate_hook(old)
                language_model.embed_tokens_per_layer = CpuScaledEmbedding(
                    reader.tensor(f"{PER_LAYER_EMBEDDINGS}.weight"), old.scalar_embed_scale
                )
            for index, layer in enumerate(language_model.layers):
                if not isinstance(getattr(layer, "experts", None), ExpertsPlaceholder):
                    continue
                prefix = f"{LANGUAGE_MODEL}.layers.{index}"
                layer.experts = Nf4Experts.from_weights(
                    reader.slice(f"{prefix}.experts.gate_up_proj"),
                    reader.slice(f"{prefix}.experts.down_proj"),
                    layer.experts.act_fn,
                    device=torch.device("cuda", placement.device_map[prefix]),
                    double_quant=double_quant,
                )
        finally:
            reader.close()
        torch.cuda.empty_cache()
        # transformers only records the map when it dispatches across several devices.
        model.hf_device_map = {**placement.device_map, **(getattr(model, "hf_device_map", None) or {})}
        for name in offloaded:  # replaced by the host-memory lookup above
            model.hf_device_map[name] = "cpu"
        check_placement(model, allowed_meta=offloaded)
        for device, budget in zip(placement.devices, placement.budgets):
            used = torch.cuda.memory_allocated(device)
            print(f"MedGemma loaded: cuda:{device} {used / gib:.2f} GiB allocated (budget {budget / gib:.2f} GiB)")
            if used > budget:
                raise GpuMemoryError(
                    f"cuda:{device} holds {used / gib:.2f} GiB of weights, over its {budget / gib:.2f} GiB budget"
                )
        return model, placement

    def generation_kwargs(self) -> dict:
        return generation_kwargs(self.max_new_tokens, self.sampling)

    def processor_kwargs(self) -> dict:
        # A new dict on every call: apply_chat_template adds keys to the dict it is given.
        return {"max_soft_tokens": self.max_soft_tokens}

    def generate(self, prompt: str = "Describe this image", image: Image.Image | None = None,
                 max_new_tokens: int | None = None) -> str:
        if image is not None:
            image = rescale_to_uint8(image)
        inputs = self.processor.apply_chat_template(
            build_messages(prompt, image),
            add_generation_prompt=True,
            tokenize=True,
            return_dict=True,
            return_tensors="pt",
            enable_thinking=False,
            processor_kwargs=self.processor_kwargs(),
        ).to(self.input_device, dtype=torch.bfloat16)

        input_len = inputs["input_ids"].shape[-1]
        kwargs = self.generation_kwargs()
        if max_new_tokens is not None:
            kwargs["max_new_tokens"] = max_new_tokens
        with torch.inference_mode():
            generation = self.model.generate(**inputs, **kwargs)
            generation = generation[0][input_len:]

        return self.processor.decode(generation, skip_special_tokens=True).strip()
