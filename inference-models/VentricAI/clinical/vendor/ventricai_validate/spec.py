"""Canonical input/variable specification for the VENTRIC-AI V11 FINAL models.

Single source of truth for: the external-CSV column names, their units and plausible ranges, the
MHI column each one stands for, and which columns each of the nine models consumes (in fitted
order). `harmonize.py`, `score.py` and `report.py` read from here. Column definitions and encoding
rules for sites are in docker/SITE_README.md (section 4).

V11 FINAL (Notion "V11: three models per outcome", updated 2026-11-18): three nested TabPFN 8.0.3
models per outcome (AKI 48 h, MACE 1 y, HF hospitalization 1 y):
  <o>_noai  1. before the procedure: pre-cath labs, pre-cath ECG, age, diabetes (AKI: urgency)
  <o>_pre   2. start of the procedure: + the AI reading of the diagnostic angiogram
  <o>_post  3. end of the procedure: + AI-detected PCI (VasoVision), invasive SBP/DBP (AKI: + contrast)
Models 2 and 3 were refit with the release-exact DeepCORO-JEPA v16 stenosis burden
(Manuscript_v12/models; MACE: Manuscript_v12/models_allcause, all-cause death, 2026-12-08); model 1 has no AI input. PCI (pci_performed) only defines the reporting subgroup. No
imputation or scaling: TabPFN takes NaN natively and was fitted on raw SI values.

The AKI and the MACE/HF models were trained on two versions of some AI inputs (v8 vs v7 head
selections, and two CathEF runs), so those inputs have one site column per version (_aki, _macehf);
--extract writes both.
"""
from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class Feature:
    """How one site-CSV column (its key in FEATURES) reaches the models."""
    mhi_names: tuple         # MHI model column(s) it stands for (manifest feature names)
    kind: str                # "continuous" | "binary"
    units: str               # SI unit label, or "" for unitless/binary
    si_range: tuple          # (min, max) plausible SI values; hard-reject outside
    us_factor: float = 1.0   # multiply US-unit value by this to get SI (1.0 = same)
    us_units: str = ""       # US unit label ("" when identical to SI)
    ai_derived: bool = False # produced by --extract from the angiogram, not chart-extractable


_ECG = "ecg_last__RestingECG_RestingECGMeasurements_"

