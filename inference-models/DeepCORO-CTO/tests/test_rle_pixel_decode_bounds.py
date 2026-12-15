"""Oversized RLE angiograms must be rejected before pixel decode.

pydicom 3.0.2, pinned in requirements.txt, allocates an RLE frame from the
declared rows, columns, samples and bits before it checks that the compressed
bytes expand to that size (pixels/decoders/rle.py, the bytearray preallocation,
and pixels/decoders/base.py, the numpy preallocation of every frame). A few
hundred bytes of DICOM are enough. The prediction path must refuse that
geometry and return an error, without writing a file.

A study that fits the caps below must still decode. Caps:

* rows and columns at most 2048
* frames at most 2048
* samples per pixel 1 or 3, bits allocated 8 or 16
* uncompressed size rows * columns * samples * (bits/8) * frames at most 1 GiB
"""

from __future__ import annotations

import asyncio
import base64
import json
import struct
import sys
import tracemalloc
from io import BytesIO
from pathlib import Path

import pydicom
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate
from pydicom.uid import RLELossless

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic  # noqa: E402
from utils.http_utils import PredictRequest  # noqa: E402

MAX_ROWS = 2048
MAX_COLUMNS = 2048
MAX_FRAMES = 2048
MAX_DECODED_BYTES = 1024 * 1024 * 1024
# Peak Python allocation allowed while refusing a study. Well under one declared frame.
REFUSAL_ALLOCATION_BYTES = 2 * 1024 * 1024
SERIES_UID = "1.2.840.113619.2.1"
XA_SOP = "1.2.840.10008.5.1.4.1.1.12.1"


def _repeat_segment(nbytes: int, value: int = 0) -> bytes:
    """RLE segment that expands to ``nbytes`` using the pydicom 3.0.2 decoder."""
    out = bytearray()
    remaining = nbytes
    while remaining:
        count = min(128, remaining)
        if count == 1:
            out += bytes((0, value))
        else:
            out += bytes((257 - count, value))
        remaining -= count
    return bytes(out)


def _rle_frame(segments: list[bytes]) -> bytes:
    header = struct.pack("<L", len(segments))
    offset = 64
    offsets = []
    for segment in segments:
        offsets.append(offset)
        offset += len(segment)
    header += struct.pack(f"<{len(segments)}L", *offsets)
    header += b"\x00" * (64 - len(header))
    return header + b"".join(segments)


def rle_xa_bytes(
    rows: int,
    columns: int,
    frames: int,
    *,
    bits_allocated: int = 8,
    samples: int = 1,
    short: bool = False,
) -> bytes:
    """XA instance. ``short`` keeps one RLE segment of two bytes, whatever the geometry says."""
    bytes_per_sample = bits_allocated // 8
    segment_count = samples * bytes_per_sample
    if short:
        segments = [_repeat_segment(2)]
        # One segment is only legal for 8-bit grayscale. Other geometries still
        # have to be refused before the decoder notices the segment count.
        if segment_count != 1:
            segments = [b"\xff\x00"]
    else:
        segments = [_repeat_segment(rows * columns) for _ in range(segment_count)]
    frame = _rle_frame(segments)
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.TransferSyntaxUID = RLELossless
    ds.file_meta.MediaStorageSOPClassUID = XA_SOP
    ds.file_meta.MediaStorageSOPInstanceUID = "1.2.3.4.5.6"
    ds.SOPClassUID = XA_SOP
    ds.SOPInstanceUID = "1.2.3.4.5.6"
    ds.StudyInstanceUID = "1.2.3"
    ds.SeriesInstanceUID = SERIES_UID
    ds.SeriesNumber = 1
    ds.InstanceNumber = 1
    ds.Modality = "XA"
    ds.Rows = rows
    ds.Columns = columns
    ds.NumberOfFrames = str(frames)
    ds.SamplesPerPixel = samples
    ds.PhotometricInterpretation = "RGB" if samples == 3 else "MONOCHROME2"
    if samples == 3:
        ds.PlanarConfiguration = 0
    ds.BitsAllocated = bits_allocated
    ds.BitsStored = bits_allocated
    ds.HighBit = bits_allocated - 1
    ds.PixelRepresentation = 0
    ds.PixelData = encapsulate([frame for _ in range(frames)])
    raw = BytesIO()
    ds.save_as(raw, enforce_file_format=True, little_endian=True, implicit_vr=False)
    return raw.getvalue()


def _load(blob: bytes) -> pydicom.Dataset:
    return pydicom.dcmread(BytesIO(blob))


