"""Angiogram AI values from the stored results of upstream PACS-AI models (VENTRIC-AI angiogram only).

api-pacs fetches the results of the runs the user picked (or the latest ones) and passes them as
additionalMetadata.upstreamResults = {role: {"modelId", "modelVersion", "jobId", "completedAt", "result"}},
where "result" is the stored JSON result of that run. The caller never supplies results itself.

Column definitions follow VentricAI external_validation/ventricai_validate/ai_columns.py (V11), with the
lesion values read from DeepCORO-JEPA (owner's choice, 2026-12-14) instead of the DeepCORO stenosis model
the V11 refit used:
  ai_lvef_pct_{aki,macehf}   CathEF-CLIP predictions.LVEF.value
  ai_rv_abnormal_prob        DeepRV-CLIP predictions.abnormalRV.probability
  ai_stenosis_burden         JEPA: sum of the 17 {seg}.prob_significant (lvp excluded); blank when the run
                             read no video or a segment is missing
  ai_calcif_burden_{v}       JEPA: sum of {seg}.calcif_prob over the version's heads (ai_rules.json)
  ai_occlusion_any_{v}       JEPA: 1 if a segment of the version's heads is flagged cto, else 0
  ai_thrombus_any_{v}        JEPA: 1 if a segment of the version's heads is flagged thrombus, else 0
"""
from __future__ import annotations

import json
import math
from pathlib import Path
from typing import Optional

from ventricai_validate import spec

HERE = Path(__file__).resolve().parent
AI_RULES = json.loads((HERE / "vendor" / "ai_rules.json").read_text())["versions"]
VERSIONS = ("aki", "macehf")

# role -> accepted modelIds (artifactModelId in PACS-AI) and what it feeds
ROLES = {
    "cathef": {"modelIds": ["CathEF_CLIP"], "label": "CathEF-CLIP",
               "fields": ["ai_lvef_pct"]},
    "deeprv": {"modelIds": ["DeepRV_CLIP"], "label": "DeepRV-CLIP",
               "fields": ["ai_rv_abnormal_prob"]},
    "jepa": {"modelIds": ["DeepCORO_JEPA"], "label": "DeepCORO-JEPA",
             "fields": ["ai_stenosis_burden", "ai_calcif_burden", "ai_occlusion_any", "ai_thrombus_any"]},
}
MODALITY = "XA"
MAX_RESULT_BYTES = 2_000_000


class UpstreamError(ValueError):
    """An upstream result that cannot be read."""


def model_info_entry() -> dict:
    """data/model_info.json upstreamInputs."""
    return {"modality": MODALITY,
            "roles": [{"role": r, "modelIds": v["modelIds"], "label": v["label"], "fields": v["fields"]}
                      for r, v in ROLES.items()]}


def _segment_name(head: str) -> str:
    for suffix in ("_calcif_binary", "_cto", "_thrombus"):
        if head.endswith(suffix):
            return head[: -len(suffix)]
    raise UpstreamError(f"unknown head {head}")


def _num(value, where: str, lo: float = -math.inf, hi: float = math.inf) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise UpstreamError(f"{where} is not a number")
    v = float(value)
    if not math.isfinite(v) or not lo <= v <= hi:
        raise UpstreamError(f"{where} = {v} is outside {lo:g}–{hi:g}")
    return v


def _get(d, *path):
    for key in path:
        if not isinstance(d, dict) or key not in d:
            raise UpstreamError("missing " + ".".join(path))
        d = d[key]
    return d


def _predictions(entry: dict) -> dict:
    result = entry.get("result")
    if isinstance(result, dict) and isinstance(result.get("data"), dict) and "predictions" in result["data"]:
        result = result["data"]
    return _get(result, "predictions")


def from_cathef(entry: dict) -> dict[str, float]:
    v = _num(_get(_predictions(entry), "LVEF", "value"), "CathEF LVEF", 0, 100)
    return {f"ai_lvef_pct_{ver}": v for ver in VERSIONS}


def from_deeprv(entry: dict) -> dict[str, float]:
    return {"ai_rv_abnormal_prob": _num(_get(_predictions(entry), "abnormalRV", "probability"),
                                        "DeepRV probability", 0, 1)}