# ── The collectable feature dictionary: site-CSV column -> Feature ────────────
# si_range bounds are hard validation limits (physiologically implausible outside),
# deliberately wider than the MHI p0.5-p99.5 ranges quoted in docker/SITE_README.md.
FEATURES: dict[str, Feature] = {
    # ── clinical / lab / ECG / procedure ──
    "urgent": Feature(("urgency_Urgent",), "binary", "", (0, 1)),
    "creatinine_pre": Feature(("Softlab_CREI2_PRE",), "continuous", "umol/L", (10, 2000),
                              us_factor=88.4, us_units="mg/dL"),
    "wbc_pre": Feature(("Softlab_LEU1_PRE",), "continuous", "x10^9/L", (0.5, 200),
                       us_units="K/uL (same numeric value)"),
    "hemoglobin_pre": Feature(("Softlab_HB1_PRE",), "continuous", "g/L", (30, 250),
                              us_factor=10.0, us_units="g/dL"),
    "hematocrit_pre": Feature(("Softlab_HT1_PRE",), "continuous", "L/L", (0.05, 0.80),
                              us_factor=0.01, us_units="%"),
    "egfr": Feature(("Softlab_DFGE4_PRE",), "continuous", "mL/min/1.73m2", (1, 500)),   # MHI max 428
    "rdw_pct": Feature(("Softlab_DVE1_PRE",), "continuous", "%", (5, 45)),
    "age": Feature(("age",), "continuous", "years", (15, 110)),
    "qtc_ms": Feature((_ECG + "QTCorrected",), "continuous", "ms", (100, 800)),   # MHI test sets hold 187 ms
    "ventricular_rate_bpm": Feature((_ECG + "VentricularRate",), "continuous", "bpm", (20, 300)),
    "diabetes": Feature(("diabetes",), "binary", "", (0, 1)),
    "sbp_mmhg": Feature(("sbp",), "continuous", "mmHg", (50, 300)),
    "dbp_mmhg": Feature(("dbp",), "continuous", "mmHg", (20, 200)),
    "contrast_ml": Feature(("contrast_dose_ml",), "continuous", "mL", (0, 3000)),
    # ── AI angiography, produced by --extract (or supplied from an earlier --extract run) ──
    "ai_lvef_pct_aki": Feature(("AI_LVEF_pct",), "continuous", "%", (0, 100), ai_derived=True),
    "ai_lvef_pct_macehf": Feature(("AI_LVEF_pct",), "continuous", "%", (0, 100), ai_derived=True),
    "ai_rv_abnormal_prob": Feature(("AI_RV_abnormal_prob", "AI_RV_abnormal_prob_v7"), "continuous",
                                   "probability", (0.0, 1.0), ai_derived=True),
    "ai_stenosis_burden": Feature(("AIS_sten70_prob_sum",), "continuous", "expected count", (0, 17),
                                  ai_derived=True),
    "ai_occlusion_any_aki": Feature(("AI_total_occlusion_any",), "binary", "", (0, 1), ai_derived=True),
    "ai_occlusion_any_macehf": Feature(("AI_total_occlusion_any_v7",), "binary", "", (0, 1),
                                       ai_derived=True),
    "ai_calcif_burden_aki": Feature(("AI_calcif_prob_sum",), "continuous", "expected count", (0, 15),
                                    ai_derived=True),
    "ai_calcif_burden_macehf": Feature(("AI_calcif_prob_sum_v7",), "continuous", "expected count",
                                       (0, 13), ai_derived=True),
    "ai_thrombus_any_aki": Feature(("AI_acute_thrombus_any",), "binary", "", (0, 1), ai_derived=True),
    "ai_thrombus_any_macehf": Feature(("AI_acute_thrombus_any_v7",), "binary", "", (0, 1),
                                      ai_derived=True),
    "ai_pci_done": Feature(("AI_PCI_done",), "binary", "", (0, 1), ai_derived=True),
    "ai_pci_territories": Feature(("AI_PCI_territories",), "continuous", "territories (0-2)", (0, 2),
                                  ai_derived=True),
    # ── subgroup only ──
    "pci_performed": Feature(("__pci_performed",), "binary", "", (0, 1)),
}

# ── The nine models: site columns in the fitted column order ─────────────────
# artifacts/manifest.json repeats the MHI column order, the thresholds and a sha256 per file;
# score.py refuses to run if the manifest, the files and this table disagree.
_AKI_CLIN = ["egfr", "urgent", "rdw_pct", "hematocrit_pre", "creatinine_pre", "ventricular_rate_bpm",
             "wbc_pre", "qtc_ms", "hemoglobin_pre"]
_AKI_AI = ["ai_lvef_pct_aki", "ai_rv_abnormal_prob", "ai_stenosis_burden", "ai_occlusion_any_aki",
           "ai_calcif_burden_aki", "ai_thrombus_any_aki"]
_MH_AI = ["ai_lvef_pct_macehf", "ai_rv_abnormal_prob", "ai_stenosis_burden", "ai_occlusion_any_macehf",
          "ai_calcif_burden_macehf", "ai_thrombus_any_macehf"]
_MACE_CLIN = ["hemoglobin_pre", "hematocrit_pre", "egfr", "qtc_ms"]
_HF_CLIN = ["rdw_pct", "qtc_ms", "age"]
_PCI_AI = ["ai_pci_done", "ai_pci_territories"]
_BP = ["sbp_mmhg", "dbp_mmhg"]

