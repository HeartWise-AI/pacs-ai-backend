"""Device placement: no disk/meta entries for the 26B, every decoder layer (experts and layer_scalar
included) on exactly one GPU, and per-GPU weight budgets honoured for one and two 24 GB cards.

Runs on CPU with a tiny Gemma 4 built on the meta device; no weights and no GPU are needed.
"""
import json
import sys
from pathlib import Path

import pytest
import torch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import medgemma_settings  # noqa: E402
from model.MedGemma import (  # noqa: E402
    FIRST_GPU_RESERVE_MIB,
    LANGUAGE_MODEL,
    MIB,
    OTHER_GPU_RESERVE_MIB,
    PER_LAYER_EMBEDDINGS,
    ExpertsPlaceholder,
    GpuMemoryError,
    bytes_per_weight,
    check_placement,
    experts_not_loaded,
    gpu_budgets,
    module_bytes,
    plan_placement,
    split_layers,
)
from utils.http_utils import Config  # noqa: E402

GIB = 2**30
# Free/total memory reported by torch.cuda.mem_get_info on the MHI cards with nothing else running
# (A5000 24,564 MiB and RTX 3090 24,576 MiB total, minus about 500 MiB of CUDA context).
MHI_CARD = (24_064 * MIB, 24_564 * MIB)
NUM_LAYERS = 6