def from_jepa(entry: dict) -> dict[str, float]:
    p = _predictions(entry)
    segments = _get(p, "segments")
    if not isinstance(segments, dict):
        raise UpstreamError("JEPA segments is not an object")
    out: dict[str, float] = {}
    n_videos = p.get("n_videos")
    read_video = isinstance(n_videos, (int, float)) and not isinstance(n_videos, bool) and n_videos > 0
    if read_video and all(s in segments for s in spec.STENOSIS_SEGMENTS):
        out["ai_stenosis_burden"] = sum(_num(_get(segments, s, "prob_significant"), f"JEPA {s}.prob_significant", 0, 1)
                                        for s in spec.STENOSIS_SEGMENTS)
    else:
        out["ai_stenosis_burden"] = math.nan
    if not read_video:
        for ver in VERSIONS:
            out[f"ai_calcif_burden_{ver}"] = out[f"ai_occlusion_any_{ver}"] = out[f"ai_thrombus_any_{ver}"] = math.nan
        return out
    for ver in VERSIONS:
        rules = AI_RULES[ver]
        calcif = [_segment_name(h) for h in rules["calcif_burden"]["heads"]]
        cto = [_segment_name(h) for h in rules["occlusion_any"]["heads"]]
        thrombus = [_segment_name(h) for h in rules["thrombus_any"]["heads"]]
        if not all(s in segments for s in calcif + cto + thrombus):
            out[f"ai_calcif_burden_{ver}"] = out[f"ai_occlusion_any_{ver}"] = out[f"ai_thrombus_any_{ver}"] = math.nan
            continue
        out[f"ai_calcif_burden_{ver}"] = sum(_num(_get(segments, s, "calcif_prob"), f"JEPA {s}.calcif_prob", 0, 1)
                                             for s in calcif)
        out[f"ai_occlusion_any_{ver}"] = float(any(_get(segments, s, "cto") is True for s in cto))
        out[f"ai_thrombus_any_{ver}"] = float(any(_get(segments, s, "thrombus") is True for s in thrombus))
    return out


READERS = {"cathef": from_cathef, "deeprv": from_deeprv, "jepa": from_jepa}


def derive(upstream: Optional[dict]) -> tuple[dict[str, float], dict[str, dict], list[str]]:
    """(columns, sources, warnings) from additionalMetadata.upstreamResults. A role whose result is absent or
    unreadable adds a warning and leaves its columns missing; the model still scores."""
    columns: dict[str, float] = {}
    sources: dict[str, dict] = {}
    warnings: list[str] = []
    if not upstream:
        return columns, sources, warnings
    if not isinstance(upstream, dict):
        return columns, sources, ["upstreamResults is not an object; AI values not used"]
    for role, entry in upstream.items():
        if role not in ROLES:
            warnings.append(f"unknown upstream role {role!r} ignored")
            continue
        if not isinstance(entry, dict):
            warnings.append(f"{ROLES[role]['label']}: result not readable")
            continue
        model_id = entry.get("modelId")
        if model_id not in ROLES[role]["modelIds"]:
            warnings.append(f"{ROLES[role]['label']}: model {model_id!r} is not accepted for this input")
            continue
        if len(json.dumps(entry.get("result"), default=str)) > MAX_RESULT_BYTES:
            warnings.append(f"{ROLES[role]['label']}: result too large")
            continue
        try:
            values = READERS[role](entry)
        except UpstreamError as error:
            warnings.append(f"{ROLES[role]['label']}: {error}")
            continue
        columns.update(values)
        sources[role] = {k: (str(entry.get(k)) if entry.get(k) is not None else None)
                         for k in ("modelId", "modelVersion", "jobId", "completedAt")}
    for column, value in columns.items():
        lo, hi = spec.FEATURES[column].si_range
        if not math.isnan(value) and not lo <= value <= hi:
            warnings.append(f"{column} = {value:g} outside {lo:g}–{hi:g}; not used")
            columns[column] = math.nan
    return columns, sources, warnings
