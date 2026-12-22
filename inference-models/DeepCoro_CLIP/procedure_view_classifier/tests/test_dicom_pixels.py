"""High-bit and MONOCHROME1 DICOM input, using synthetic pixel data (no PHI).

8-bit MONOCHROME2 input must stay byte-identical to the previous behaviour; 12-bit input
must be scaled by the min-max of the whole video and truncated, like the training videos, and
MONOCHROME1 input inverted (``models.procedure_view.to_training_uint8``).
"""

import sys
from pathlib import Path

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.uid import ExplicitVRLittleEndian, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

RNG = np.random.default_rng(0)
EIGHT_BIT = RNG.integers(0, 256, (3, 16, 16), dtype=np.uint8)
TWELVE_BIT = RNG.integers(0, 4096, (3, 16, 16), dtype=np.uint16)


def make_dicom(pixels: np.ndarray, photometric: str) -> Dataset:
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    ds.SOPClassUID = ds.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.12.1"
    ds.SOPInstanceUID = ds.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    ds.SeriesInstanceUID = generate_uid()
    ds.Modality = "XA"
    ds.NumberOfFrames, ds.Rows, ds.Columns = pixels.shape
    ds.SamplesPerPixel = 1
    ds.PhotometricInterpretation = photometric
    ds.PixelRepresentation = 0
    ds.BitsAllocated = 8 if pixels.dtype == np.uint8 else 16
    ds.BitsStored = 8 if pixels.dtype == np.uint8 else 12
    ds.HighBit = ds.BitsStored - 1
    ds.PixelData = pixels.tobytes()
    return ds


def min_max(raw: np.ndarray) -> np.ndarray:
    values = raw.astype(np.float32)
    return ((values - values.min()) / (values.max() - values.min()) * 255).astype(np.uint8)


CASES = [
    ("MONOCHROME2", EIGHT_BIT, EIGHT_BIT),
    ("MONOCHROME1", EIGHT_BIT, 255 - EIGHT_BIT),
    ("MONOCHROME2", TWELVE_BIT, min_max(TWELVE_BIT)),
    ("MONOCHROME1", TWELVE_BIT, 255 - min_max(TWELVE_BIT)),
]
CASE_IDS = ["8bit-mono2-unchanged", "8bit-mono1", "12bit-mono2", "12bit-mono1"]


class _Captured(Exception):
    pass

import logic
from logic import CustomPredictionService


@pytest.mark.parametrize("photometric,raw,expected", CASES, ids=CASE_IDS)
def test_video_encoding_receives_training_uint8_frames(monkeypatch, photometric, raw, expected):
    captured = []

    def capture(video):
        captured.append(np.array(video))
        raise _Captured

    monkeypatch.setattr(logic, "training_video_frames", capture)
    with pytest.raises(_Captured):
        CustomPredictionService()._process_dicom(make_dicom(raw, photometric))
    assert captured[0].dtype == np.uint8
    assert np.array_equal(captured[0], expected)


def test_dicom_becomes_one_model_clip():
    clip = CustomPredictionService()._process_dicom(make_dicom(EIGHT_BIT, "MONOCHROME2"))
    assert clip.shape == (16, 224, 224)


def test_constant_high_bit_video_does_not_divide_by_zero():
    clip = CustomPredictionService()._process_dicom(make_dicom(np.full((3, 16, 16), 700, np.uint16), "MONOCHROME2"))
    assert clip.max() < 0.05
