"""Quantization chosen from config.json, device placement, and the two modules bitsandbytes does not
quantize by itself (Gemma 4 fused MoE experts, per-layer embedding table). Runs on CPU."""
import json
import sys
from pathlib import Path

import pytest
import torch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import medgemma_settings  # noqa: E402
from model.MedGemma import (  # noqa: E402
    LANGUAGE_MODEL,
    NOT_QUANTIZED,
    PER_LAYER_EMBEDDINGS,
    CpuScaledEmbedding,
    Nf4Experts,
    build_device_map,
    quantization_config,
    split_layers,
)
from utils.http_utils import Config  # noqa: E402

EXPECTED = {
    "med_gemma_2_4b": {"quantization": "int8", "double_quant": False, "per_layer_embeddings_on_cpu": True},
    "med_gemma_2_26b": {"quantization": "nf4", "double_quant": True, "per_layer_embeddings_on_cpu": False},
}[ROOT.name]


def configured_settings() -> dict:
    raw = json.loads((ROOT / "config.json").read_text(encoding="utf-8"))
    return medgemma_settings(Config(**raw))


def test_config_json_selects_the_decided_quantization():
    settings = configured_settings()
    for key, value in EXPECTED.items():
        assert settings[key] == value, key


def test_quantization_config_from_config_json():
    settings = configured_settings()
    config = quantization_config(settings["quantization"], settings["double_quant"])
    assert set(NOT_QUANTIZED) <= set(config.llm_int8_skip_modules)
    if settings["quantization"] == "int8":
        assert config.load_in_8bit and not config.load_in_4bit
    else:
        assert config.load_in_4bit and not config.load_in_8bit
        assert config.bnb_4bit_quant_type == "nf4"
        assert config.bnb_4bit_compute_dtype == torch.bfloat16
        assert config.bnb_4bit_use_double_quant is settings["double_quant"]


def test_bf16_and_unknown_quantization():
    assert quantization_config("bf16") is None
    with pytest.raises(ValueError):
        quantization_config("int4")
    raw = json.loads((ROOT / "config.json").read_text(encoding="utf-8"))
    raw["models"]["medgemma"]["quantization"] = "int4"
    with pytest.raises(ValueError):
        Config(**raw)


def tiny_gemma4(moe: bool):
    from accelerate import init_empty_weights
    from transformers import AutoModelForImageTextToText
    from transformers.models.gemma4.configuration_gemma4 import Gemma4Config

    text = {
        "hidden_size": 64, "intermediate_size": 128, "num_hidden_layers": 4, "num_attention_heads": 2,
        "num_key_value_heads": 1, "head_dim": 32, "global_head_dim": 32, "vocab_size": 128,
        "hidden_size_per_layer_input": 0 if moe else 8, "vocab_size_per_layer_input": 128,
        "layer_types": ["sliding_attention", "full_attention"] * 2, "sliding_window": 16,
        "num_kv_shared_layers": 0,
    }
    if moe:
        text.update({"enable_moe_block": True, "num_experts": 4, "top_k_experts": 2, "moe_intermediate_size": 32})
    vision = {"hidden_size": 32, "intermediate_size": 64, "num_hidden_layers": 1, "num_attention_heads": 2,
              "num_key_value_heads": 2, "head_dim": 16, "global_head_dim": 16}
    config = Gemma4Config(text_config=text, vision_config=vision, audio_config=None)
    with init_empty_weights():
        return AutoModelForImageTextToText.from_config(config, dtype=torch.bfloat16)


def test_device_map_covers_every_weight_and_offloads_experts():
    from transformers.integrations.accelerate import expand_device_map

    model = tiny_gemma4(moe=True)
    experts = tuple(f"{LANGUAGE_MODEL}.layers.{index}.experts" for index in range(4))
    device_map = build_device_map(model, [0, 1], experts, quantized_bytes=0.5625)
    expanded = expand_device_map(device_map, model.state_dict().keys())
    assert set(model.state_dict()) <= set(expanded)
    assert all(device_map[name] == "disk" for name in experts)
    layer_devices = [device_map[f"{LANGUAGE_MODEL}.layers.{index}.router"] for index in range(4)]
    assert layer_devices == sorted(layer_devices)
    assert set(device_map.values()) == {0, 1, "disk"}
    assert device_map["lm_head"] == device_map[f"{LANGUAGE_MODEL}.embed_tokens"] == 0


