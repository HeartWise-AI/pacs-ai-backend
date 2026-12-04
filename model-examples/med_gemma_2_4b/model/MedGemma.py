"""MedGemma 2 (Gemma 4) chest X-ray report generation, loaded with bitsandbytes quantization.

The same file is used by med_gemma_2_4b and med_gemma_2_26b; config.json picks the behaviour.

Two parts of MedGemma 2 are not handled by ``BitsAndBytesConfig`` in transformers 5.16.1, which only
replaces ``nn.Linear`` modules:

* The 26B MoE stores its 128 experts per layer as fused 3-D ``nn.Parameter`` tensors (about 45.6 GiB
  of its 48 GiB). They are mapped to ``"disk"`` while transformers loads the rest of the model (the
  safetensors files are only indexed, never copied), then read one expert at a time and quantized to
  NF4 on the layer's GPU by :class:`Nf4Experts`.
* The 4B (E4B) has a 5.25 GiB per-layer embedding table (PLE) that is an ``nn.Embedding`` lookup, which
  bitsandbytes does not quantize. With ``perLayerEmbeddingsOnCpu`` it is kept in host memory
  (:class:`CpuScaledEmbedding`): only the looked-up rows go to the GPU, which is how Gemma E-models are
  meant to run on small devices.

The audio encoder of the 4B is never used for chest X-rays, so it is left on disk and never loaded.
"""
from __future__ import annotations

import json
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
# Modules a chest X-ray request never runs (4B audio encoder): mapped to disk, never loaded.
UNUSED_MODULES = ("model.audio_tower", "model.embed_audio")
LANGUAGE_MODEL = "model.language_model"
PER_LAYER_EMBEDDINGS = f"{LANGUAGE_MODEL}.embed_tokens_per_layer"
NF4_BLOCKSIZE = 64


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


def _estimated_bytes(module: nn.Module, quantized_bytes: float) -> float:
    total = 0.0
    for param in module.parameters():
        total += param.numel() * (quantized_bytes if param.ndim >= 2 else 2)
    return total


