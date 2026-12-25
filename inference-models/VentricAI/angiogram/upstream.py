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
Each JEPA column is left blank (with a warning) when the run read no video, or when one of its segments is missing,
unreadable or not assessed (single-side run: the side check marks the other side's segments assessed=false).

Alongside the values, `derive` returns counts for the report and the form (they do not go into the models):
  stenosis_severe            JEPA: how many of the 17 segments its report shows as severe (display_state)
  stenosis_possible          JEPA: how many it flags but shows below its severe limit (display_state possible), "flagged by
                             the model, to verify" in its report
  calcif_segments_{v}        JEPA: how many segments of the version's calcification heads are called calcified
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
VERSION_LABELS = {"aki": "AKI", "macehf": "MACE/HF"}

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


# api-pacs sends {role: {"error": code}} for a run the user picked that it could not use
REFUSALS = {
    "not_found": "the selected run was not found for this exam; its values are not used",
    "not_completed": "the selected run has not completed; its values are not used",
    "not_allowed": "the selected run's model is not accepted for this input or not available to you; its values are not used",
    "unavailable": "the selected run could not be read; its values are not used",
}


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


def _flag(segment: dict, name: str) -> Optional[bool]:
    v = segment.get(name) if isinstance(segment, dict) else None
    return v if isinstance(v, bool) else None


def _count(segments: dict, names: list[str], flag: str) -> Optional[int]:
    """How many of `names` JEPA called `flag`; None when a segment lacks the call."""
    calls = [_flag(segments.get(s), flag) for s in names]
    return None if any(c is None for c in calls) else sum(calls)


def _states(segments: dict, names: list[str]) -> Optional[list[str]]:
    """JEPA's report state of each segment (container 2.2.3+); None when a segment lacks it."""
    states = [segments.get(s, {}).get("display_state") if isinstance(segments.get(s), dict) else None for s in names]
    return None if any(not isinstance(v, str) for v in states) else states


def jepa_counts(entry: dict) -> dict[str, Optional[int]]:
    """Segment counts shown beside the burdens (see the module docstring); None where JEPA gives no call."""
    out = {"stenosis_severe": None, "stenosis_possible": None, **{f"calcif_segments_{v}": None for v in VERSIONS}}
    try:
        p = _predictions(entry)
    except UpstreamError:
        return out
    segments, n_videos = p.get("segments"), p.get("n_videos")
    if not isinstance(segments, dict) or isinstance(n_videos, bool) or not isinstance(n_videos, (int, float)) \
            or n_videos <= 0:
        return out
    states = _states(segments, list(spec.STENOSIS_SEGMENTS))
    if states is not None:
        out["stenosis_severe"] = states.count("severe")
        out["stenosis_possible"] = states.count("possible")
    for ver in VERSIONS:
        try:
            heads = [_segment_name(h) for h in AI_RULES[ver]["calcif_burden"]["heads"]]
        except UpstreamError:
            continue
        out[f"calcif_segments_{ver}"] = _count(segments, heads, "calcif")
    return out


def from_cathef(entry: dict, notes: list[str]) -> dict[str, float]:
    v = _num(_get(_predictions(entry), "LVEF", "value"), "CathEF LVEF", 0, 100)
    return {f"ai_lvef_pct_{ver}": v for ver in VERSIONS}


def from_deeprv(entry: dict, notes: list[str]) -> dict[str, float]:
    return {"ai_rv_abnormal_prob": _num(_get(_predictions(entry), "abnormalRV", "probability"),
                                        "DeepRV probability", 0, 1)}


def _bool(value, where: str) -> bool:
    if not isinstance(value, bool):
        raise UpstreamError(f"{where} is not true/false")
    return value


def _jepa_value(segments: dict, names: list[str], not_assessed: set, what: str, read, notes: list[str],
                side_blank: Optional[list] = None) -> float:
    """One JEPA column over `names`, or NaN with a note: a segment missing, not assessed by the run (its coronary
    side was not imaged) or unreadable leaves the column blank rather than counting it as 0."""
    missing = [s for s in names if not isinstance(segments.get(s), dict)]
    if missing:
        notes.append(f"DeepCORO-JEPA: {what} not used, segment {', '.join(missing[:3])}"
                     f"{' …' if len(missing) > 3 else ''} missing")
        return math.nan
    if not_assessed.intersection(names):
        if side_blank is not None:
            side_blank.append(what)
        return math.nan
    try:
        return read(names)
    except UpstreamError as error:
        notes.append(f"DeepCORO-JEPA: {what} not used, {error}")
        return math.nan


def from_jepa(entry: dict, notes: list[str]) -> dict[str, float]:
    p = _predictions(entry)
    if not isinstance(p, dict):
        raise UpstreamError("JEPA predictions is not an object")
    n_videos = p.get("n_videos")
    # DeepCORO-JEPA answers {"predictions": {}} when it could extract no video
    no_video = not p or (n_videos is not None and (isinstance(n_videos, bool) or not isinstance(n_videos, (int, float))
                                                    or n_videos <= 0))
    if not no_video:
        segments = _get(p, "segments")
        if not isinstance(segments, dict):
            raise UpstreamError("JEPA segments is not an object")
        if n_videos is None:
            raise UpstreamError("missing n_videos")
    if no_video:
        notes.append("DeepCORO-JEPA: the run read no video; its values are not used")
        return {"ai_stenosis_burden": math.nan,
                **{f"ai_{k}_{ver}": math.nan for ver in VERSIONS for k in ("calcif_burden", "occlusion_any",
                                                                          "thrombus_any")}}
    not_assessed = {s for s, v in segments.items() if isinstance(v, dict) and v.get("assessed") is False}

    def prob_sum(key):
        return lambda names: sum(_num(_get(segments, s, key), f"JEPA {s}.{key}", 0, 1) for s in names)

    def any_flag(key):
        return lambda names: float(any([_bool(_get(segments, s, key), f"JEPA {s}.{key}") for s in names]))

    side_blank: list[str] = []
    out = {"ai_stenosis_burden": _jepa_value(segments, list(spec.STENOSIS_SEGMENTS), not_assessed,
                                             "stenosis burden", prob_sum("prob_significant"), notes, side_blank)}
    for ver in VERSIONS:
        rules = AI_RULES[ver]
        for column, rule, what, read in (("calcif_burden", "calcif_burden", "calcification burden", prob_sum("calcif_prob")),
                                         ("occlusion_any", "occlusion_any", "total occlusion", any_flag("cto")),
                                         ("thrombus_any", "thrombus_any", "thrombus", any_flag("thrombus"))):
            names = [_segment_name(h) for h in rules[rule]["heads"]]
            out[f"ai_{column}_{ver}"] = _jepa_value(segments, names, not_assessed, f"{what} ({VERSION_LABELS[ver]})",
                                                    read, notes, side_blank)
    if side_blank:
        side = (p.get("side_check") or {}).get("not_assessed_side") if isinstance(p.get("side_check"), dict) else None
        side = side if side in ("left", "right") else None
        notes.append(f"DeepCORO-JEPA: the {side + ' coronary' if side else 'coronary'} side was not assessed in this"
                     " run; the values that need it are left blank")
    return out


READERS = {"cathef": from_cathef, "deeprv": from_deeprv, "jepa": from_jepa}


def derive(upstream: Optional[dict]) -> tuple[dict[str, float], dict[str, dict], list[str], dict[str, int]]:
    """(columns, sources, warnings, counts) from additionalMetadata.upstreamResults. A role whose result is absent or
    unreadable adds a warning and leaves its columns missing; the model still scores. `counts` holds the JEPA segment
    counts that are known."""
    columns: dict[str, float] = {}
    sources: dict[str, dict] = {}
    warnings: list[str] = []
    counts: dict[str, int] = {}
    if not upstream:
        return columns, sources, warnings, counts
    if not isinstance(upstream, dict):
        return columns, sources, ["upstreamResults is not an object; AI values not used"], counts
    for role, entry in upstream.items():
        if role not in ROLES:
            warnings.append(f"unknown upstream role {role!r} ignored")
            continue
        if not isinstance(entry, dict):
            warnings.append(f"{ROLES[role]['label']}: result not readable")
            continue
        code = entry.get("error")
        if code not in (None, ""):
            text = REFUSALS.get(code, REFUSALS["unavailable"]) if isinstance(code, str) else REFUSALS["unavailable"]
            warnings.append(f"{ROLES[role]['label']}: {text}")
            continue
        model_id = entry.get("modelId")
        if model_id not in ROLES[role]["modelIds"]:
            warnings.append(f"{ROLES[role]['label']}: model {model_id!r} is not accepted for this input")
            continue
        if len(json.dumps(entry.get("result"), default=str)) > MAX_RESULT_BYTES:
            warnings.append(f"{ROLES[role]['label']}: result too large")
            continue
        notes: list[str] = []
        try:
            values = READERS[role](entry, notes)
        except UpstreamError as error:
            warnings.append(f"{ROLES[role]['label']}: {error}")
            continue
        warnings.extend(dict.fromkeys(notes))
        columns.update(values)
        if role == "jepa":
            counts = {k: v for k, v in jepa_counts(entry).items() if v is not None}
        sources[role] = {k: (str(entry.get(k)) if entry.get(k) is not None else None)
                         for k in ("modelId", "modelVersion", "jobId", "completedAt")}
    for column, value in columns.items():
        lo, hi = spec.FEATURES[column].si_range
        if not math.isnan(value) and not lo <= value <= hi:
            warnings.append(f"{column} = {value:g} outside {lo:g}–{hi:g}; not used")
            columns[column] = math.nan
    # a count is shown only next to the burden it belongs to
    if math.isnan(columns.get("ai_stenosis_burden", math.nan)):
        counts.pop("stenosis_severe", None)
        counts.pop("stenosis_possible", None)
    for ver in VERSIONS:
        if math.isnan(columns.get(f"ai_calcif_burden_{ver}", math.nan)):
            counts.pop(f"calcif_segments_{ver}", None)
    return columns, sources, warnings, counts