def test_device_map_single_gpu_keeps_per_layer_embeddings_off_the_gpu():
    model = tiny_gemma4(moe=False)
    device_map = build_device_map(model, [0], (PER_LAYER_EMBEDDINGS,), quantized_bytes=1.0)
    assert device_map[PER_LAYER_EMBEDDINGS] == "disk"
    assert set(device_map.values()) == {0, "disk"}
    with pytest.raises(ValueError):
        build_device_map(model, [0], ("model.not_a_module",))


def test_split_layers_is_contiguous_and_uses_every_device():
    assignment = split_layers([1.0] * 30, [0, 1], first_device_overhead=5.0)
    assert assignment == sorted(assignment) and set(assignment) == {0, 1}
    assert assignment.count(0) < assignment.count(1)
    assert split_layers([1.0] * 3, [0], 0.0) == [0, 0, 0]


def test_cpu_per_layer_embedding_matches_gemma4_scaled_embedding():
    from transformers.models.gemma4.modeling_gemma4 import Gemma4TextScaledWordEmbedding

    torch.manual_seed(0)
    reference = Gemma4TextScaledWordEmbedding(50, 16, padding_idx=0, embed_scale=16**0.5).to(torch.bfloat16)
    lookup = CpuScaledEmbedding(reference.weight.detach().clone(), reference.scalar_embed_scale)
    ids = torch.tensor([[1, 7, 49, 0]])
    assert torch.equal(lookup(ids), reference(ids))
    assert lookup(ids).device == ids.device


def test_nf4_experts_match_gemma4_routing_with_dequantized_weights():
    from transformers.activations import ACT2FN

    torch.manual_seed(0)
    experts, intermediate, hidden = 4, 32, 64
    gate_up = torch.randn(experts, 2 * intermediate, hidden, dtype=torch.bfloat16) * 0.05
    down = torch.randn(experts, hidden, intermediate, dtype=torch.bfloat16) * 0.05
    act = ACT2FN["gelu_pytorch_tanh"]
    for double_quant in (False, True):
        module = Nf4Experts.from_weights(gate_up, down, act, torch.device("cpu"), double_quant=double_quant)
        assert module.gate_up_packed.dtype == torch.uint8
        assert module.gate_up_packed.numel() == gate_up.numel() // 2  # 4 bits per weight
        hidden_states = torch.randn(5, hidden, dtype=torch.bfloat16)
        top_k_index = torch.tensor([[0, 1], [1, 2], [3, 0], [2, 2], [1, 3]])
        top_k_weights = torch.rand(5, 2, dtype=torch.bfloat16)
        expected = torch.zeros_like(hidden_states)
        for token in range(5):
            for slot in range(2):
                expert = int(top_k_index[token, slot])
                gate, up = torch.nn.functional.linear(
                    hidden_states[token:token + 1], module.expert_weight("gate_up", expert)
                ).chunk(2, dim=-1)
                out = torch.nn.functional.linear(act(gate) * up, module.expert_weight("down", expert))
                expected[token] += (out * top_k_weights[token, slot])[0]
        actual = module(hidden_states, top_k_index, top_k_weights)
        torch.testing.assert_close(actual, expected, atol=2e-2, rtol=2e-2)


def test_nf4_experts_quantize_each_expert_like_bitsandbytes():
    import bitsandbytes.functional as F

    torch.manual_seed(0)
    # One expert's down_proj at the 26B shape [hidden 2816, moe_intermediate 704], two experts.
    down = torch.randn(2, 2816, 704, dtype=torch.bfloat16) * 0.02
    module = Nf4Experts.from_weights(down[:, :8], down, torch.nn.functional.gelu, torch.device("cpu"))
    for expert in range(2):
        packed, state = F.quantize_4bit(down[expert].contiguous(), blocksize=64, quant_type="nf4")
        assert torch.equal(module.expert_weight("down", expert), F.dequantize_4bit(packed, state))
    weight_error = (module.expert_weight("down", 0).float() - down[0].float()).norm() / down[0].float().norm()
    assert weight_error < 0.12  # the usual NF4 error at this block size
