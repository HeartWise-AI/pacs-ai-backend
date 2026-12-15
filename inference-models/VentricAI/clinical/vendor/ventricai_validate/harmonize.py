"""Turn a site's raw CSV into the exact model-input matrix, or fail loudly.

The single largest external-validation failure mode is silent unit/encoding mismatch:
mg/dL creatinine read as umol/L, g/dL hemoglobin read as g/L, blank comorbidities coerced
to 0, a '>90' eGFR read as missing. This module converts units explicitly, enforces
plausible ranges, and raises on anything it cannot interpret rather than coercing to NaN
(the pd.to_numeric silent-NaN bug that already burned this project once).

Nothing here imputes or scales, and nothing downstream does either: the V11 TabPFN models take
NaN natively, exactly as they were fitted at MHI.
"""
from __future__ import annotations

from dataclasses import dataclass, field
from pathlib import Path

import numpy as np
import pandas as pd

from . import spec


class HarmonizeError(ValueError):
    """Raised when input data cannot be safely interpreted."""


def _missing_input_hint(p: Path) -> str:
    """What the folder of a missing input holds; in the container (/app/...), how -v maps it."""
    folder = p.parent
    if not folder.is_dir():
        seen = f"{folder} does not exist"
    else:
        names = sorted(x.name for x in folder.iterdir())
        seen = (f"{folder} holds: {', '.join(names[:10])}{' ...' if len(names) > 10 else ''}" if names
                else f"{folder} is empty")
    hint = f"\n  {seen}."
    if str(p).startswith("/app/"):
        hint += (f"\n  The container sees only the folders you mount: check that the host folder in "
                 f"-v <host folder>:{folder} holds the file (run from external_validation/ with "
                 f"-v \"$(pwd)/inputs:/app/inputs:ro\"). An unset shell variable in the -v path, such as "
                 f"\"$W/inputs\" with W unset, mounts an empty /inputs.")
    return hint


def read_csv(path: Path) -> pd.DataFrame:
    """Read a site CSV exactly. round_trip parsing keeps every number as written; pandas' default
    fast parser can be one bit off on long decimals, which moves a model input."""
    p = Path(path)
    if not p.exists():
        raise HarmonizeError(f"input file not found: {path}" + _missing_input_hint(p))
    return pd.read_csv(path, float_precision="round_trip")


@dataclass
class HarmonizeReport:
    n_rows: int
    units: str
    per_column: dict = field(default_factory=dict)   # site column -> {n_missing, n_out_of_range, ...}
    warnings: list = field(default_factory=list)

    def to_dict(self) -> dict:
        return {"n_rows": self.n_rows, "units": self.units,
                "per_column": self.per_column, "warnings": self.warnings}


def _numeric(series: pd.Series, col: str) -> pd.Series:
    """Coerce to float, but reject non-numeric non-blank strings loudly."""
    raw = series.copy()
    out = pd.to_numeric(raw, errors="coerce")
    # A value that was non-blank before coercion but NaN after = an unparseable string.
    was_blank = raw.isna() | (raw.astype(str).str.strip() == "")
    became_nan = out.isna() & ~was_blank
    if became_nan.any():
        bad = raw[became_nan].astype(str).unique()[:5]
        raise HarmonizeError(
            f"Column '{col}': non-numeric values could not be parsed: {list(bad)}. "
            f"Fix or blank them; this tool will not silently drop them to NaN."
        )
    return out


