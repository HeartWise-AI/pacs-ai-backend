"""Quantization chosen from config.json and the two modules bitsandbytes does not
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
    NOT_QUANTIZED,
    CpuScaledEmbedding,
    Nf4Experts,
    quantization_config,
)
from utils.http_utils import Config  # noqa: E402

EXPECTED = {
    "med_gemma_2_4b": {"quantization": "bf16", "double_quant": False, "per_layer_embeddings_on_cpu": False},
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
    if settings["quantization"] == "bf16":  # 4B default since 2.0.1: full precision, no bitsandbytes config
        assert config is None
        return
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


def test_int8_cast_notice_is_not_logged_per_matmul():
    import logging

    logger = logging.getLogger("bitsandbytes.autograd._functions")
    logger.setLevel(logging.NOTSET)
    quantization_config("int8")
    assert not logger.isEnabledFor(logging.WARNING)
