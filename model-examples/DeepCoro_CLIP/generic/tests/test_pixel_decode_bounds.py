"""Oversized DICOM frames must be refused before the pixel decoder allocates them.

``process_dicom_video`` and the VasoVision run filter both call pydicom before
they look at rows, columns, frames or the declared uncompressed size. The
fixtures below are real RLE encodings of a constant image: the file is far
smaller than the frame, and decoding it reserves the declared buffer. pydicom
3.0.2, pinned by this image, does the same for a truncated RLE payload.

These tests fail while that order stands. They pass when every decode below
refuses a frame outside the bounds without allocating the declared buffer
and without leaving a file behind. A check that still calls the decoder
fails the allocation assertion.
"""

import asyncio
import base64
import sys
import tracemalloc
from io import BytesIO
from pathlib import Path

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate, generate_frames
from pydicom.uid import ExplicitVRLittleEndian, RLELossless, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

pytest.importorskip("torch")
pytest.importorskip("cv2")

from logic import CustomPredictionService, process_dicom_video  # noqa: E402
from models.run_filter import RunFilter  # noqa: E402
from utils.http_utils import PredictRequest  # noqa: E402

# Caps the handlers must enforce before decoding. A 1024-square 8-bit run of up to
# 1024 frames fits; every fixture in OVERSIZED exceeds one of these.
MAX_ROWS = 2048
MAX_COLUMNS = 2048
MAX_FRAMES = 2048
MAX_UNCOMPRESSED_BYTES = 1024 * 1024 * 1024
# Peak traced allocation allowed while refusing. Every fixture below declares
# more than this, and pydicom 3.0.2 reserves that declared buffer up front.
DECODE_BUDGET_BYTES = 4 * 1024 * 1024

XA_SOP = "1.2.840.10008.5.1.4.1.1.12.1"


def _part10(ds: Dataset) -> tuple[Dataset, bytes]:
    buf = BytesIO()
    ds.save_as(buf, enforce_file_format=True)
    raw = buf.getvalue()
    assert raw[128:132] == b"DICM"
    return pydicom_read(raw), raw


def pydicom_read(raw: bytes) -> Dataset:
    import pydicom

    return pydicom.dcmread(BytesIO(raw))


def _base_dataset() -> Dataset:
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.MediaStorageSOPClassUID = XA_SOP
    ds.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    ds.SOPClassUID = XA_SOP
    ds.SOPInstanceUID = ds.file_meta.MediaStorageSOPInstanceUID
    ds.SeriesInstanceUID = generate_uid()
    ds.StudyInstanceUID = generate_uid()
    ds.SeriesNumber = 1
    ds.InstanceNumber = 1
    ds.Modality = "XA"
    ds.SamplesPerPixel = 1
    ds.PhotometricInterpretation = "MONOCHROME2"
    ds.PixelRepresentation = 0
    return ds


def _rle_frame(rows: int, columns: int, bits: int) -> bytes:
    """One RLE Lossless frame of zeros, encoded by pydicom."""
    one = _base_dataset()
    one.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    one.Rows, one.Columns, one.NumberOfFrames = rows, columns, 1
    one.BitsAllocated = one.BitsStored = bits
    one.HighBit = bits - 1
    one.PixelData = np.zeros((rows, columns), dtype=np.uint8 if bits == 8 else np.uint16).tobytes()
    one.compress(RLELossless, encoding_plugin="pydicom")
    return next(generate_frames(one.PixelData, number_of_frames=1))


