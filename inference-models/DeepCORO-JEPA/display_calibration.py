"""Display calibration of the per-segment stenosis estimate (display only; `stenosis_pct` is never changed).

The regression head is pulled toward the mean: true 0% segments are often estimated at 5-10% and true >= 70% lesions
at 35-50%. The report therefore shows a rescaled value. The mapping belongs to one model version:

- data/stenosis_display.json is the mapping of the served model (v26, containers 2.3.0 and 2.3.1);
- data/stenosis_display_v19.json, _v15.json and _v13.json are the mappings of models v19, v15 and v13, kept so that
  /inference/render-report can draw a result stored by containers 2.2.x (v19), 2.0.0 / 2.1.0 (v15) and 1.1.0 to 1.4.1
  (v13). The severe display thresholds and the chance calibration are kept per model version in the same way.
  A mapping is never applied to another model version.

For one mapping:

- an estimate below `zero_below_pct` is shown as 0% ("normal");
- above it, a monotone piecewise-linear map through the knots puts the values on the angiographic categories
  0, < 30 (mild), 30-49, 50-69 and >= 70. `rounding` says how the interpolated value becomes an integer: "nearest"
  (v13) or "down" (v15: an estimate below a knot stays in the category below it, as in the fit);
- a segment with `occluded: true` (v19 on: P(occluded) above its display threshold, epicardial segments) is shown
  as 100% (occluded); up to v15 (`cto_flag_shown_occluded`, default true) a CTO-flagged segment is shown so too. In
  v19 the CTO flag alone is a lesion flag and the occlusion tag, not a 100% display;
- a segment flagged for significant stenosis is never shown as normal: it is shown at least at the lowest
  non-zero displayed value (the bottom of the mild category);
- cal2 (v19, container 2.2.2, `anchor` in the mapping, used when models/config.json `Display.severe_anchor` is on):
  with A = 70 (left main 50, the label definition), a segment is shown A to 99 only when prob_significant is above
  its *severe display threshold* (data/severe_display_thresholds.json; null: never), A + round((99 - A) * s) with s
  the logit distance above that threshold (0 there, 1 at 0.99), never below the regression-mapped value. Otherwise
  it keeps the mapped value and category, at most A - 1, and a flagged segment is still never shown as normal. The
  severe thresholds are separate from prob_threshold and the significant flag. The occluded display keeps
  precedence. A result says which rules drew it (`display_calibration`); a v19 result without it was drawn with cal1
  (`anchor.replaces`).

- possible state (v19, container 2.2.3, models/config.json `Display.possible_state`, needs cal2): every displayed
  segment gets `display_state` and `p_severe_calibrated`. "severe": shown occluded or at or above A (the blue flagged
  style); "possible": flagged significant but shown below A ("Possible significant lesion · Lésion significative
  possible", amber); "not_flagged" otherwise. `p_severe_calibrated` is the chance that the report stenosis is >= A
  at this prob_significant, a per-segment centred isotonic calibration on the v19 validation export
  (data/severe_chance_calibration.json, version in `predictions.severe_chance_calibration`), shown on "possible"
  segments as "chance ≥70%". Display only: the shown %, the flags, the probabilities and the thresholds are
  unchanged; results stored before 2.2.3 have neither field and keep the two-state drawing.

A stored result keeps the `display_pct` and `display_category` it was returned with (1.4.0 on): `with_display` uses
them and computes the values only for results stored without them (1.2.0, 1.3.0), with the mapping of the model
version of that result. Results stored before 2.0.0 carry no `model_version`; they come from model v13.

Pure Python (no numpy), so the report renders from a stored JSON result.
"""
from __future__ import annotations

import json
import math
from functools import lru_cache
from pathlib import Path

from coronary_report import category

DATA_DIR = Path(__file__).resolve().parent / "data"
SEVERE_CHANCE_PATHS = (DATA_DIR / "severe_chance_calibration.json", DATA_DIR / "severe_chance_calibration_v19.json")  # possible state (2.2.3), one per model
DISPLAY_STATES = ("severe", "possible", "not_flagged")
CALIBRATION_PATH = DATA_DIR / "stenosis_display.json"  # the served model
STORED_RESULT_PATHS = (DATA_DIR / "stenosis_display_v19.json", DATA_DIR / "stenosis_display_v15.json", DATA_DIR / "stenosis_display_v13.json")  # earlier models, for stored results only
LEGACY_MODEL_VERSION = "v13"  # a result without `model_version` was stored by 1.1.0 to 1.4.1, which served v13
ROUNDINGS = ("nearest", "down")