def _decoded_bytes(rows: int, columns: int, frames: int, bits_allocated: int = 8, samples: int = 1) -> int:
    return rows * columns * samples * (bits_allocated // 8) * frames


@pytest.fixture
def service(monkeypatch, tmp_path):
    monkeypatch.chdir(tmp_path)
    previous_config = getattr(logic.CustomPredictionService, "model_config", None)
    previous = (
        previous_config,
        logic.CustomPredictionService.is_initialized,
        list(logic.CustomPredictionService.supported_output_modes),
    )
    logic.CustomPredictionService.model_config = json.loads((ROOT / "models" / "config.json").read_text())
    logic.CustomPredictionService.is_initialized = True
    logic.CustomPredictionService.supported_output_modes = ["HTML", "JSON"]
    yield logic.CustomPredictionService()
    (
        logic.CustomPredictionService.model_config,
        logic.CustomPredictionService.is_initialized,
        logic.CustomPredictionService.supported_output_modes,
    ) = previous


def _predict(service, blob: bytes, output_mode: str):
    request = PredictRequest(
        seriesInstanceImages={1: {1: base64.b64encode(blob).decode("ascii")}},
        outputMode=output_mode,
    )
    removed: list[str] = []
    original = logic.os.remove

    def spy(path):
        removed.append(path)
        return original(path)

    logic.os.remove = spy
    try:
        tracemalloc.start()
        tracemalloc.reset_peak()
        success, response = asyncio.run(service.predict(request))
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
        logic.os.remove = original
    return success, response, peak, removed


def _status(response) -> int:
    return int(getattr(response, "status_code", 0) or 0)


def test_within_cap_rle_angiogram_still_decodes(tmp_path):
    rows, columns, frames = 1024, 1024, 64
    assert _decoded_bytes(rows, columns, frames) <= MAX_DECODED_BYTES
    assert rows <= MAX_ROWS and columns <= MAX_COLUMNS and frames <= MAX_FRAMES
    blob = rle_xa_bytes(rows, columns, frames)
    dicom = _load(blob)
    destination = tmp_path / "within-cap.avi"
    assert logic._dicom_to_avi(dicom, str(destination)) == str(destination)
    assert destination.stat().st_size > 0


def test_short_rle_over_the_row_cap_is_refused_before_allocation(service, tmp_path):
    rows, columns, frames = 4096, 4096, 2
    assert rows > MAX_ROWS
    blob = rle_xa_bytes(rows, columns, frames, short=True)
    assert len(blob) < 4096

    dicom = _load(blob)
    destination = tmp_path / f"{SERIES_UID}.avi"
    tracemalloc.start()
    tracemalloc.reset_peak()
    try:
        decoded = logic._dicom_to_avi(dicom, str(destination))
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()

    assert peak < REFUSAL_ALLOCATION_BYTES
    assert decoded is None
    assert not destination.exists()
    assert list(tmp_path.iterdir()) == []

    for output_mode in ("JSON", "HTML"):
        success, response, peak, removed = _predict(service, blob, output_mode)
        assert peak < REFUSAL_ALLOCATION_BYTES
        assert success is False
        assert 400 <= _status(response) <= 500
        assert removed == []
        assert list(tmp_path.iterdir()) == []


def _decoder_calls(monkeypatch):
    """Record decoder allocations. Buffers past the cap are not actually taken."""
    calls: list[tuple[str, int]] = []
    real_empty = pydicom.pixels.decoders.base.np.empty
    real_decode = pydicom.pixels.decoders.rle._rle_decode_frame

    def empty(shape, dtype=None, order="C", *args, **kwargs):
        count = 1
        for part in shape if isinstance(shape, tuple) else (shape,):
            count *= int(part)
        itemsize = 1 if dtype is None else pydicom.pixels.decoders.base.np.dtype(dtype).itemsize
        nbytes = count * itemsize
        calls.append(("empty", nbytes))
        if nbytes > REFUSAL_ALLOCATION_BYTES:
            raise MemoryError("declared frame is over the test cap")
        return real_empty(shape, dtype, order, *args, **kwargs)

    def decode(src, rows, columns, nr_samples, nr_bits, segment_order=">"):
        nbytes = int(rows) * int(columns) * int(nr_samples) * (int(nr_bits) // 8)
        calls.append(("rle", nbytes))
        if nbytes > REFUSAL_ALLOCATION_BYTES:
            raise MemoryError("declared frame is over the test cap")
        return real_decode(src, rows, columns, nr_samples, nr_bits, segment_order)

    monkeypatch.setattr(pydicom.pixels.decoders.base.np, "empty", empty)
    monkeypatch.setattr(pydicom.pixels.decoders.rle, "_rle_decode_frame", decode)
    return calls


@pytest.mark.parametrize(
    ("rows", "columns", "frames", "bits"),
    [
        pytest.param(65535, 65535, 1, 8, id="declared-frame-fills-gigabytes"),
        pytest.param(64, 4096, 2, 8, id="columns-over-cap"),
        pytest.param(32, 32, 4096, 8, id="frames-over-cap"),
        pytest.param(2048, 2048, 129, 16, id="sixteen-bit-byte-cap"),
    ],
)
def test_prediction_refuses_oversized_geometry_before_pixel_decode(
    service, monkeypatch, tmp_path, rows, columns, frames, bits
):
    assert _decoded_bytes(rows, columns, frames, bits_allocated=bits) > MAX_DECODED_BYTES or (
        rows > MAX_ROWS or columns > MAX_COLUMNS or frames > MAX_FRAMES
    )
    calls = _decoder_calls(monkeypatch)
    blob = rle_xa_bytes(rows, columns, frames, bits_allocated=bits, short=True)
    assert len(blob) < 1024 * 1024
    assert _decoded_bytes(rows, columns, frames, bits_allocated=bits) > len(blob) * 4
    for output_mode in ("JSON", "HTML"):
        calls.clear()
        success, response, _peak, removed = _predict(service, blob, output_mode)
        assert calls == []
        assert success is False
        assert 400 <= _status(response) <= 500
        assert removed == []
        assert list(tmp_path.iterdir()) == []
