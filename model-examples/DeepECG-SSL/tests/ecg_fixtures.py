"""Synthetic ECG DICOM objects for the tests (no patient data)."""
from __future__ import annotations

import io

import numpy as np
import pydicom
from pydicom.dataset import Dataset, FileDataset, FileMetaDataset
from pydicom.uid import ExplicitVRLittleEndian, generate_uid

SCP_ECG_CODES = {"I": "5.6.3-9-1", "II": "5.6.3-9-2", "III": "5.6.3-9-61", "aVR": "5.6.3-9-62",
                 "aVL": "5.6.3-9-63", "aVF": "5.6.3-9-64", "V1": "5.6.3-9-3", "V2": "5.6.3-9-4",
                 "V3": "5.6.3-9-5", "V4": "5.6.3-9-6", "V5": "5.6.3-9-7", "V6": "5.6.3-9-8"}
TWELVE_LEAD = "1.2.840.10008.5.1.4.1.1.9.1.1"
SECONDARY_CAPTURE = "1.2.840.10008.5.1.4.1.1.7"


def synthetic_counts(fs: int = 500, seconds: float = 10.0, seed: int = 0) -> dict[str, np.ndarray]:
    """I, II and V1-V6 as integer MUSE counts (4.88 uV each): spiky beats plus baseline drift."""
    rng = np.random.default_rng(seed)
    t = np.arange(int(fs * seconds)) / fs
    beat = sum(np.exp(-((t - c) ** 2) / (2 * 0.012 ** 2)) for c in np.arange(0.4, seconds, 0.85))
    leads = {}
    for k, name in enumerate(("I", "II", "V1", "V2", "V3", "V4", "V5", "V6")):
        sign = 1 if k % 3 else -1
        drift = 40 * np.sin(2 * np.pi * (0.3 + 0.05 * k) * t + rng.uniform(0, 6.28))
        leads[name] = np.round(sign * (150 + 20 * k) * beat + drift)
    return leads


def smooth_counts(fs: int = 500, seconds: float = 10.0, seed: int = 0) -> dict[str, np.ndarray]:
    """Like synthetic_counts with wider beats and a little noise. The vendored line-noise search is fast on it
    (about 0.1 s against minutes for the sharp beats of synthetic_counts), so it serves the end-to-end tests."""
    rng = np.random.default_rng(seed)
    t = np.arange(int(fs * seconds)) / fs
    beat = sum(np.exp(-((t - c) ** 2) / (2 * 0.03 ** 2)) for c in np.arange(0.4, seconds, 0.85))
    leads = {}
    for k, name in enumerate(("I", "II", "V1", "V2", "V3", "V4", "V5", "V6")):
        sign = 1 if k % 3 else -1
        drift = 40 * np.sin(2 * np.pi * (0.3 + 0.05 * k) * t)
        leads[name] = np.round(sign * (150 + 20 * k) * beat + drift + 5 * rng.standard_normal(t.size))
    return leads


def _base(sop_class: str, modality: str) -> FileDataset:
    meta = FileMetaDataset()
    meta.MediaStorageSOPClassUID = sop_class
    meta.MediaStorageSOPInstanceUID = generate_uid()
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    ds = FileDataset(None, {}, file_meta=meta, preamble=b"\0" * 128)
    ds.SOPClassUID = sop_class
    ds.SOPInstanceUID = meta.MediaStorageSOPInstanceUID
    ds.StudyInstanceUID = generate_uid()
    ds.SeriesInstanceUID = generate_uid()
    ds.Modality = modality
    ds.PatientID = "SYNTHETIC"
    return ds


def waveform_dicom(leads: dict[str, np.ndarray], fs: int = 500, sensitivity: float = 4.88,
                   unit: str = "uV", label: str = "RHYTHM", median: bool = False,
                   acquisition: str = "20260101120000") -> FileDataset:
    """A 12-lead ECG waveform object holding `leads` (counts) with the given sensitivity."""
    ds = _base(TWELVE_LEAD, "ECG")
    ds.AcquisitionDateTime = acquisition
    groups = []
    if median:   # a short median-beat group first, as MUSE exports have
        groups.append(_group({k: v[: int(1.2 * fs)] for k, v in leads.items()}, fs, sensitivity, unit, "MEDIAN"))
    groups.append(_group(leads, fs, sensitivity, unit, label))
    ds.WaveformSequence = groups
    return ds


def _group(leads, fs, sensitivity, unit, label) -> Dataset:
    names = list(leads)
    data = np.stack([np.asarray(leads[n], dtype=np.int16) for n in names], axis=1)
    group = Dataset()
    group.MultiplexGroupLabel = label
    group.WaveformOriginality = "ORIGINAL"
    group.NumberOfWaveformChannels = len(names)
    group.NumberOfWaveformSamples = data.shape[0]
    group.SamplingFrequency = fs
    group.WaveformBitsAllocated = 16
    group.WaveformSampleInterpretation = "SS"
    channels = []
    for name in names:
        channel = Dataset()
        source = Dataset()
        source.CodeValue = SCP_ECG_CODES[name]
        source.CodingSchemeDesignator = "SCPECG"
        source.CodeMeaning = f"Lead {name}"
        channel.ChannelSourceSequence = [source]
        channel.ChannelSensitivity = sensitivity
        units = Dataset()
        units.CodeValue = unit
        units.CodingSchemeDesignator = "UCUM"
        units.CodeMeaning = unit
        channel.ChannelSensitivityUnitsSequence = [units]
        channel.ChannelSensitivityCorrectionFactor = 1
        channel.ChannelBaseline = 0
        channel.WaveformBitsStored = 16
        channels.append(channel)
    group.ChannelDefinitionSequence = channels
    group.WaveformData = data.tobytes()
    return group


def to_bytes(ds) -> bytes:
    buffer = io.BytesIO()
    ds.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()