def _load(path: Path) -> dict:
    table = json.loads(Path(path).read_text(encoding="utf-8"))
    xs, ys = table["knots"]["estimate_pct"], table["knots"]["display_pct"]
    if (len(xs) != len(ys) or len(xs) < 2 or xs[0] != table["zero_below_pct"] or xs[-1] != 100
            or any(b <= a for a, b in zip(xs, xs[1:])) or any(b < a for a, b in zip(ys, ys[1:]))
            or ys[0] <= 0 or ys[-1] != 100):
        raise ValueError(f"{Path(path).name}: knots must start at zero_below_pct, end at 100 and increase")
    if not isinstance(table.get("model_version"), str) or not table["model_version"]:
        raise ValueError(f"{Path(path).name}: model_version is required (a mapping belongs to one model version)")
    if table.get("rounding", "nearest") not in ROUNDINGS:
        raise ValueError(f"{Path(path).name}: rounding must be one of {ROUNDINGS}")
    if not isinstance(table.get("cto_flag_shown_occluded", True), bool):
        raise ValueError(f"{Path(path).name}: cto_flag_shown_occluded must be true or false")
    return table


@lru_cache(maxsize=1)
def calibrations() -> dict:
    """Every mapping this container knows, by model version. The served one comes first."""
    tables = {}
    for path in (CALIBRATION_PATH, *STORED_RESULT_PATHS):
        table = _load(path)
        if table["model_version"] in tables:
            raise ValueError(f"{Path(path).name}: a second mapping for model {table['model_version']}")
        tables[table["model_version"]] = table
    return tables


def served_model_version() -> str:
    return next(iter(calibrations()))


def calibration(model_version: str | None = None) -> dict:
    """The mapping of `model_version` (None: the served model). Fails for a model version without a mapping: the
    mapping of another model is never used instead."""
    tables = calibrations()
    if model_version is None:
        return tables[served_model_version()]
    if model_version not in tables:
        raise ValueError(f"No display calibration for model version {model_version!r} (known: {sorted(tables)})")
    return tables[model_version]


def result_model_version(preds: dict) -> str:
    """Model version of a `predictions` object: its `model_version` (2.0.0 on), else v13."""
    return str(preds.get("model_version") or LEGACY_MODEL_VERSION)


def result_display_version(preds: dict | None, model_version: str | None = None) -> str:
    """The display calibration a result was drawn with: its `display_calibration` (2.2.2 on), else the version this
    mapping replaced (a v19 result stored by 2.2.0 / 2.2.1: cal1), else the mapping's version."""
    table = calibration(model_version)
    stored = (preds or {}).get("display_calibration")
    if stored:
        return str(stored)
    return str((table.get("anchor") or {}).get("replaces") or table["version"])


def anchored(model_version: str | None = None, display_version: str | None = None) -> bool:
    """True when a result of this model drawn with `display_version` used the cal2 anchor rule."""
    table = calibration(model_version)
    return "anchor" in table and display_version == table["version"]


def label(model_version: str | None = None, display_version: str | None = None) -> str:
    """What the report header prints: the model version and its display calibration ("v15-cal1", "v19-cal2"). A
    result names the display calibration it was drawn with; without one, the mapping's own version (cal1 for v19,
    whose anchor rule is optional)."""
    table = calibration(model_version)
    return f"{table['model_version']}-{display_version or (table.get('anchor') or {}).get('replaces') or table['version']}"


@lru_cache(maxsize=4)
def _severe_table(model_version: str) -> dict:
    a = calibration(model_version)["anchor"]
    table = json.loads((DATA_DIR / a["severe_thresholds"]).read_text(encoding="utf-8"))
    if table.get("model_version") != model_version:
        raise ValueError(f"{a['severe_thresholds']}: model_version must be {model_version}")
    for g, v in table["segments"].items():
        t = v["severe_threshold"]
        if t is not None and (isinstance(t, bool) or not isinstance(t, (int, float)) or not 0 < t < a["p_max"]):
            raise ValueError(f"{a['severe_thresholds']}: {g} severe_threshold must be null or within (0, {a['p_max']})")
    return table