OUTCOMES: dict[str, str] = {
    "aki": "AKI (KDIGO, 48 h)",
    "mace": "MACE (1 year after the cath: all-cause death / MI / stroke)",
    "hf": "HF hospitalization (1 year after the cath)",
}
STAGES: dict[str, str] = {
    "noai": "1. before the procedure (no AI)",
    "pre": "2. start of the procedure (AI on the diagnostic angiogram)",
    "post": "3. end of the procedure",
}
MODELS: dict[str, dict] = {
    "aki_noai": {"inputs": _AKI_CLIN + ["diabetes"]},
    "aki_pre": {"inputs": _AKI_CLIN + _AKI_AI + ["diabetes"]},
    "aki_post": {"inputs": _AKI_CLIN + _AKI_AI + ["contrast_ml"] + _PCI_AI + ["diabetes"] + _BP},
    "mace_noai": {"inputs": _MACE_CLIN + ["diabetes"]},
    "mace_pre": {"inputs": _MACE_CLIN + _MH_AI + ["diabetes"]},
    "mace_post": {"inputs": _MACE_CLIN + _MH_AI + _PCI_AI + ["diabetes"] + _BP},
    "hf_noai": {"inputs": _HF_CLIN + ["diabetes"]},
    "hf_pre": {"inputs": _HF_CLIN + _MH_AI + ["diabetes"]},
    "hf_post": {"inputs": _HF_CLIN + _MH_AI + _PCI_AI + ["diabetes"] + _BP},
}
for _name, _m in MODELS.items():
    _m["outcome"], _m["stage"] = _name.split("_")

ID_COLUMN = "patient_id"
COHORT_COLUMN = "pci_performed"
OUTCOME_COLUMNS = {o: f"outcome_{o}" for o in OUTCOMES}  # optional, trigger evaluation

# ── AI-extraction input contract (GPU image, `--extract`) ─────────────────────
# The input CSV is then one row per DICOM file, with:
#   patient_id          the row key: one value per angiography procedure (as always)
#   DICOMPath           path (under the mounted DICOM volume) to one of the procedure's DICOMs
#   StudyInstanceUID    OPTIONAL procedure key grouping the DICOMs; read from each DICOM header
#                       (0020,000D) when absent. Supply your own when a procedure spans studies.
# Or, when the site has angiogram videos already converted to AVI (no DICOM header to read), one row
# per AVI video, with:
#   VideoPath           path (under the mounted video volume) to one AVI of the procedure
#   StudyInstanceUID    REQUIRED, one value per angiography procedure
#   SOPInstanceUID      REQUIRED, the video's DICOM SOP Instance UID (unique within the procedure)
#   VideoOrder          REQUIRED, a number that increases in acquisition order within the procedure:
#                       the DICOM SeriesTime (0008,0031) as a number (e.g. 143052.123), or else another
#                       acquisition-order number. The models read a procedure's videos in this order.
STUDY_COLUMN = "StudyInstanceUID"
DICOM_COLUMN = "DICOMPath"
VIDEO_COLUMN = "VideoPath"
SOP_COLUMN = "SOPInstanceUID"
ORDER_COLUMN = "VideoOrder"
AI_COLUMNS = [c for c, f in FEATURES.items() if f.ai_derived]

# The 18 DeepCORO / DeepCORO-JEPA coronary segments (model output order). lvp has no training
# target in DeepCORO-JEPA v16: the stenosis burden uses the other 17 (STENOSIS_SEGMENTS).
VESSELS: list[str] = [
    "prox_rca", "mid_rca", "dist_rca", "pda", "posterolateral", "left_main",
    "prox_lad", "mid_lad", "dist_lad", "D1", "D2", "prox_lcx", "mid_lcx",
    "dist_lcx", "om1", "om2", "bx", "lvp",
]
STENOSIS_SEGMENTS: list[str] = [s for s in VESSELS if s != "lvp"]


def inputs(model: str) -> list[str]:
    """Site columns of one model, in the order the fitted model expects."""
    return MODELS[model]["inputs"]
