"""The four DeepECG-SSL (WCR) fine-tuned heads, loaded and run as DeepECG_Docker does.

DeepECG_Docker models/wcr_ecg_transformer.py (WCREcgTransformer) builds each head with fairseq-signals'
checkpoint_utils.load_model_and_task(<head>.pt, arg_overrides={"model_path": base_ssl.pt}, suffix="")
and returns sigmoid(model.get_logits(model(source=x, padding_mask=None))) for x of shape (batch, 12, 2500).
The same calls are made here, without its Hugging Face wrapper (the files are downloaded and verified at
build time by download_model.py). The 77-pattern head's columns are reordered into the pattern order of
models/ecg_patterns.json with DeepECG_Docker's WCR_COLUMN_CONVERSION.
"""
from __future__ import annotations

import json
import os
from pathlib import Path

import torch

MODEL_DIRECTORY = Path(__file__).resolve().parent


def read_config() -> dict:
    return json.loads((MODEL_DIRECTORY / "config.json").read_text(encoding="utf-8"))


def read_patterns() -> dict:
    return json.loads((MODEL_DIRECTORY / "ecg_patterns.json").read_text(encoding="utf-8"))


def load_head(head: str, config: dict, device: torch.device) -> torch.nn.Module:
    from fairseq_signals.utils import checkpoint_utils   # installed from HeartWise-AI/fairseq-signals

    base = MODEL_DIRECTORY / config["BaseCheckpoint"]["path"]
    weights = MODEL_DIRECTORY / config["Checkpoints"][head]["path"]
    for path in (base, weights):
        if not path.is_file():
            raise FileNotFoundError(f"Missing checkpoint {path.relative_to(MODEL_DIRECTORY)}")
    model, _, _ = checkpoint_utils.load_model_and_task(
        os.fspath(weights), arg_overrides={"model_path": os.fspath(base)}, suffix=""
    )
    model.eval()
    return model.to(device)


class WcrHeads:
    """{head: model}; __call__ returns {head: probabilities (batch, outputs)} on the CPU."""

    def __init__(self, device: torch.device):
        config = read_config()
        self.device = device
        self.heads = list(config["Checkpoints"])
        self.conversion = read_patterns()["wcr_column_conversion"]
        self.models = {head: load_head(head, config, device) for head in self.heads}

    @torch.no_grad()
    def __call__(self, signals: torch.Tensor, heads: list[str] | None = None) -> dict[str, torch.Tensor]:
        """signals: (batch, 2500, 12) float32, as DeepECG_Docker stores them; transposed here as its
        ECGSignalDataset does."""
        x = signals.transpose(1, 2).float().to(self.device)
        out = {}
        for head in heads or self.heads:
            model = self.models[head]
            probabilities = torch.sigmoid(model.get_logits(model(source=x, padding_mask=None)))
            if probabilities.shape[-1] == len(self.conversion):
                probabilities = probabilities[:, self.conversion]
            out[head] = probabilities.detach().cpu()
        return out
