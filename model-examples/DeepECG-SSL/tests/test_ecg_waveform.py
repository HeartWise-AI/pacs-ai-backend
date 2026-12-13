"""DICOM ECG waveform -> the (2500, 12) signal DeepECG_Docker builds from MUSE XML."""
import sys
from pathlib import Path

import numpy as np
import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import ecg_fixtures as fx  # noqa: E402
from utils.ecg_waveform import LEAD_ORDER, EcgInputError, acquisition_key, read_signal  # noqa: E402


def xml_reference(leads: dict[str, np.ndarray]) -> np.ndarray:
    """What DeepECG_Docker XMLProcessor._process_mhi_xml + process_batch produce from the same 8 stored leads."""
    full = {name: None for name in LEAD_ORDER}
    full.update({k: np.asarray(v, dtype=np.float32) for k, v in leads.items()})   # decode_as_base64 dtype
    full["III"] = np.subtract(full["II"], full["I"])
    full["aVR"] = np.add(full["I"], full["II"]) * (-0.5)
    full["aVL"] = np.subtract(full["I"], 0.5 * full["II"])
    full["aVF"] = np.subtract(full["II"], 0.5 * full["I"])
    array = np.vstack([full[name] for name in LEAD_ORDER]).transpose(1, 0)
    return array[:: array.shape[0] // 2500, :]


def test_muse_export_gives_the_xml_samples_exactly():
    leads = fx.synthetic_counts()
    signal, record = read_signal(fx.waveform_dicom(leads, median=True))
    assert signal.shape == (2500, 12) and signal.dtype == np.float32
    assert record["samplingFrequencyHz"] == 500
    assert np.array_equal(signal, xml_reference(leads))


def test_stored_limb_leads_are_ignored_and_derived_from_i_and_ii():
    leads = fx.synthetic_counts()
    with_limbs = dict(leads, III=leads["II"] * 0 + 7, aVR=leads["I"] * 0 + 7)
    assert np.array_equal(read_signal(fx.waveform_dicom(with_limbs))[0], xml_reference(leads))


def test_other_units_are_converted_to_muse_counts():
    leads = fx.synthetic_counts()
    microvolts = {k: v * 4.88 for k, v in leads.items()}   # stored in whole uV with sensitivity 1 uV
    rounded = {k: np.round(v) for k, v in microvolts.items()}
    signal, _ = read_signal(fx.waveform_dicom(rounded, sensitivity=1.0))
    expected = xml_reference(leads)
    assert np.max(np.abs(signal.astype(np.float64) - expected)) < 0.5   # rounding to whole uV only
    millivolts, _ = read_signal(fx.waveform_dicom(leads, sensitivity=0.00488, unit="mV"))
    assert np.allclose(millivolts, xml_reference(leads), atol=1e-3)


def test_1000_hz_keeps_every_fourth_sample():
    leads = fx.synthetic_counts(fs=1000)
    signal, record = read_signal(fx.waveform_dicom(leads, fs=1000))
    assert record["samplingFrequencyHz"] == 1000
    assert np.array_equal(signal[:, 0], np.asarray(leads["I"], dtype=np.float32)[::4][:2500])


@pytest.mark.parametrize("make, message", [
    (lambda: fx.waveform_dicom(fx.synthetic_counts(fs=360), fs=360), "sampling frequency"),
    (lambda: fx.waveform_dicom(fx.synthetic_counts(seconds=8)), "the model needs 10 s"),
    (lambda: fx.waveform_dicom({k: v for k, v in fx.synthetic_counts().items() if k != "V3"}), "lacks lead(s) V3"),
    (lambda: fx.waveform_dicom(dict(fx.synthetic_counts(), I=np.zeros(5000))), "lead I is flat"),
])
def test_unreadable_waveforms_are_refused(make, message):
    with pytest.raises(EcgInputError, match=message.replace("(", r"\(").replace(")", r"\)")):
        read_signal(make())


def test_a_non_waveform_object_is_refused():
    ds = fx._base(fx.SECONDARY_CAPTURE, "OT")
    with pytest.raises(EcgInputError, match="not a DICOM ECG waveform"):
        read_signal(ds)


def test_earliest_acquisition_sorts_first_and_undated_last():
    early = fx.waveform_dicom(fx.synthetic_counts(), acquisition="20260101080000")
    late = fx.waveform_dicom(fx.synthetic_counts(), acquisition="20260101120000")
    undated = fx.waveform_dicom(fx.synthetic_counts())
    del undated.AcquisitionDateTime
    assert sorted([undated, late, early], key=acquisition_key) == [early, late, undated]
