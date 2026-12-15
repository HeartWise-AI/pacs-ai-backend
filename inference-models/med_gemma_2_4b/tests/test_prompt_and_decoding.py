"""Prompt construction and decoding of MedGemma 2, checked with a recording processor and model.

The image goes before the text, the image budget is max_soft_tokens=1120, thinking stays off and
decoding is greedy unless config.json enables the model-card sampling settings.
"""
import json
import sys
from pathlib import Path

import numpy as np
import pytest
import torch
from PIL import Image

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import medgemma_settings  # noqa: E402
from model.MedGemma import CARD_SAMPLING, MedGemma, build_messages, generation_kwargs  # noqa: E402
from utils.http_utils import Config  # noqa: E402

PROMPT_LENGTH = 7


class RecordingProcessor:
    def __init__(self):
        self.calls = []

    def apply_chat_template(self, messages, **kwargs):
        # The real processor adds keys to processor_kwargs; mimic that to catch shared dicts.
        self.calls.append({"messages": messages, **kwargs,
                           "processor_kwargs": dict(kwargs["processor_kwargs"])})
        kwargs["processor_kwargs"]["return_tensors"] = "pt"
        return RecordingBatch({"input_ids": torch.ones((1, PROMPT_LENGTH), dtype=torch.long)})

    def decode(self, tokens, skip_special_tokens):
        assert skip_special_tokens is True
        return f" report of {len(tokens)} tokens "


class RecordingBatch(dict):
    def to(self, device, dtype=None):
        self.device, self.dtype = device, dtype
        return self


class RecordingModel:
    def __init__(self):
        self.kwargs = None

    def generate(self, **kwargs):
        self.kwargs = kwargs
        return torch.ones((1, PROMPT_LENGTH + 3), dtype=torch.long)


def container_model(**settings) -> MedGemma:
    model = MedGemma.__new__(MedGemma)
    model.max_soft_tokens = settings.get("max_soft_tokens", 1120)
    model.max_new_tokens = settings.get("max_new_tokens", 2000)
    model.sampling = settings.get("sampling", False)
    model.processor = RecordingProcessor()
    model.model = RecordingModel()
    model.input_device = torch.device("cpu")
    return model


def configured_settings() -> dict:
    raw = json.loads((ROOT / "config.json").read_text(encoding="utf-8"))
    return medgemma_settings(Config(**raw))


def test_image_comes_before_text():
    image = Image.new("L", (4, 4))
    content = build_messages("Describe this X-ray", image)[0]["content"]
    assert [part["type"] for part in content] == ["image", "text"]
    assert content[0]["image"] is image


def test_generate_uses_1120_soft_tokens_greedy_decoding_and_no_thinking():
    model = container_model()
    image = Image.fromarray(np.arange(64, dtype=np.uint8).reshape(8, 8) * 2)
    assert model.generate(prompt="Describe this X-ray", image=image) == "report of 3 tokens"

    call = model.processor.calls[0]
    assert call["enable_thinking"] is False
    assert call["add_generation_prompt"] is True
    assert call["processor_kwargs"] == {"max_soft_tokens": 1120}
    content = call["messages"][0]["content"]
    assert [part["type"] for part in content] == ["image", "text"]
    assert content[1]["text"] == "Describe this X-ray"
    assert np.asarray(content[0]["image"]).max() == 255  # rescaled to the full 8-bit range, as in 1.5
    assert model.model.kwargs["do_sample"] is False
    assert not set(CARD_SAMPLING) & set(model.model.kwargs)
    assert model.model.kwargs["max_new_tokens"] == 2000


def test_each_request_gets_a_fresh_processor_kwargs_dict():
    model = container_model()
    model.generate(prompt="a", image=Image.new("L", (2, 2), 3))
    model.generate(prompt="b", image=Image.new("L", (2, 2), 3))
    assert [call["processor_kwargs"] for call in model.processor.calls] == [{"max_soft_tokens": 1120}] * 2


def test_card_sampling_is_opt_in():
    assert generation_kwargs(100) == {"max_new_tokens": 100, "do_sample": False}
    assert generation_kwargs(100, sampling=True) == {
        "max_new_tokens": 100, "do_sample": True, "temperature": 1.0, "top_p": 0.95, "top_k": 64,
    }


def test_config_json_keeps_greedy_decoding_and_the_1120_budget():
    settings = configured_settings()
    assert settings["sampling"] is False
    assert settings["max_soft_tokens"] == 1120
    assert settings["max_new_tokens"] == 2000


def test_unsupported_soft_token_budget_is_rejected():
    raw = json.loads((ROOT / "config.json").read_text(encoding="utf-8"))
    raw["models"]["medgemma"]["maxSoftTokens"] = 1000
    with pytest.raises(ValueError):
        Config(**raw)
    with pytest.raises(ValueError):
        MedGemma("unused", max_soft_tokens=1000)
