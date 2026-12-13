"""Read the 12-lead signal the WCR models take from a DICOM ECG waveform.

The WCR models were trained on MUSE XML read by DeepECG_Docker (utils/files_handler.py, XMLProcessor):
leads I, II and V1-V6 as stored MUSE counts (4.88 uV per count), III, aVR, aVL and aVF derived from I and
II, then every other sample of the 500 Hz record (10 s, 2500 samples at 250 Hz). This module does the
same with a DICOM 12-lead (or general) ECG waveform:

- the rhythm group (the longest multiplex group that is not a median beat) must last at least 10 s;
- each channel is converted to MUSE counts, held as float32 like DeepECG_Docker's decoded XML. When the channel's scale is exactly 4.88 uV per stored
  value and its baseline is 0 (MUSE exports), the stored integers are used unchanged, so the signal is
  the one DeepECG_Docker reads from the same ECG's XML, sample for sample;
- the limb leads III, aVR, aVL and aVF are always derived from I and II with DeepECG_Docker's formulas,
  as for MUSE XML (which stores only I, II and V1-V6), whatever else the file holds;
- sampling frequencies that are a multiple of 250 Hz keep every k-th sample, as DeepECG_Docker does;
  other frequencies are refused (the models never saw a resampled signal).

Nothing here writes patient data anywhere, and error messages never quote it.
"""
from __future__ import annotations

from typing import Optional

import numpy as np
import pydicom
from pydicom.waveforms.numpy_handler import multiplex_array

WAVEFORM_SOP_CLASSES = {
    "1.2.840.10008.5.1.4.1.1.9.1.1": "12-lead ECG waveform",
    "1.2.840.10008.5.1.4.1.1.9.1.2": "general ECG waveform",
}
# DeepECG_Docker utils/constants.py LEAD_ORDER
LEAD_ORDER = ("I", "II", "III", "aVR", "aVL", "aVF", "V1", "V2", "V3", "V4", "V5", "V6")
MEASURED_LEADS = ("I", "II", "V1", "V2", "V3", "V4", "V5", "V6")
UV_PER_COUNT = 4.88
TARGET_FS = 250
SAMPLES = 2500
RECORD_SECONDS = SAMPLES // TARGET_FS
_UNIT_TO_UV = {"uv": 1.0, "µv": 1.0, "mv": 1000.0, "v": 1_000_000.0}
_SCP_CODES = {"5.6.3-9-1": "I", "5.6.3-9-2": "II", "5.6.3-9-61": "III", "5.6.3-9-62": "aVR",
              "5.6.3-9-63": "aVL", "5.6.3-9-64": "aVF", "5.6.3-9-3": "V1", "5.6.3-9-4": "V2",
              "5.6.3-9-5": "V3", "5.6.3-9-6": "V4", "5.6.3-9-7": "V5", "5.6.3-9-8": "V6"}
_MDC_CODES = {"mdc_ecg_lead_i": "I", "mdc_ecg_lead_ii": "II", "mdc_ecg_lead_iii": "III",
              "mdc_ecg_lead_avr": "aVR", "mdc_ecg_lead_avl": "aVL", "mdc_ecg_lead_avf": "aVF",
              **{f"mdc_ecg_lead_v{k}": f"V{k}" for k in range(1, 7)}}


class EcgInputError(ValueError):
    """The object is not an ECG waveform this service can read. The message never quotes patient data."""


def is_waveform(dicom: pydicom.Dataset) -> bool:
    return str(getattr(dicom, "SOPClassUID", "")) in WAVEFORM_SOP_CLASSES and "WaveformSequence" in dicom


def acquisition_key(dicom: pydicom.Dataset) -> str:
    """Sort key: acquisition time (AcquisitionDateTime, or AcquisitionDate + AcquisitionTime), then the
    instance UID so the order is total. An object without a time sorts last."""
    stamp = str(getattr(dicom, "AcquisitionDateTime", "") or "")
    if not stamp:
        stamp = str(getattr(dicom, "AcquisitionDate", "") or "") + str(getattr(dicom, "AcquisitionTime", "") or "")
    return (stamp or "~") + "|" + str(getattr(dicom, "SOPInstanceUID", ""))


def lead_name(channel: pydicom.Dataset) -> Optional[str]:
    """Lead name of a channel from its ChannelSourceSequence (SCP-ECG, MDC or plain code meaning)."""
    try:
        source = channel.ChannelSourceSequence[0]
    except (AttributeError, IndexError):
        return None
    code = str(getattr(source, "CodeValue", "") or "").strip()
    if code in _SCP_CODES:
        return _SCP_CODES[code]
    if code.lower() in _MDC_CODES:
        return _MDC_CODES[code.lower()]
    meaning = str(getattr(source, "CodeMeaning", "") or "").lower()
    meaning = meaning.replace("lead", "").replace("(einthoven)", "").replace("(goldberger)", "").replace("-", " ").strip()
    return next((name for name in LEAD_ORDER if meaning == name.lower()), None)