def split_layers(layer_costs: list[float], devices: list, first_device_overhead: float) -> list:
    """Assign consecutive decoder layers to devices so that each device holds a similar share.

    The first device also holds the embeddings and the vision encoder (``first_device_overhead``).
    """
    if not devices:
        raise ValueError("at least one device is required")
    total = sum(layer_costs) + first_device_overhead
    target = total / len(devices)
    assignment, running = [], first_device_overhead
    for cost in layer_costs:
        index = min(int((running + cost / 2) // target), len(devices) - 1) if target else 0
        assignment.append(devices[index])
        running += cost
    return assignment


def build_device_map(model: nn.Module, devices: list, disk_modules: tuple[str, ...] = (),
                     quantized_bytes: float = 2.0) -> dict:
    """Module-level device map: embeddings, vision encoder and head on the first device, decoder
    layers split across ``devices``, ``disk_modules`` mapped to "disk"."""
    names = {name for name, _ in model.named_modules()}
    missing = [name for name in disk_modules if name not in names]
    if missing:
        raise ValueError(f"unknown modules for disk placement: {missing}")
    device_map: dict = {}

    def assign(prefix: str, module: nn.Module, device, skip: tuple[str, ...] = ()) -> None:
        for name, _ in module.named_children():
            if name not in skip:
                device_map[f"{prefix}{name}"] = device
        for name, _ in chain(module.named_parameters(recurse=False), module.named_buffers(recurse=False)):
            device_map[f"{prefix}{name}"] = device

    first = devices[0]
    language_model = model.get_submodule(LANGUAGE_MODEL)
    assign("", model, first, skip=("model",))
    assign("model.", model.model, first, skip=("language_model",))
    assign(f"{LANGUAGE_MODEL}.", language_model, first, skip=("layers",))

    overhead = sum(
        _estimated_bytes(model.get_submodule(name), 2)
        for name, device in device_map.items()
        if name in names and name not in disk_modules and name != "lm_head"  # lm_head is tied
    )
    layers = list(language_model.layers)
    costs = [_estimated_bytes(layer, quantized_bytes) for layer in layers]
    for index, (layer, device) in enumerate(zip(layers, split_layers(costs, devices, overhead))):
        prefix = f"{LANGUAGE_MODEL}.layers.{index}"
        if any(name.startswith(prefix + ".") for name in disk_modules):
            assign(prefix + ".", layer, device)
        else:
            device_map[prefix] = device
    for name in disk_modules:
        device_map[name] = "disk"
    return device_map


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
    ):
        if max_soft_tokens not in SOFT_TOKEN_BUDGETS:
            raise ValueError(f"max_soft_tokens must be one of {SOFT_TOKEN_BUDGETS}")
        self.max_soft_tokens = max_soft_tokens
        self.max_new_tokens = max_new_tokens
        self.sampling = sampling
        self.model = self._load_model(model_path, quantization, double_quant, per_layer_embeddings_on_cpu)
        self.model.eval()
        from transformers import AutoProcessor

        self.processor = AutoProcessor.from_pretrained(model_path, local_files_only=True)
        self.input_device = self.model.get_input_embeddings().weight.device

    @staticmethod
    def _load_model(model_path: str, quantization: str, double_quant: bool, ple_on_cpu: bool):
        from accelerate import init_empty_weights
        from transformers import AutoConfig, AutoModelForImageTextToText

        if not torch.cuda.is_available():
            raise RuntimeError("MedGemma 2 requires a CUDA GPU")
        devices = list(range(torch.cuda.device_count()))
        config = AutoConfig.from_pretrained(model_path, local_files_only=True)
        with init_empty_weights():
            skeleton = AutoModelForImageTextToText.from_config(config, dtype=torch.bfloat16)
        names = {name for name, _ in skeleton.named_modules()}

        disk = [name for name in UNUSED_MODULES if name in names]
        if ple_on_cpu and PER_LAYER_EMBEDDINGS in names:
            disk.append(PER_LAYER_EMBEDDINGS)
        expert_layers = []
        if quantization == "nf4":
            expert_layers = [
                index
                for index, layer in enumerate(skeleton.get_submodule(LANGUAGE_MODEL).layers)
                if hasattr(layer, "experts")
            ]
            disk += [f"{LANGUAGE_MODEL}.layers.{index}.experts" for index in expert_layers]
        quantized_bytes = {"bf16": 2.0, "int8": 1.0, "nf4": 0.5625}[quantization]
        device_map = build_device_map(skeleton, devices, tuple(disk), quantized_bytes)
        del skeleton

        model = AutoModelForImageTextToText.from_pretrained(
            model_path,
            dtype=torch.bfloat16,
            device_map=device_map,
            quantization_config=quantization_config(quantization, double_quant),
            local_files_only=True,
        )

        reader = CheckpointReader(model_path)
        try:
            language_model = model.get_submodule(LANGUAGE_MODEL)
            if PER_LAYER_EMBEDDINGS in disk:
                old = language_model.embed_tokens_per_layer
                _detach_accelerate_hook(old)
                language_model.embed_tokens_per_layer = CpuScaledEmbedding(
                    reader.tensor(f"{PER_LAYER_EMBEDDINGS}.weight"), old.scalar_embed_scale
                )
            for index in expert_layers:
                prefix = f"{LANGUAGE_MODEL}.layers.{index}"
                layer = language_model.layers[index]
                _detach_accelerate_hook(layer.experts)
                layer.experts = Nf4Experts.from_weights(
                    reader.slice(f"{prefix}.experts.gate_up_proj"),
                    reader.slice(f"{prefix}.experts.down_proj"),
                    layer.experts.act_fn,
                    device=torch.device("cuda", device_map[f"{prefix}.router"]),
                    double_quant=double_quant,
                )
        finally:
            reader.close()
        torch.cuda.empty_cache()
        return model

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