def severe_threshold(segment: str | None, model_version: str | None = None) -> float | None:
    """The severe display threshold of a segment (cal2), None when the segment is never shown at or above A."""
    v = _severe_table(calibration(model_version)["model_version"])["segments"].get(segment or "")
    return None if v is None else v["severe_threshold"]


def severe_table_version(model_version: str | None = None) -> str:
    return _severe_table(calibration(model_version)["model_version"])["version"]


def anchor_pct(segment: str | None, model_version: str | None = None) -> int:
    """A: the label threshold the shown % is anchored to (70, left main 50)."""
    a = calibration(model_version)["anchor"]
    return int(a["left_main_anchor_pct"] if segment == "left_main" else a["anchor_pct"])


def _logit(p: float) -> float:
    p = min(max(float(p), 1e-6), 1 - 1e-6)
    return math.log(p / (1 - p))


def _interp(x: float, xs: list, ys: list) -> float:
    for (x0, y0), (x1, y1) in zip(zip(xs, ys), zip(xs[1:], ys[1:])):
        if x <= x1:
            return y0 + (y1 - y0) * (x - x0) / (x1 - x0)
    return ys[-1]


def shown_occluded(v: dict, model_version: str | None = None) -> bool:
    """True when the segment is shown as 100% (occluded): its `occluded` flag (v19 on), or, for a model whose mapping
    keeps `cto_flag_shown_occluded` (v13, v15), its CTO flag."""
    if v.get("occluded") is True:
        return True
    return bool(v.get("cto")) and calibration(model_version).get("cto_flag_shown_occluded", True)


def mapped_pct(v: dict, model_version: str | None = None) -> int:
    """The regression-mapped % of `stenosis_pct` (knots and rounding of the mapping), without any flag rule."""
    table = calibration(model_version)
    xs, ys = table["knots"]["estimate_pct"], table["knots"]["display_pct"]
    pct = min(max(float(v["stenosis_pct"]), 0.0), 100.0)
    if pct < table["zero_below_pct"]:
        return 0
    value = _interp(pct, xs, ys)
    return int(math.floor(value + 1e-9)) if table.get("rounding", "nearest") == "down" else int(round(value))


def shown_severe(v: dict, model_version: str | None = None, segment: str | None = None) -> bool:
    """cal2: is the segment shown at or above its anchor (P above its severe display threshold)?"""
    t = severe_threshold(segment, model_version)
    return t is not None and float(v["prob_significant"]) > t


def display_pct(v: dict, model_version: str | None = None, segment: str | None = None, anchor: bool = False) -> int:
    """The % shown in the report for one segment of `predictions.segments` (an integer, 0 to 100), computed from
    `stenosis_pct` and the flags with the mapping of `model_version`. `anchor` applies the cal2 rule (the mapping must
    have one); `segment` names the segment (its severe threshold, and the left main anchor 50)."""
    if shown_occluded(v, model_version):
        return 100
    table = calibration(model_version)
    mapped = mapped_pct(v, model_version)
    if mapped == 0 and v.get("significant"):  # a flagged segment is never shown as normal
        mapped = int(table["knots"]["display_pct"][0])
    if not anchor:
        return mapped
    if "anchor" not in table:
        raise ValueError(f"The display mapping of model {table['model_version']} has no anchor rule")
    a, top = anchor_pct(segment, model_version), int(table["anchor"]["max_pct"])
    if not shown_severe(v, model_version, segment):
        return min(mapped, a - 1)
    t = _logit(severe_threshold(segment, model_version))
    span = _logit(table["anchor"]["p_max"]) - t
    s = min(max((_logit(v["prob_significant"]) - t) / span, 0.0), 1.0) if span > 0 else 1.0
    return min(max(a + int(round((top - a) * s)), mapped), top)