def _rhythm_group(dicom: pydicom.Dataset) -> int:
    best, best_seconds = None, 0.0
    for index, group in enumerate(dicom.WaveformSequence):
        label = str(getattr(group, "MultiplexGroupLabel", "") or "").upper()
        fs = float(getattr(group, "SamplingFrequency", 0) or 0)
        n = int(getattr(group, "NumberOfWaveformSamples", 0) or 0)
        if fs <= 0 or n <= 0 or "MEDIAN" in label:
            continue
        if n / fs > best_seconds:
            best, best_seconds = index, n / fs
    if best is None:
        raise EcgInputError("the waveform has no rhythm group")
    if best_seconds < RECORD_SECONDS - 1e-9:
        raise EcgInputError(f"the rhythm lasts {best_seconds:.1f} s; the model needs {RECORD_SECONDS} s")
    return best


def _counts_per_stored_value(channel: pydicom.Dataset) -> tuple[float, float]:
    """(factor, baseline): counts = (stored + baseline) * factor. factor is exactly 1.0 when the channel
    stores 4.88 uV per value, so MUSE values pass unchanged."""
    try:
        unit = str(channel.ChannelSensitivityUnitsSequence[0].CodeValue).strip().lower()
    except (AttributeError, IndexError):
        raise EcgInputError("a waveform channel has no sensitivity unit") from None
    if unit not in _UNIT_TO_UV:
        raise EcgInputError("a waveform channel has an unsupported unit")
    sensitivity = float(getattr(channel, "ChannelSensitivity", 1) or 1)
    correction = float(getattr(channel, "ChannelSensitivityCorrectionFactor", 1) or 1)
    baseline = float(getattr(channel, "ChannelBaseline", 0) or 0)
    uv_per_value = sensitivity * correction * _UNIT_TO_UV[unit]
    if not np.isfinite(uv_per_value) or uv_per_value <= 0:
        raise EcgInputError("a waveform channel has an invalid sensitivity")
    factor = 1.0 if abs(uv_per_value - UV_PER_COUNT) < 1e-9 else uv_per_value / UV_PER_COUNT
    return factor, baseline


def read_signal(dicom: pydicom.Dataset) -> tuple[np.ndarray, dict]:
    """(2500, 12) float32 signal in LEAD_ORDER, in MUSE counts, and a description of the record."""
    if not is_waveform(dicom):
        raise EcgInputError("not a DICOM ECG waveform")
    index = _rhythm_group(dicom)
    group = dicom.WaveformSequence[index]
    try:
        stored = np.asarray(multiplex_array(dicom, index, as_raw=True), dtype=np.float64)
    except Exception as e:
        raise EcgInputError(f"cannot decode the waveform ({type(e).__name__})") from None
    channels = list(group.ChannelDefinitionSequence)
    if stored.ndim != 2 or stored.shape[1] != len(channels):
        raise EcgInputError("the waveform channels do not match their definitions")

    leads: dict[str, np.ndarray] = {}
    for column, channel in enumerate(channels):
        name = lead_name(channel)
        if name in MEASURED_LEADS and name not in leads:
            factor, baseline = _counts_per_stored_value(channel)
            values = stored[:, column] if baseline == 0 else stored[:, column] + baseline
            # float32, as DeepECG_Docker XMLProcessor.decode_as_base64 returns the MUSE samples
            leads[name] = (values if factor == 1.0 else values * factor).astype(np.float32)
    missing = [name for name in MEASURED_LEADS if name not in leads]
    if missing:
        raise EcgInputError(f"the waveform lacks lead(s) {', '.join(missing)}")

    fs_value = float(group.SamplingFrequency)
    fs = int(round(fs_value))
    if abs(fs_value - fs) > 1e-6 or fs % TARGET_FS != 0:
        raise EcgInputError(f"unsupported sampling frequency {fs_value:g} Hz (needs a multiple of {TARGET_FS} Hz)")
    step = fs // TARGET_FS
    lead_i, lead_ii = leads["I"], leads["II"]
    # DeepECG_Docker XMLProcessor._process_mhi_xml derives the missing limb leads this way (in float32).
    leads["III"] = np.subtract(lead_ii, lead_i)
    leads["aVR"] = np.add(lead_i, lead_ii) * (-0.5)
    leads["aVL"] = np.subtract(lead_i, 0.5 * lead_ii)
    leads["aVF"] = np.subtract(lead_ii, 0.5 * lead_i)
    signal = np.vstack([leads[name] for name in LEAD_ORDER]).transpose(1, 0)[::step]
    if signal.shape[0] < SAMPLES:
        raise EcgInputError(f"the rhythm is shorter than {RECORD_SECONDS} s")
    signal = np.ascontiguousarray(signal[:SAMPLES])
    if not np.isfinite(signal).all():
        raise EcgInputError("the waveform has non-finite samples")
    if not np.any(signal[:, 0]):
        raise EcgInputError("lead I is flat")
    return signal, {"samplingFrequencyHz": fs, "sopClass": WAVEFORM_SOP_CLASSES[str(dicom.SOPClassUID)]}
