"""Score the nine VENTRIC-AI V11 FINAL models on a harmonized site matrix.

The models are fitted TabPFN 8.0.3 files exported by build_artifacts.py (each fitted once on its
whole MHI development set, as the published test predictions were made, and checked against them).
artifacts/manifest.json records, per model: the MHI column order, the site column order, the three
MHI thresholds (Se >= 90 % rule-out, Youden, Sp >= 90 % rule-in; all from development out-of-fold
predictions), a sha256 per file and the check against the published predictions. Nothing is scored
if the manifest, the files and spec.py disagree.

Columns go in raw: no imputation, no scaling (TabPFN takes NaN natively).

TabPFN runs on CPU: CUDA output moves with the torch/CUDA build and the GPU, CPU output does not
(the export check scores the reloaded files on CPU).

The .tabpfn_fit files carry the MHI development rows (TabPFN is an in-context learner), so any
repo or image holding them stays PRIVATE. Loading them needs the TabPFN foundation checkpoint
(tabpfn-v3-classifier-v3_default.ckpt, prefetched into the image).
"""
from __future__ import annotations

import hashlib
import json
from pathlib import Path

import numpy as np
import pandas as pd

from . import spec

ARTIFACTS_DEFAULT = Path(__file__).resolve().parent.parent / "artifacts"
MANIFEST = "manifest.json"
TABPFN_VERSION = "8.0.3"
THRESHOLDS = ("se90_rule_out", "youden", "sp90_rule_in")


class ArtifactsError(RuntimeError):
    """Raised when the model files are absent or do not match the specification."""


def _sha256(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def load_manifest(artifacts: Path = ARTIFACTS_DEFAULT) -> dict:
    path = artifacts / MANIFEST
    if not path.exists():
        raise ArtifactsError(f"{MANIFEST} not found in {artifacts}. The model bundle ships in the image; "
                             f"for a source checkout, run git lfs pull in the repository root.")
    return json.loads(path.read_text())


def require_models(models, artifacts: Path = ARTIFACTS_DEFAULT) -> dict:
    """The manifest, after checking that every model in `models` is present, is the exported one
    (sha256), passed its check against the published predictions, and takes the columns spec.py
    sends, in the same order."""
    m = load_manifest(artifacts)
    if m.get("tabpfn_version") != TABPFN_VERSION:
        raise ArtifactsError(f"models were saved with tabpfn {m.get('tabpfn_version')}, expected {TABPFN_VERSION}")
    bad = []
    for name in models:
        e = m["models"].get(name)
        f = artifacts / e["file"] if e else None
        if e is None:
            bad.append(f"{name}: not in {MANIFEST}")
        elif e.get("site_columns") != spec.inputs(name):
            bad.append(f"{name}: manifest site columns {e.get('site_columns')} != spec {spec.inputs(name)}")
        elif len(e["features"]) != len(e["site_columns"]) or any(
            mhi not in spec.FEATURES[c].mhi_names for c, mhi in zip(e["site_columns"], e["features"])
        ):
            bad.append(f"{name}: manifest MHI columns {e['features']} do not match spec.FEATURES")
        elif not f.exists():
            bad.append(f"{name}: missing {e['file']}")
        elif _sha256(f) != e["sha256"]:
            bad.append(f"{name}: {e['file']} sha256 differs from {MANIFEST} (not the exported model)")
        elif not e.get("check", {}).get("pass"):
            bad.append(f"{name}: failed its check against the published predictions (build_artifacts.py)")
    if bad:
        raise ArtifactsError(f"model bundle in {artifacts} is not usable:\n  " + "\n  ".join(bad))
    return m


def score_model(model: str, frame: pd.DataFrame, artifacts: Path = ARTIFACTS_DEFAULT) -> np.ndarray:
    """P(outcome) from one model, as float64. `frame` is harmonize.harmonize()'s output: numeric,
    site-named SI columns, NaN for missing (never imputed); they go in the fitted column order."""
    if len(frame) == 0:
        return np.empty(0)
    from tabpfn.model_loading import load_fitted_tabpfn_model
    entry = load_manifest(artifacts)["models"][model]
    X = frame[spec.inputs(model)].to_numpy("float64")
    p = load_fitted_tabpfn_model(artifacts / entry["file"], device="cpu").predict_proba(X)[:, 1]
    if not np.isfinite(p).all():
        raise RuntimeError(f"{model}: non-finite predictions")
    return p.astype("float64")


def load_thresholds(artifacts: Path = ARTIFACTS_DEFAULT) -> dict:
    """{model: {"se90_rule_out", "youden", "sp90_rule_in"}}; flag = risk >= threshold."""
    return {name: {t: e["thresholds"][t] for t in THRESHOLDS}
            for name, e in load_manifest(artifacts)["models"].items()}
