"""High-bit and MONOCHROME1 DICOM input, using synthetic pixel data (no PHI).

8-bit MONOCHROME2 input must stay byte-identical to the previous behaviour; 12-bit input
must be scaled by the min-max of the whole video and truncated, like the training videos, and
MONOCHROME1 input inverted (``models.procedure_view.to_training_uint8``).
"""

import errno
import os
import pkgutil
import subprocess
import sys
from io import BytesIO
from pathlib import Path

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate, generate_frames
from pydicom.uid import JPEG2000Lossless, JPEGBaseline8Bit, RLELossless, ExplicitVRLittleEndian, generate_uid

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
from utils.dicom_pixels import check_pixel_data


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


def make_compressed(syntax, pixels: np.ndarray = EIGHT_BIT) -> Dataset:
    from PIL import Image

    ds = make_dicom(pixels, "MONOCHROME2")
    if syntax == RLELossless:
        ds.compress(RLELossless)
        return ds
    frames = []
    for frame in pixels:
        buffer = BytesIO()
        Image.fromarray(frame).save(buffer, format="JPEG" if syntax == JPEGBaseline8Bit else "JPEG2000", **(
            {} if syntax == JPEGBaseline8Bit else {"no_jp2": True}))
        frames.append(buffer.getvalue())
    ds.file_meta.TransferSyntaxUID = syntax
    ds.PixelData = encapsulate(frames)
    ds["PixelData"].VR = "OB"
    return ds


# What the plugin of each transfer syntax calls to decode one frame. Failing there runs pydicom's own plugin and the
# wrapper around it, which keeps only the text of an exception.
SYNTAXES = pytest.mark.parametrize("syntax, target", [
    (RLELossless, "pydicom.pixels.decoders.rle._rle_decode_frame"),
    (JPEGBaseline8Bit, "PIL.Image.Image.tobytes"),
    (JPEG2000Lossless, "PIL.Image.Image.tobytes"),
], ids=["rle", "jpeg", "jpeg2000"])


def fail_from_frame(monkeypatch, target: str, first: int, error: Exception) -> list:
    """Raise ``error`` from the ``first`` decoded frame on; earlier frames are really decoded."""
    module, name = target.rsplit(".", 1)
    owner = pkgutil.resolve_name(module)
    real, calls = getattr(owner, name), []

    def decode(*args, **kwargs):
        calls.append(1)
        if len(calls) >= first:
            raise error
        return real(*args, **kwargs)

    monkeypatch.setattr(owner, name, decode)
    return calls


@SYNTAXES
@pytest.mark.parametrize("first", [1, 2], ids=["first-frame", "later-frame"])
@pytest.mark.parametrize("error", [
    MemoryError(), OSError(errno.ENOMEM, "x"), OSError("out of memory when reading image file"),
], ids=["bare-memory-error", "enomem", "pillow-codec-memory"])
def test_memory_exhaustion_inside_a_decoder_plugin_fails_the_request(monkeypatch, syntax, target, first, error):
    dicom = make_compressed(syntax)
    calls = fail_from_frame(monkeypatch, target, first, error)
    with pytest.raises(type(error)) as raised:
        CustomPredictionService()._prepare(dicom)
    assert raised.value is error
    assert len(calls) == first  # not retried


@SYNTAXES
@pytest.mark.parametrize("error", [
    AssertionError(),  # no text either, but not the host
    OSError("broken data stream when reading image file"), OSError("image file is truncated"),
], ids=["no-text", "pillow-broken", "pillow-truncated"])
def test_another_decoder_error_is_an_unreadable_video(monkeypatch, syntax, target, error):
    dicom = make_compressed(syntax)
    calls = fail_from_frame(monkeypatch, target, 2, error)
    assert CustomPredictionService()._prepare(dicom).code == "unreadable_pixels"
    assert len(calls) == 3  # the first frame, the second, and pydicom's retry of the second


