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


# --- colour, stills, non-finite values and host failures, through the real functions ---------------------------

import cv2
import models.procedure_view as procedure_view
from models.procedure_view import VideoEncodingError, to_grayscale, training_video_frames
from pydicom.pixels.processing import convert_color_space
from utils.dicom_pixels import decode_pixel_array


def make_colour(pixels: np.ndarray, photometric: str) -> Dataset:
    ds = make_dicom(pixels[..., 0], photometric)
    ds.SamplesPerPixel, ds.PlanarConfiguration = 3, 0
    ds.BitsStored = ds.BitsAllocated
    ds.HighBit = ds.BitsStored - 1
    ds.PixelData = pixels.tobytes()
    return ds


COLOUR = RNG.integers(0, 256, (3, 16, 16, 3), dtype=np.uint8)
LUMA = np.stack([cv2.cvtColor(frame, cv2.COLOR_RGB2GRAY) for frame in COLOUR])


def test_ybr_pixel_data_is_already_rgb_when_it_is_reduced_to_gray():
    stored = convert_color_space(COLOUR, "RGB", "YBR_FULL")
    decoded = decode_pixel_array(make_colour(stored, "YBR_FULL"))
    assert np.abs(decoded.astype(int) - COLOUR).max() <= 1  # rounding of the two conversions
    assert np.abs(to_grayscale(decoded).astype(int) - LUMA).max() <= 1
    assert np.abs(to_grayscale(stored).astype(int) - LUMA).max() > 20  # what a missing conversion would give


def _frames_to_encode(monkeypatch, dicom):
    captured = []

    def capture(video):
        captured.append(np.array(video))
        raise _Captured

    monkeypatch.setattr(logic, "training_video_frames", capture)
    with pytest.raises(_Captured):
        CustomPredictionService()._process_dicom(dicom)
    return captured[0]


def test_rgb_becomes_luma(monkeypatch):
    assert np.array_equal(_frames_to_encode(monkeypatch, make_colour(COLOUR, "RGB")), LUMA)


def test_high_bit_colour_is_reduced_to_gray_before_the_min_max(monkeypatch):
    pixels = COLOUR.astype(np.uint16) * 16
    pixels[0, 0, 0] = (65535, 0, 0)  # one saturated channel must not set the range of the gray video
    luma = np.stack([cv2.cvtColor(frame, cv2.COLOR_RGB2GRAY) for frame in pixels])
    assert np.array_equal(_frames_to_encode(monkeypatch, make_colour(pixels, "RGB")), min_max(luma))


def make_float(values: np.ndarray) -> Dataset:
    ds = make_dicom(TWELVE_BIT, "MONOCHROME2")
    del ds.PixelData, ds.BitsStored, ds.HighBit, ds.PixelRepresentation
    ds.BitsAllocated = 32
    ds.FloatPixelData = values.astype(np.float32).tobytes()
    return ds


@pytest.mark.parametrize("bad", [np.nan, np.inf, -np.inf])
def test_non_finite_pixels_are_unreadable(bad):
    values = TWELVE_BIT.astype(np.float32)
    assert CustomPredictionService()._prepare(make_float(values)).shape == (16, 224, 224)
    values[1, 2, 3] = bad
    assert CustomPredictionService()._prepare(make_float(values)).code == "unreadable_pixels"


@pytest.mark.parametrize("still", ["gray", "colour", "no pixel data", "unsupported transfer syntax"])
def test_a_still_is_not_multi_frame_whether_or_not_it_can_be_read(still):
    ds = make_colour(COLOUR[:1], "RGB") if still == "colour" else make_dicom(EIGHT_BIT[:1], "MONOCHROME2")
    if still == "no pixel data":
        del ds.PixelData, ds.NumberOfFrames
    if still == "unsupported transfer syntax":
        ds.file_meta.TransferSyntaxUID = "1.2.840.10008.1.2.4.100"
    assert CustomPredictionService()._prepare(ds).code == "not_multi_frame"


class _BrokenWriter:
    """A disk that is full: OpenCV reports nothing and the file is missing or short."""

    def __init__(self, opened, kept):
        self.opened, self.kept, self.writer = opened, kept, None

    def __call__(self, *args):
        self.writer = _WRITER(*args)
        return self

    def isOpened(self):
        return self.opened

    def write(self, frame):
        if self.kept > 0:
            self.kept -= 1
            self.writer.write(frame)

    def release(self):
        self.writer.release()