def harmonize(df: pd.DataFrame, units: str = "si") -> tuple[pd.DataFrame, HarmonizeReport]:
    """Validate + convert a site CSV into a frame of numeric site-named columns in SI units.

    units: "si" (default) or "us". "us" multiplies each feature by its us_factor.
    Returns (frame indexed by patient_id with the spec.FEATURES columns present, report).
    """
    if units not in ("si", "us"):
        raise HarmonizeError(f"units must be 'si' or 'us', got {units!r}")

    if spec.ID_COLUMN not in df.columns:
        raise HarmonizeError(f"Input is missing the required '{spec.ID_COLUMN}' column.")
    if df[spec.ID_COLUMN].duplicated().any():
        dups = df[spec.ID_COLUMN][df[spec.ID_COLUMN].duplicated()].unique()[:5]
        raise HarmonizeError(f"Duplicate {spec.ID_COLUMN} values: {list(dups)}. The input is one row "
                             f"per procedure; a one-row-per-DICOM file needs --extract.")

    report = HarmonizeReport(n_rows=len(df), units=units)
    out = pd.DataFrame(index=df[spec.ID_COLUMN].values)
    out.index.name = spec.ID_COLUMN

    present_inputs = [c for c in spec.FEATURES if c in df.columns]
    for name in present_inputs:
        feat = spec.FEATURES[name]
        col = _numeric(df[name], name)

        if units == "us" and feat.us_factor != 1.0:
            col = col * feat.us_factor

        if feat.kind == "binary":
            nonbinary = col.dropna()
            bad = nonbinary[~nonbinary.isin([0, 1])]
            if len(bad):
                vals = [round(float(v), 3) for v in bad.unique()[:5]]
                raise HarmonizeError(
                    f"Column '{name}' is binary (0/1) but has values {vals}."
                )

        lo, hi = feat.si_range
        oor = col.notna() & ((col < lo) | (col > hi))
        if oor.any():
            examples = [round(float(v), 3) for v in col[oor].unique()[:5]]
            hint = (f" If your data is in US units, pass --units us ({feat.us_units})."
                    if feat.us_factor != 1.0 else "")
            raise HarmonizeError(
                f"Column '{name}' has {int(oor.sum())} value(s) outside the plausible "
                f"{feat.units or 'range'} [{lo}, {hi}] in SI units (e.g. {examples})."
                f"{hint}"
            )

        report.per_column[name] = {
            "mhi_names": list(feat.mhi_names),
            "n_missing": int(col.isna().sum()),
            "ai_derived": feat.ai_derived,
        }
        out[name] = col.values

    check_outcome_labels(df)
    _warn_missing_for_models(df, report)
    return out, report


def dicom_rows_to_procedures(df: pd.DataFrame) -> pd.DataFrame:
    """An --extract CSV (one row per DICOM file, or one row per AVI video with VideoPath) as one row
    per procedure, so it can be checked before the GPU run. Every file must exist, and a procedure's
    clinical values must repeat identically on its rows. The ai_* columns are blank: --extract
    computes them."""
    if spec.ID_COLUMN not in df.columns:
        raise HarmonizeError(f"--extract input is missing the '{spec.ID_COLUMN}' column.")
    paths = [c for c in (spec.DICOM_COLUMN, spec.VIDEO_COLUMN) if c in df.columns]
    if not paths:
        raise HarmonizeError(f"--extract input is missing the '{spec.DICOM_COLUMN}' column (one row per DICOM "
                             f"file), or '{spec.VIDEO_COLUMN}' for AVI videos (one row per video).")
    if len(paths) == 2:
        raise HarmonizeError(f"--extract input has both '{spec.DICOM_COLUMN}' and '{spec.VIDEO_COLUMN}': "
                             f"give DICOM files or AVI videos, not both.")
    path_col = paths[0]
    if path_col == spec.VIDEO_COLUMN:
        _check_video_rows(df)
    elif spec.STUDY_COLUMN in df.columns:
        check_procedure_keys(df)
    missing = ~df[path_col].map(lambda p: isinstance(p, str) and Path(p).is_file())
    if missing.any():
        raise HarmonizeError(f"{int(missing.sum())} {path_col} file(s) not found, e.g. "
                             f"{df.loc[missing, path_col].iloc[0]}")
    read = [c for c in (*spec.FEATURES, *spec.OUTCOME_COLUMNS.values(), spec.COHORT_COLUMN)
            if c in df.columns and c not in spec.AI_COLUMNS]
    differ = df.groupby(spec.ID_COLUMN)[read].nunique(dropna=False).gt(1).any(axis=1)
    if differ.any():
        raise HarmonizeError(f"{int(differ.sum())} {spec.ID_COLUMN} value(s) have different clinical "
                             f"values on their {'video' if path_col == spec.VIDEO_COLUMN else 'DICOM'} rows, "
                             f"e.g. {list(differ[differ].index[:5])}.")
    rows = df.drop_duplicates(spec.ID_COLUMN).reset_index(drop=True)
    return rows.assign(**{c: np.nan for c in spec.AI_COLUMNS})