def _load_chance(path: Path) -> dict:
    table = json.loads(path.read_text(encoding="utf-8"))
    name = path.name
    if table.get("model_version") not in calibrations() or "anchor" not in calibrations()[table["model_version"]]:
        raise ValueError(f"{name}: model_version must be a model with a cal2 anchor rule")
    if not isinstance(table.get("version"), str) or not table["version"]:
        raise ValueError(f"{name}: version is required")
    for g, v in table["segments"].items():
        xs, ys = v["knots"]["prob_significant"], v["knots"]["p_severe"]
        if (len(xs) != len(ys) or len(xs) < 2 or any(b <= a for a, b in zip(xs, xs[1:]))
                or any(b < a for a, b in zip(ys, ys[1:])) or not (0 <= xs[0] and xs[-1] <= 1)
                or not (0 <= ys[0] and ys[-1] <= 1)):
            raise ValueError(f"{name}: {g} knots must increase within [0, 1] (p_severe non-decreasing)")
    return table


@lru_cache(maxsize=1)
def _chance_tables() -> dict:
    """The severe chance calibrations, by model version."""
    tables = {}
    for path in SEVERE_CHANCE_PATHS:
        table = _load_chance(path)
        if table["model_version"] in tables:
            raise ValueError(f"{path.name}: a second severe chance calibration for model {table['model_version']}")
        tables[table["model_version"]] = table
    return tables


def _chance_table(model_version: str | None = None) -> dict | None:
    return _chance_tables().get(calibration(model_version)["model_version"])


def chance_version(model_version: str | None = None) -> str | None:
    """Version of the severe chance calibration of `model_version` (None: the served model), None without one."""
    table = _chance_table(model_version)
    return table["version"] if table else None


def p_severe_calibrated(v: dict, segment: str, model_version: str | None = None) -> float | None:
    """Chance that the report stenosis is >= A (70%, left main 50%) at this segment's prob_significant (centred
    isotonic calibration, piecewise linear between the knots, constant outside), 4 decimals. None for a segment or
    model without a calibration."""
    table = _chance_table(model_version)
    seg = table["segments"].get(segment) if table else None
    if seg is None:
        return None
    xs, ys = seg["knots"]["prob_significant"], seg["knots"]["p_severe"]
    p = float(v["prob_significant"])
    value = ys[0] if p <= xs[0] else ys[-1] if p >= xs[-1] else _interp(p, xs, ys)
    return round(min(max(value, 0.0), 1.0), 4)


def display_state(v: dict, segment: str, model_version: str | None = None) -> str:
    """"severe" (shown occluded or at or above A), "possible" (flagged significant, shown below A) or "not_flagged",
    from the segment's display fields (computed with cal2 when it has none)."""
    if shown_occluded(v, model_version):
        return "severe"
    pct = v["display_pct"] if "display_pct" in v else display_pct(v, model_version, segment, anchor=True)
    if pct >= anchor_pct(segment, model_version):
        return "severe"
    return "possible" if v.get("significant") else "not_flagged"


def add_possible(segments: dict, model_version: str | None = None, skip=()) -> dict:
    """Adds `display_state` and `p_severe_calibrated` to each segment with display fields (in place), except `skip`."""
    for g, v in segments.items():
        if g in skip or "display_pct" not in v:
            continue
        v["display_state"] = display_state(v, g, model_version)
        chance = p_severe_calibrated(v, g, model_version)
        if chance is not None:
            v["p_severe_calibrated"] = chance
    return segments


def display_category(v: dict, model_version: str | None = None, segment: str | None = None, anchor: bool = False) -> str:
    return category(display_pct(v, model_version, segment, anchor), shown_occluded(v, model_version))


def add_display(segments: dict, model_version: str | None = None, skip=(), anchor: bool = False) -> dict:
    """Adds `display_pct` and `display_category` to each segment of `predictions.segments` (in place), except the
    segments in `skip` (unsupported outputs: nothing to display)."""
    for g, v in segments.items():
        if g in skip:
            continue
        v["display_pct"] = display_pct(v, model_version, g, anchor)
        v["display_category"] = display_category(v, model_version, g, anchor)
    return segments


def with_display(v: dict, model_version: str | None = None) -> dict:
    """The segment with its display fields: the stored `display_pct` / `display_category` when the result has
    them, else computed with the mapping of the result's model version. Never recomputes a stored value."""
    if "display_pct" in v and "display_category" in v:
        return v
    pct = int(v["display_pct"]) if "display_pct" in v else display_pct(v, model_version)
    return {**v, "display_pct": pct, "display_category": category(pct, shown_occluded(v, model_version))}


def version(model_version: str | None = None) -> str:
    return calibration(model_version)["version"]