def declared_rle(rows: int, columns: int, frames: int, bits: int = 8) -> tuple[Dataset, bytes, int]:
    """Constant frame whose RLE payload is tiny and whose declared buffer is not.

    The pixels really do expand to ``declared`` bytes, so refusing only after
    a decoder error is not enough. The decoder must not be called.
    """
    # Encode one constant frame and repeat it, so a fixture past the byte cap is never built in memory.
    frame = _rle_frame(rows, columns, bits)
    ds = _base_dataset()
    ds.file_meta.TransferSyntaxUID = RLELossless
    ds.Rows = rows
    ds.Columns = columns
    ds.NumberOfFrames = frames
    ds.BitsAllocated = bits
    ds.BitsStored = bits
    ds.HighBit = bits - 1
    ds.PixelData = encapsulate([frame] * frames)
    decoded, raw = _part10(ds)
    declared = rows * columns * frames * (bits // 8)
    assert decoded.file_meta.TransferSyntaxUID == RLELossless
    assert len(raw) < declared // 8
    assert declared > DECODE_BUDGET_BYTES
    return decoded, raw, declared


def small_rle() -> Dataset:
    ds = _base_dataset()
    ds.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    frames, rows, columns = 4, 32, 32
    ds.Rows, ds.Columns, ds.NumberOfFrames = rows, columns, frames
    ds.BitsAllocated = ds.BitsStored = 8
    ds.HighBit = 7
    ds.PixelData = np.arange(frames * rows * columns, dtype=np.uint8).reshape(frames, rows, columns).tobytes()
    ds.compress(RLELossless, encoding_plugin="pydicom")
    decoded, _ = _part10(ds)
    return decoded


def _assert_refused_before_allocation(decode, declared: int) -> None:
    tracemalloc.start()
    try:
        try:
            result = decode()
        except Exception:
            result = None
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    assert result is None
    assert peak < DECODE_BUDGET_BYTES, f"decoder reserved {peak} bytes for a {declared}-byte declared frame"


def _run_filter() -> RunFilter:
    filt = RunFilter.__new__(RunFilter)
    filt.cfg = {"resize": 224, "frames": 72, "mean": [0.0, 0.0, 0.0], "std": [1.0, 1.0, 1.0]}
    return filt


OVERSIZED = [
    pytest.param(8192, 1024, 1, 8, id="rows"),
    pytest.param(1024, 8192, 1, 8, id="columns"),
    pytest.param(128, 128, 2049, 8, id="frames"),
    pytest.param(2048, 2048, 257, 8, id="uncompressed-size"),
    pytest.param(2048, 2048, 129, 16, id="bits-allocated"),
]


@pytest.mark.parametrize("rows,columns,frames,bits", OVERSIZED)
def test_process_dicom_video_refuses_oversized_rle_before_decoding(tmp_path, rows, columns, frames, bits):
    dicom, _, declared = declared_rle(rows, columns, frames, bits)
    assert rows > MAX_ROWS or columns > MAX_COLUMNS or frames > MAX_FRAMES or declared > MAX_UNCOMPRESSED_BYTES
    output = tmp_path / "stenosis.avi"

    _assert_refused_before_allocation(lambda: process_dicom_video(dicom, str(output)), declared)

    assert not output.exists()
    assert list(tmp_path.glob("*.avi")) == []


@pytest.mark.parametrize("rows,columns,frames,bits", OVERSIZED)
def test_run_filter_refuses_oversized_rle_before_decoding(tmp_path, monkeypatch, rows, columns, frames, bits):
    monkeypatch.chdir(tmp_path)
    dicom, _, declared = declared_rle(rows, columns, frames, bits)

    _assert_refused_before_allocation(lambda: _run_filter()._video(dicom), declared)

    assert list(tmp_path.glob("*.avi")) == []


def test_small_rle_angiogram_still_decodes(tmp_path):
    output = tmp_path / "small.avi"
    assert process_dicom_video(small_rle(), str(output)) == str(output)
    assert output.stat().st_size > 0


def _predict_request(raw: bytes, metadata: dict | None) -> PredictRequest:
    encoded = base64.b64encode(raw).decode("ascii")
    return PredictRequest(
        seriesInstanceImages={1: {1: encoded}},
        outputMode="JSON" if metadata is None else "HTML",
        additionalMetadata=metadata,
    )


def _service(filt: RunFilter) -> CustomPredictionService:
    CustomPredictionService.model_config = {
        "VideoMILWrapper": {"num_videos": 10, "stride": 1, "resize": 224},
        "VideoEncoder": {"num_frames": 16, "dataset_mean": [0.0, 0.0, 0.0], "dataset_std": [1.0, 1.0, 1.0]},
    }
    CustomPredictionService.models["run_filter"] = filt
    return CustomPredictionService()


def test_json_predict_refuses_oversized_rle_before_the_run_filter_decodes(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    dicom, raw, declared = declared_rle(8192, 1024, 1)
    service = _service(_run_filter())
    tracemalloc.start()
    try:
        try:
            asyncio.run(service._handle_json_output(_predict_request(raw, None)))
        except Exception:
            pass
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    assert peak < DECODE_BUDGET_BYTES, f"JSON predict reserved {peak} bytes before refusing a {declared}-byte frame"
    assert list(tmp_path.glob("*.avi")) == []
    assert dicom.file_meta.TransferSyntaxUID == RLELossless


def test_html_predict_refuses_oversized_rle_before_scoring_decodes(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    _, raw, declared = declared_rle(1024, 8192, 1)
    reloaded = pydicom_read(raw)
    metadata = {str(reloaded.SeriesInstanceUID): {"main_structure": "Left Coronary", "status": "diagnostic"}}
    service = _service(_run_filter())
    tracemalloc.start()
    try:
        try:
            asyncio.run(service._handle_html_output(_predict_request(raw, metadata)))
        except Exception:
            pass
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    assert peak < DECODE_BUDGET_BYTES, f"HTML predict reserved {peak} bytes before refusing a {declared}-byte frame"
    assert list(tmp_path.glob("*.avi")) == []