def _check_video_rows(df: pd.DataFrame) -> None:
    """AVI input has no DICOM header to read: the procedure key, the video's SOP Instance UID and its
    acquisition order must be in the CSV, complete, and consistent."""
    need = [spec.STUDY_COLUMN, spec.SOP_COLUMN, spec.ORDER_COLUMN]
    absent = [c for c in need if c not in df.columns]
    if absent:
        raise HarmonizeError(f"AVI input ({spec.VIDEO_COLUMN}) also needs the column(s) {absent}: the videos have "
                             f"no DICOM header to read them from (see docker/SITE_README.md).")
    blank = [c for c in need if df[c].isna().any() or df[c].astype(str).str.strip().eq("").any()]
    if blank:
        raise HarmonizeError(f"AVI input: {blank} must be filled on every video row.")
    order = pd.to_numeric(df[spec.ORDER_COLUMN], errors="coerce")
    if order.isna().any():
        raise HarmonizeError(f"{spec.ORDER_COLUMN} must be a number that increases in acquisition order "
                             f"(e.g. the DICOM SeriesTime 143052.123), got {df.loc[order.isna(), spec.ORDER_COLUMN].iloc[0]!r}.")
    if df.duplicated([spec.STUDY_COLUMN, spec.SOP_COLUMN]).any():
        raise HarmonizeError(f"AVI input: a ({spec.STUDY_COLUMN}, {spec.SOP_COLUMN}) pair appears on more than "
                             f"one row; each video must appear once.")
    check_procedure_keys(df)


def check_procedure_keys(df: pd.DataFrame) -> None:
    """StudyInstanceUID groups a procedure's videos and joins its AI values to the clinical row, so it
    must name one procedure: each patient_id has exactly one, and no two patient_ids share one. A blank
    counts as a value, so a row without a patient_id cannot join another procedure's study."""
    many_studies = df.groupby(spec.ID_COLUMN, dropna=False)[spec.STUDY_COLUMN].nunique(dropna=False).gt(1)
    shared = df.groupby(spec.STUDY_COLUMN, dropna=False)[spec.ID_COLUMN].nunique(dropna=False).gt(1)
    if many_studies.any() or shared.any():
        bad = df.loc[df[spec.ID_COLUMN].isin(many_studies[many_studies].index)
                     | df[spec.STUDY_COLUMN].isin(shared[shared].index), spec.ID_COLUMN].unique()
        raise HarmonizeError(f"each {spec.ID_COLUMN} must have exactly one {spec.STUDY_COLUMN}, and each "
                             f"{spec.STUDY_COLUMN} one {spec.ID_COLUMN} (one value per procedure): "
                             f"{len(bad)} {spec.ID_COLUMN} value(s) break this, e.g. {list(bad[:5])}.")


def _warn_missing_for_models(df: pd.DataFrame, report: HarmonizeReport) -> None:
    """Note which models are not scoreable given the columns actually supplied."""
    for model in spec.MODELS:
        missing = [v for v in spec.inputs(model) if v not in df.columns]
        if missing:
            report.warnings.append(f"Model '{model}' not scoreable: missing input column(s) {missing}.")


def scoreable_models(df: pd.DataFrame) -> list[str]:
    """Models whose full input column set is present in the CSV (a column may hold blanks)."""
    return [m for m in spec.MODELS if all(v in df.columns for v in spec.inputs(m))]


def pci_mask(df: pd.DataFrame) -> np.ndarray | None:
    """PCI subgroup rows (pci_performed > 0; blank = not PCI), or None without the column."""
    if spec.COHORT_COLUMN not in df.columns:
        return None
    return (pd.to_numeric(df[spec.COHORT_COLUMN], errors="coerce") > 0).to_numpy()


def _blank_label(raw: pd.Series) -> pd.Series:
    """True where an outcome cell is blank (missing / empty) = insufficient follow-up."""
    blank = raw.isna()
    if raw.dtype == object:
        blank = blank | raw.astype(str).str.strip().str.lower().isin(["", "nan", "none"])
    return blank


def check_outcome_labels(df: pd.DataFrame) -> None:
    """Fail loudly if an outcome column holds anything other than 1, 0 or blank.

    Blank = insufficient follow-up and is left out of the evaluation. Any other value ('yes',
    'true', 2) is an encoding error: coercing it to NaN would silently evaluate a self-selected
    subset, so it is rejected with counts and examples.
    """
    problems = []
    for col in spec.OUTCOME_COLUMNS.values():
        if col not in df.columns:
            continue
        raw = df[col]
        invalid = ~_blank_label(raw) & ~pd.to_numeric(raw, errors="coerce").isin([0, 1])
        if invalid.any():
            examples = sorted(raw[invalid].astype(str).str.strip().unique().tolist())[:5]
            problems.append(f"'{col}': {int(invalid.sum())} value(s) neither blank nor 0/1, e.g. {examples}")
    if problems:
        raise HarmonizeError(
            "outcome label columns must be 1/0 (blank = insufficient follow-up, dropped from "
            "evaluation); found values that are neither:\n  " + "\n  ".join(problems)
            + "\nEncode outcomes as 1/0 — do not use yes/no/true/false or other codes.")