@pytest.mark.parametrize("syntax, start_of_data", [
    (JPEGBaseline8Bit, b"\xff\xda"), (JPEG2000Lossless, b"\xff\x93"),
], ids=["jpeg", "jpeg2000"])
def test_a_frame_damaged_after_a_valid_header_is_an_unreadable_video(monkeypatch, syntax, start_of_data):
    """The geometry checks accept the frame, Pillow itself fails on it, and there is memory: the file is bad."""
    dicom = make_compressed(syntax)
    frames = list(generate_frames(dicom.PixelData, number_of_frames=3))
    frames[1] = frames[1][:frames[1].index(start_of_data) + 2]
    dicom.PixelData = encapsulate(frames)
    check_pixel_data(dicom)
    short, real = [], logic.decoder_memory_is_short
    monkeypatch.setattr(logic, "decoder_memory_is_short", lambda runner: short.append(real(runner)) or short[-1])
    assert CustomPredictionService()._prepare(dicom).code == "unreadable_pixels"
    assert short and not any(short)  # asked only after an OSError of the plugin


@pytest.mark.parametrize("syntax", [RLELossless, JPEGBaseline8Bit, JPEG2000Lossless], ids=["rle", "jpeg", "jpeg2000"])
def test_a_corrupt_compressed_frame_is_an_unreadable_video(syntax):
    """Refused by the geometry checks, before a decoder sees it."""
    dicom = make_compressed(syntax)
    dicom.PixelData = encapsulate([b"\x01\x02" * 40] * 3)
    assert CustomPredictionService()._prepare(dicom).code == "unreadable_pixels"


@pytest.mark.parametrize("syntax", [RLELossless, JPEGBaseline8Bit, JPEG2000Lossless], ids=["rle", "jpeg", "jpeg2000"])
def test_guarded_decoders_return_the_pixels_of_the_plugin(syntax):
    from pydicom.pixels import get_decoder

    dicom = make_compressed(syntax)
    decoder = get_decoder(syntax)
    guarded = dict(decoder._available)
    assert guarded and all(plugin.guarded for plugin in guarded.values())
    pixels = logic.decode_video(dicom)
    try:
        decoder._available.update({name: plugin.__wrapped__ for name, plugin in guarded.items()})
        plain = logic.decode_pixel_array(dicom)
    finally:
        decoder._available.update(guarded)
    assert pixels.dtype == plain.dtype and np.array_equal(pixels, plain)
    if syntax != JPEGBaseline8Bit:
        assert np.array_equal(pixels, EIGHT_BIT)


# Lowers the address space limit of its own process step by step while it decodes, so allocations really fail, in
# Python, NumPy and the C codecs. Prints the outcomes seen.
EXHAUST = """
import re, resource, sys
sys.path[:0] = sys.argv[1:3]
import numpy as np
import test_dicom_pixels as t
from logic import CustomPredictionService, RunError

SIDE = 1000
video = np.broadcast_to((np.arange(SIDE) // 32).astype(np.uint8), (4, SIDE, SIDE)).copy()
dicom = t.make_compressed(sys.argv[3], video)
service = CustomPredictionService()
service._process_dicom(dicom)  # imports and thread pools
_, hard = resource.getrlimit(resource.RLIMIT_AS)
outcomes = set()
for quarter_mib in range(0, 120, 2):
    used = int(re.search(r"VmSize:\\s+(\\d+)", open("/proc/self/status").read())[1]) * 1024
    resource.setrlimit(resource.RLIMIT_AS, (used + quarter_mib * 2**18, hard))
    try:
        t.logic.decode_video(dicom)
        outcome = "decoded"
    except Exception as exc:
        outcome = "host" if t.logic.host_failure(exc) else "unreadable"
    finally:
        resource.setrlimit(resource.RLIMIT_AS, (hard, hard))
    outcomes.add(outcome)
print(*sorted(outcomes))
"""


@pytest.mark.skipif(sys.platform != "linux", reason="needs RLIMIT_AS")
@pytest.mark.parametrize("syntax", [RLELossless, JPEGBaseline8Bit, JPEG2000Lossless], ids=["rle", "jpeg", "jpeg2000"])
def test_real_memory_exhaustion_is_never_an_unreadable_video(syntax):
    # Fresh allocations every time, instead of memory that malloc kept from the previous decode.
    env = {**os.environ, "MALLOC_MMAP_THRESHOLD_": "16384", "MALLOC_TRIM_THRESHOLD_": "0", "MALLOC_ARENA_MAX": "1"}
    done = subprocess.run([sys.executable, "-W", "ignore", "-c", EXHAUST, str(ROOT), str(ROOT / "tests"), syntax],
                          env=env, capture_output=True, text=True, timeout=300)
    assert done.returncode == 0, done.stderr[-2000:]
    assert done.stdout.split() == ["decoded", "host"]