_WRITER = cv2.VideoWriter


@pytest.mark.parametrize("opened, kept", [(False, 0), (True, 0), (True, 2)])
def test_a_failed_video_encoding_is_a_host_failure(monkeypatch, opened, kept):
    monkeypatch.setattr(procedure_view.cv2, "VideoWriter", _BrokenWriter(opened, kept))
    with pytest.raises(VideoEncodingError):
        CustomPredictionService()._prepare(make_dicom(EIGHT_BIT, "MONOCHROME2"))


def test_no_space_for_the_temporary_directory_is_a_host_failure(monkeypatch):
    def full(*_args, **_kwargs):
        raise OSError(28, "No space left on device")

    monkeypatch.setattr(procedure_view.tempfile, "TemporaryDirectory", full)
    with pytest.raises(OSError):
        CustomPredictionService()._prepare(make_dicom(EIGHT_BIT, "MONOCHROME2"))


def test_memory_error_hidden_by_the_decoder_is_a_host_failure(monkeypatch):
    import utils.dicom_pixels as dicom_pixels

    def out_of_memory(_dicom):
        try:
            raise MemoryError
        except MemoryError:
            raise dicom_pixels.PixelDataError("unreadable encapsulated pixel data") from None

    monkeypatch.setattr(dicom_pixels, "check_pixel_data", out_of_memory)
    with pytest.raises(dicom_pixels.PixelDataError):
        CustomPredictionService()._prepare(make_dicom(EIGHT_BIT, "MONOCHROME2"))


def test_empty_frames_are_an_input_error():
    with pytest.raises(ValueError):
        training_video_frames(np.zeros((0, 16, 16), np.uint8))


@pytest.mark.parametrize("low, high", [(-2e38, 2e38), (-3.4e38, 3.4e38)])
def test_a_float_range_that_overflows_is_unreadable_not_black(low, high):
    values = np.linspace(low, high, TWELVE_BIT.size, dtype=np.float32).reshape(TWELVE_BIT.shape)
    assert np.isfinite(values).all()
    assert CustomPredictionService()._prepare(make_float(values)).code == "unreadable_pixels"


def test_a_large_float_range_that_fits_is_scaled():
    values = np.linspace(-1e38, 1e38, TWELVE_BIT.size, dtype=np.float32).reshape(TWELVE_BIT.shape)
    scaled = procedure_view.to_training_uint8(values)
    assert scaled.min() == 0 and scaled.max() == 255 and len(np.unique(scaled)) > 200


def test_the_integer_conversion_is_exactly_that_of_the_reference_script():
    for raw in (TWELVE_BIT, TWELVE_BIT.astype(np.int16) - 2048, RNG.integers(0, 65536, (3, 16, 16), dtype=np.uint16)):
        a = raw.astype(np.float32)
        expected = ((a - a.min()) / max(a.max() - a.min(), 1) * 255).astype(np.uint8)  # infer_v2.py
        assert np.array_equal(procedure_view.to_training_uint8(raw), expected)


def test_a_real_torch_allocation_failure_is_a_host_failure(monkeypatch):
    import torch

    monkeypatch.setattr(logic, "frames_to_clip", lambda _frames: torch.empty(2**50))
    with pytest.raises(RuntimeError, match="DefaultCPUAllocator"):
        CustomPredictionService()._prepare(make_dicom(EIGHT_BIT, "MONOCHROME2"))


@pytest.mark.parametrize("message, host", [
    ("Unable to decode as exceptions were raised by all available plugins:\n  pylibjpeg: Unable to allocate 1. GiB", True),
    ("CUDA out of memory. Tried to allocate 20.00 MiB", True),
    ("Unable to decode as exceptions were raised by all available plugins:\n  pylibjpeg: invalid marker", False),
])
def test_only_a_memory_text_makes_a_runtime_error_a_host_failure(monkeypatch, message, host):
    def fail(_dicom):
        raise RuntimeError(message)

    monkeypatch.setattr(logic, "decode_pixel_array", fail)
    if host:
        with pytest.raises(RuntimeError):
            CustomPredictionService()._prepare(make_dicom(EIGHT_BIT, "MONOCHROME2"))
    else:
        assert CustomPredictionService()._prepare(make_dicom(EIGHT_BIT, "MONOCHROME2")).code == "unreadable_pixels"