def tiny_gemma4(moe: bool, placeholder_experts: bool | None = None):
    from accelerate import init_empty_weights
    from transformers import AutoModelForImageTextToText
    from transformers.models.gemma4.configuration_gemma4 import Gemma4Config

    text = {
        "hidden_size": 64, "intermediate_size": 128, "num_hidden_layers": NUM_LAYERS, "num_attention_heads": 2,
        "num_key_value_heads": 1, "head_dim": 32, "global_head_dim": 32, "vocab_size": 128,
        "hidden_size_per_layer_input": 0 if moe else 8, "vocab_size_per_layer_input": 128,
        "layer_types": ["sliding_attention", "full_attention"] * (NUM_LAYERS // 2), "sliding_window": 16,
        "num_kv_shared_layers": 0,
    }
    if moe:
        text.update({"enable_moe_block": True, "num_experts": 4, "top_k_experts": 2, "moe_intermediate_size": 32})
    vision = {"hidden_size": 32, "intermediate_size": 64, "num_hidden_layers": 1, "num_attention_heads": 2,
              "num_key_value_heads": 2, "head_dim": 16, "global_head_dim": 16}
    config = Gemma4Config(text_config=text, vision_config=vision, audio_config=None)
    if placeholder_experts is None:
        placeholder_experts = moe
    if placeholder_experts:
        with experts_not_loaded(), init_empty_weights():
            return AutoModelForImageTextToText.from_config(config, dtype=torch.bfloat16)
    with init_empty_weights():
        return AutoModelForImageTextToText.from_config(config, dtype=torch.bfloat16)


def layer_key(index: int) -> str:
    return f"{LANGUAGE_MODEL}.layers.{index}"


@pytest.mark.parametrize("devices", [[0], [0, 1]])
def test_moe_device_map_has_no_disk_or_meta_and_keeps_each_layer_whole(devices):
    from transformers.integrations.accelerate import expand_device_map

    model = tiny_gemma4(moe=True)
    placement = plan_placement(model, devices, [GIB] * len(devices), "nf4", double_quant=True, split=True)
    device_map = placement.device_map

    assert set(device_map.values()) == set(devices)  # no "disk", "cpu" or "meta"
    modules = dict(model.named_modules())
    assert all(key in modules for key in device_map)  # no parameter/buffer keys (layer_scalar)
    for index in range(NUM_LAYERS):
        # One entry per layer: its experts, router and layer_scalar follow the layer.
        assert not [key for key in device_map if key.startswith(layer_key(index) + ".")]
        assert isinstance(modules[layer_key(index) + ".experts"], ExpertsPlaceholder)

    expanded = expand_device_map(device_map, model.state_dict().keys())
    assert set(model.state_dict()) <= set(expanded)
    for index in range(NUM_LAYERS):
        assert expanded[layer_key(index) + ".layer_scalar"] == device_map[layer_key(index)]
    assert device_map["lm_head"] == device_map[f"{LANGUAGE_MODEL}.embed_tokens"] == 0
    assert placement.layer_devices == sorted(placement.layer_devices)
    assert set(placement.layer_devices) <= set(devices)


def test_moe_checkpoint_expert_tensors_are_ignored_not_offloaded():
    patterns = ExpertsPlaceholder._keys_to_ignore_on_load_unexpected
    import re

    for name in ("gate_up_proj", "down_proj"):
        key = f"{layer_key(3)}.experts.{name}"
        assert any(re.search(pattern, key) for pattern in patterns)
    assert not any(re.search(pattern, f"{layer_key(3)}.router.proj.weight") for pattern in patterns)


def test_placeholder_is_only_active_inside_the_context():
    from transformers.models.gemma4 import modeling_gemma4

    original = modeling_gemma4.Gemma4TextExperts
    with experts_not_loaded():
        assert modeling_gemma4.Gemma4TextExperts is ExpertsPlaceholder
    assert modeling_gemma4.Gemma4TextExperts is original


def test_expert_bytes_are_counted_at_nf4_size():
    model = tiny_gemma4(moe=True)
    experts = model.get_submodule(layer_key(0) + ".experts")
    expected = 4 * 3 * 32 * 64 * bytes_per_weight("nf4", True)
    assert module_bytes(experts, layer_key(0) + ".experts", "nf4", True) == pytest.approx(expected)
    # Same layer with real BF16 experts: the placeholder must not make the layer look smaller.
    bf16_layer = tiny_gemma4(moe=True, placeholder_experts=False).get_submodule(layer_key(0))
    nf4_layer = model.get_submodule(layer_key(0))
    assert module_bytes(nf4_layer, layer_key(0), "nf4", True) > 0.25 * module_bytes(bf16_layer, layer_key(0), "bf16")


def test_quantized_sizes_and_bf16_exceptions():
    assert bytes_per_weight("bf16") == 2.0
    assert bytes_per_weight("int8") == 1.0
    assert bytes_per_weight("nf4") == pytest.approx(0.5625)
    assert bytes_per_weight("nf4", double_quant=True) == pytest.approx(0.5 + 1 / 64 + 4 / (64 * 256))
    model = tiny_gemma4(moe=True)
    q_proj = model.get_submodule(layer_key(0) + ".self_attn.q_proj")
    router = model.get_submodule(layer_key(0) + ".router")
    assert module_bytes(q_proj, layer_key(0) + ".self_attn.q_proj", "nf4") == q_proj.weight.numel() * 0.5625
    assert module_bytes(q_proj, layer_key(0) + ".self_attn.q_proj", "int8") == (
        q_proj.weight.numel() + 4 * q_proj.weight.shape[0]
    )
    router_bf16 = sum(t.numel() * 2 for t in router.parameters()) + sum(
        t.numel() * t.element_size() for t in router.buffers()
    )
    assert module_bytes(router, layer_key(0) + ".router", "nf4") == router_bf16  # router stays BF16


@pytest.mark.parametrize("cards", [1, 2])
def test_budget_is_honoured_for_one_and_two_24gb_cards(cards):
    budgets = gpu_budgets([MHI_CARD] * cards)
    assert budgets[0] == MHI_CARD[0] - FIRST_GPU_RESERVE_MIB * MIB
    if cards == 2:
        assert budgets[1] == MHI_CARD[0] - OTHER_GPU_RESERVE_MIB * MIB
    # 26B NF4 at real scale: about 1.9 GiB on the first card outside the layers, 30 layers of 0.44 GiB.
    costs = [0.44 * GIB] * 30
    assignment = split_layers(costs, budgets, first_device_overhead=1.9 * GIB)
    assert assignment == sorted(assignment) and set(assignment) == set(range(cards))
    used = [0.0] * cards
    used[0] += 1.9 * GIB
    for index, cost in zip(assignment, costs):
        used[index] += cost
    assert all(u <= b for u, b in zip(used, budgets))
    if cards == 2:
        assert abs(used[0] - used[1]) < 2 * 0.44 * GIB + 0.1 * GIB  # balanced to within a layer or two


def test_plan_placement_honours_tight_budgets_and_fails_loudly():
    model = tiny_gemma4(moe=True)
    layer = module_bytes(model.get_submodule(layer_key(0)), layer_key(0), "nf4", True)
    roomy = plan_placement(model, [0], [GIB], "nf4", True, split=True)
    total = roomy.planned_bytes[0]
    overhead = total - NUM_LAYERS * layer
    # Two cards that together just fit: every layer goes where there is room, budgets honoured.
    budgets = [overhead + 2.5 * layer, 4.2 * layer]
    tight = plan_placement(model, [0, 1], budgets, "nf4", True, split=True)
    assert all(p <= b for p, b in zip(tight.planned_bytes, budgets))
    assert tight.layer_devices == [0, 0, 1, 1, 1, 1]
    assert sum(tight.planned_bytes) == pytest.approx(total)
    with pytest.raises(GpuMemoryError):
        plan_placement(model, [0], [total * 0.9], "nf4", True, split=True)
    with pytest.raises(GpuMemoryError):
        plan_placement(model, [0, 1], [overhead + 1.5 * layer, 4.2 * layer], "nf4", True, split=True)


def test_single_gpu_mode_ignores_the_second_card():
    model = tiny_gemma4(moe=True)
    placement = plan_placement(model, [0, 1], [GIB, GIB], "nf4", True, split=False)
    assert set(placement.device_map.values()) == {0}
    assert placement.devices == [0]


def test_split_layers_proportional_to_budgets():
    assert split_layers([1.0] * 3, [10.0], 0.0) == [0, 0, 0]
    assignment = split_layers([1.0] * 30, [100.0, 100.0], first_device_overhead=4.0)
    assert assignment == sorted(assignment)
    assert assignment.count(0) == 13 and assignment.count(1) == 17
    # A smaller second budget takes fewer layers.
    assert split_layers([1.0] * 30, [100.0, 50.0], 0.0).count(1) == 10
    with pytest.raises(GpuMemoryError):
        split_layers([1.0] * 30, [10.0, 10.0], 0.0)
    with pytest.raises(GpuMemoryError):
        split_layers([1.0], [], 0.0)


def test_gpu_budgets_use_free_memory_and_the_cap():
    big_card = (45_000 * MIB, 48_935 * MIB)
    assert gpu_budgets([big_card], max_gpu_memory_mib=24_564) == [(24_564 - FIRST_GPU_RESERVE_MIB) * MIB]
    busy_card = (2_000 * MIB, 24_564 * MIB)
    assert gpu_budgets([MHI_CARD, busy_card])[1] == (2_000 - OTHER_GPU_RESERVE_MIB) * MIB
    assert gpu_budgets([(1_000 * MIB, 24_564 * MIB)]) == [0.0]


def test_per_layer_embeddings_are_the_only_offloaded_module():
    model = tiny_gemma4(moe=False)
    placement = plan_placement(model, [0], [GIB], "int8", split=False, offloaded=(PER_LAYER_EMBEDDINGS,))
    assert {k for k, v in placement.device_map.items() if v != 0} == {PER_LAYER_EMBEDDINGS}
    with pytest.raises(ValueError):
        plan_placement(model, [0], [GIB], "int8", split=False, offloaded=("model.not_a_module",))


def test_check_placement_rejects_meta_weights():
    model = tiny_gemma4(moe=True)
    with pytest.raises(GpuMemoryError, match="meta"):
        check_placement(model)


def test_config_json_split_setting():
    raw = json.loads((ROOT / "config.json").read_text(encoding="utf-8"))
    settings = medgemma_settings(Config(**raw))
    assert settings["split_across_gpus"] is (ROOT.name == "med_gemma_2_26b")
    assert settings["max_gpu_memory_mib"] is None
