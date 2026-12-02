"""Oversized RLE angiograms must be refused before the declared frame is allocated.

DeepCORO-MACE prediction base64-decodes the DICOM the API stored and calls
``pixel_array`` before it looks at rows, columns, or frame count. pydicom 3.0.2
allocates that declared frame (``np.empty`` of every frame, then an RLE
``bytearray``) before it checks that the compressed bytes expand to that size.
These tests fail while that allocation still happens, and they pass once the
model returns an error without asking the decoder for the declared frame.

A normal 8x8 RLE angiogram still has to reach the decoder. The ceiling below is
only the size at which this process stops the allocation so the suite can run;
the attack instances declare about 2 GiB and are a few hundred bytes on disk.
"""

import asyncio
import base64
import json
import sys
from io import BytesIO
from pathlib import Path

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate
from pydicom.uid import RLELossless, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import CustomPredictionService
from pydicom.pixels.decoders import base as decoder_base
from pydicom.pixels.decoders import rle as rle_decoder
from utils.http_utils import PredictRequest

# Allocations at or above this size are the declared-frame blow-up. The attack
# instances are far larger; a fix must not reach the allocator at all.
ALLOCATION_CEILING = 64 * 1024 * 1024
XA_SOP = "1.2.840.10008.5.1.4.1.1.12.1"


def _rle_frame(rows: int, columns: int, payload: bytes | None = None) -> bytes:
    """One 8-bit RLE segment. The default payload expands to a single byte."""
    if payload is None:
        payload = bytes([0, 0x7F])
    header = (1).to_bytes(4, "little") + (64).to_bytes(4, "little") + bytes(64 - 8)
    return header + payload


def _repeat_payload(count: int, value: int = 0) -> bytes:
    """RLE literal-repeat that expands to exactly ``count`` bytes (1..128)."""
    if not 1 <= count <= 128:
        raise ValueError(count)
    return bytes([257 - count, value])


def _angiogram(rows: int, columns: int, frames: int, frame: bytes) -> bytes:
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.TransferSyntaxUID = RLELossless
    ds.file_meta.MediaStorageSOPClassUID = XA_SOP
    ds.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    ds.SOPClassUID = XA_SOP
    ds.SOPInstanceUID = ds.file_meta.MediaStorageSOPInstanceUID
    ds.StudyInstanceUID = "1.2.826.0.1.3680043.10.543.1"
    ds.SeriesInstanceUID = generate_uid()
    ds.Modality = "XA"
    ds.SeriesNumber = 1
    ds.InstanceNumber = 1
    ds.Rows = rows
    ds.Columns = columns
    ds.NumberOfFrames = frames
    ds.SamplesPerPixel = 1
    ds.PhotometricInterpretation = "MONOCHROME2"
    ds.PixelRepresentation = 0
    ds.BitsAllocated = 8
    ds.BitsStored = 8
    ds.HighBit = 7
    ds.PixelData = encapsulate([frame])
    buf = BytesIO()
    ds.save_as(buf, enforce_file_format=True)
    return buf.getvalue()


def _request(blobs: list[bytes], output_mode: str) -> PredictRequest:
    images = {1: {index + 1: base64.b64encode(blob).decode("ascii") for index, blob in enumerate(blobs)}}
    return PredictRequest(seriesInstanceImages=images, outputMode=output_mode)


class _FrameAllocator:
    """Records decoder allocations and refuses to build a multi-megabyte frame."""

    def __init__(self):
        self.sizes: list[int] = []
        self._empty = decoder_base.np.empty
        self._bytearray = bytearray

    def install(self):
        tracker = self

        def empty(shape, dtype=None, order="C", *args, **kwargs):
            itemsize = np.dtype(np.float64 if dtype is None else dtype).itemsize
            nbytes = int(itemsize) * int(np.prod(shape))
            tracker.sizes.append(nbytes)
            if nbytes >= ALLOCATION_CEILING:
                raise MemoryError("declared frame")
            return tracker._empty(shape, dtype=dtype, order=order, *args, **kwargs)

        def bytearray(source=0):
            if isinstance(source, int) and source >= ALLOCATION_CEILING:
                tracker.sizes.append(source)
                raise MemoryError("declared RLE frame")
            return tracker._bytearray(source)

        decoder_base.np.empty = empty
        rle_decoder.bytearray = bytearray

    def restore(self):
        decoder_base.np.empty = self._empty
        rle_decoder.bytearray = self._bytearray

    def oversized(self) -> list[int]:
        return [size for size in self.sizes if size >= ALLOCATION_CEILING]


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", json.loads(
        (ROOT / "models/class_mapping.json").read_text()), raising=False)
    monkeypatch.setattr(CustomPredictionService, "model_config", json.loads(
        (ROOT / "models/config.json").read_text()), raising=False)
    monkeypatch.setattr(CustomPredictionService, "models", {}, raising=False)
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True, raising=False)
    monkeypatch.setattr(CustomPredictionService, "supported_output_modes", ["HTML", "JSON"], raising=False)
    return CustomPredictionService.__new__(CustomPredictionService)


def _predict(service, request, tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    allocator = _FrameAllocator()
    allocator.install()
    try:
        success, response = asyncio.run(service.predict(request))
    finally:
        allocator.restore()
    return success, response, allocator


def test_small_rle_angiogram_still_reaches_the_decoder(service, tmp_path, monkeypatch):
    frame = _rle_frame(8, 8, _repeat_payload(64))
    blob = _angiogram(8, 8, 1, frame)
    success, response, allocator = _predict(service, _request([blob], "JSON"), tmp_path, monkeypatch)
    assert allocator.oversized() == []
    assert allocator.sizes, "a normal RLE frame was rejected before decode"
    assert success is True
    assert response["diagnosis"]


@pytest.mark.parametrize("output_mode", ["JSON", "HTML"])
@pytest.mark.parametrize(
    ("rows", "columns", "frames"),
    [
        (46340, 46340, 1),
        (1024, 1024, 2048),
    ],
    ids=["declared-rows-columns", "declared-frame-count"],
)
def test_predict_rejects_oversized_rle_before_allocating_the_frame(
    service, tmp_path, monkeypatch, output_mode, rows, columns, frames
):
    blob = _angiogram(rows, columns, frames, _rle_frame(rows, columns))
    assert len(blob) < 4096
    success, response, allocator = _predict(
        service, _request([blob], output_mode), tmp_path, monkeypatch
    )
    assert allocator.oversized() == [], allocator.sizes
    assert success is False
    assert response.status_code >= 400
    assert list(tmp_path.glob("*.avi")) == []


def test_oversized_instance_is_the_one_that_must_not_be_decoded(service, tmp_path, monkeypatch):
    """A small instance in the same request must not authorize the oversized one."""
    small = _angiogram(8, 8, 1, _rle_frame(8, 8, _repeat_payload(64)))
    huge = _angiogram(46340, 46340, 1, _rle_frame(46340, 46340))
    success, response, allocator = _predict(
        service, _request([small, huge], "JSON"), tmp_path, monkeypatch
    )
    assert allocator.oversized() == [], allocator.sizes
    assert success is False
    assert response.status_code >= 400
    assert list(tmp_path.glob("*.avi")) == []
