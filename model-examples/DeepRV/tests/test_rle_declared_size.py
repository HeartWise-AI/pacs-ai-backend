"""Declared-size RLE frames must be refused before they are allocated.

DeepRV pins pydicom 3.0.2. That release's RLE decoder reserves a buffer from
Rows, Columns, and Number of Frames before it checks that the compressed
bytes expand to that size. ``CustomPredictionService.predict`` (the handler
``/inference/predict`` calls after the weights load) base64-decodes the
request and reaches that decoder from both the JSON and HTML output modes.

These tests fail while that allocation still happens. A small valid RLE
frame must still be decoded.
"""

from __future__ import annotations

import asyncio
import base64
import json
import multiprocessing
import struct
import sys
import tempfile
from io import BytesIO
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]

# Larger than an angiogram frame this scorer resizes to 256, and large
# enough that the reserved buffer is visible in the process peak.
HUGE_EDGE = 8192
HUGE_FRAME_BYTES = HUGE_EDGE * HUGE_EDGE

# Modest frame geometry whose declared frame count makes the reserved
# buffer the product of all three dimensions.
MANY_EDGE = 512
MANY_FRAMES = 1024
MANY_FRAME_BYTES = MANY_EDGE * MANY_EDGE * MANY_FRAMES


def _rle_frame(segment: bytes) -> bytes:
    header = struct.pack("<L", 1) + struct.pack("<L", 64) + (b"\x00" * 56)
    if len(header) != 64:
        raise RuntimeError("RLE header must be 64 bytes")
    return header + segment


def _literal_segment(value: int = 0x11) -> bytes:
    """One RLE literal opcode that expands to a single byte."""
    return bytes((0, value))


def _repeat_segment(count: int, value: int = 0x11) -> bytes:
    """One RLE repeat opcode that expands to ``count`` bytes (2..128)."""
    if not 2 <= count <= 128:
        raise RuntimeError("repeat opcode covers 2..128 bytes")
    # pydicom 3.0.2: header_byte = opcode + 1; when header_byte > 129 the
    # next byte is repeated (258 - header_byte) times.
    return bytes((257 - count, value))


def _xa_rle_bytes(rows: int, columns: int, frames: int, segment: bytes, fragments: int = 1) -> bytes:
    from pydicom.dataset import Dataset, FileMetaDataset
    from pydicom.encaps import encapsulate
    from pydicom.uid import RLELossless, generate_uid

    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = RLELossless
    dataset.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.12.1"
    dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
    dataset.StudyInstanceUID = generate_uid()
    dataset.SeriesInstanceUID = generate_uid()
    dataset.Modality = "XA"
    dataset.SeriesNumber = 1
    dataset.InstanceNumber = 1
    dataset.Rows = rows
    dataset.Columns = columns
    dataset.NumberOfFrames = frames
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.PixelRepresentation = 0
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelData = encapsulate([_rle_frame(segment) for _ in range(fragments)])
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()


def _status_kb() -> tuple[int, int]:
    peak = hwm = 0
    with open("/proc/self/status", encoding="ascii") as status:
        for line in status:
            if line.startswith("VmPeak:"):
                peak = int(line.split()[1])
            elif line.startswith("VmHWM:"):
                hwm = int(line.split()[1])
    return peak, hwm


def _install_import_stubs() -> None:
    """Import DeepRV's handler without the GPU stack.

    Pixel decode runs before ``cv2`` or ``torch`` are used. The stubs exist
    so ``logic.py`` can be imported; they are not the decoder.
    """
    import types

    torch = types.ModuleType("torch")
    nn = types.ModuleType("torch.nn")

    class Module:
        def __init__(self, *args, **kwargs):
            pass

    nn.Module = Module
    nn.Conv3d = lambda *args, **kwargs: None
    nn.Linear = lambda *args, **kwargs: None
    torch.nn = nn
    cuda = types.ModuleType("torch.cuda")
    cuda.is_available = lambda: False
    cuda.empty_cache = lambda: None
    torch.cuda = cuda
    sys.modules["torch"] = torch
    sys.modules["torch.nn"] = nn
    sys.modules["torch.cuda"] = cuda

    cv2 = types.ModuleType("cv2")

    def video_writer_fourcc(*args, **kwargs):
        cv2.reached = True
        raise RuntimeError("video-writer-reached")

    cv2.reached = False
    cv2.VideoWriter_fourcc = video_writer_fourcc
    sys.modules["cv2"] = cv2

    transforms = types.ModuleType("torchvision.transforms")
    v2 = types.ModuleType("torchvision.transforms.v2")
    torchvision = types.ModuleType("torchvision")
    torchvision.transforms = transforms
    transforms.v2 = v2
    sys.modules["torchvision"] = torchvision
    sys.modules["torchvision.transforms"] = transforms
    sys.modules["torchvision.transforms.v2"] = v2


def _predict_worker(
    queue, rows: int, columns: int, frames: int, segment: bytes, output_mode: str, fragments: int
) -> None:
    import os

    _install_import_stubs()
    sys.path.insert(0, str(ROOT))
    from logic import CustomPredictionService
    from utils.http_utils import PredictRequest

    payload = _xa_rle_bytes(rows, columns, frames, segment, fragments)
    declared = rows * columns * frames
    with tempfile.TemporaryDirectory() as directory:
        os.chdir(directory)
        service = CustomPredictionService()
        CustomPredictionService.is_initialized = True
        request = PredictRequest(
            seriesInstanceImages={1: {1: base64.b64encode(payload).decode("ascii")}},
            outputMode=output_mode,
        )
        peak_before, hwm_before = _status_kb()
        ok, response = asyncio.run(service.predict(request))
        peak_after, hwm_after = _status_kb()
        if hasattr(response, "body"):
            body = response.body.decode("utf-8", errors="replace")
        else:
            body = json.dumps(response)
        avis = sorted(path.name for path in Path(directory).glob("tmp_*.avi"))
        import cv2
    queue.put(
        {
            "payload_bytes": len(payload),
            "declared_bytes": declared,
            "dicm": payload[128:132] == b"DICM",
            "peak_delta_kb": peak_after - peak_before,
            "hwm_delta_kb": hwm_after - hwm_before,
            "ok": ok,
            "body": body,
            "avis": avis,
            "reached_video_writer": bool(cv2.reached),
        }
    )


def _run_predict(
    rows: int, columns: int, frames: int, segment: bytes, output_mode: str, fragments: int = 1
) -> dict:
    context = multiprocessing.get_context("spawn")
    queue = context.Queue()
    process = context.Process(
        target=_predict_worker,
        args=(queue, rows, columns, frames, segment, output_mode, fragments),
    )
    process.start()
    process.join(120)
    assert process.exitcode == 0, f"predict worker exited {process.exitcode}"
    return queue.get()


def _assert_refused_without_reserved_buffer(result: dict) -> None:
    assert result["dicm"], "fixture is not a DICOM file the JSON handler will read"
    assert result["payload_bytes"] < 4096, result["payload_bytes"]
    assert result["payload_bytes"] * 4 < result["declared_bytes"]
    assert result["avis"] == [], result["avis"]
    assert result["reached_video_writer"] is False
    reserved_kb = result["declared_bytes"] / 1024
    assert result["peak_delta_kb"] < reserved_kb / 2, result
    assert result["hwm_delta_kb"] < reserved_kb / 2, result
    assert "probability" not in result["body"]


@pytest.mark.parametrize("output_mode", ["JSON", "HTML"])
def test_predict_does_not_allocate_an_rle_frame_from_its_declared_edges(output_mode: str):
    result = _run_predict(HUGE_EDGE, HUGE_EDGE, 1, _literal_segment(), output_mode)
    _assert_refused_without_reserved_buffer(result)


@pytest.mark.parametrize("output_mode", ["JSON", "HTML"])
def test_predict_does_not_allocate_an_rle_series_from_its_declared_frame_count(output_mode: str):
    result = _run_predict(MANY_EDGE, MANY_EDGE, MANY_FRAMES, _literal_segment(), output_mode)
    _assert_refused_without_reserved_buffer(result)


@pytest.mark.parametrize("output_mode", ["JSON", "HTML"])
def test_small_rle_angiogram_is_decoded(output_mode: str):
    result = _run_predict(8, 8, 2, _repeat_segment(64, 0x07), output_mode, fragments=2)
    assert result["dicm"]
    assert result["avis"] == []
    assert result["peak_delta_kb"] < 8 * 1024, result
    assert result["hwm_delta_kb"] < 8 * 1024, result
    # The 8x8 frame was decoded and handed to the video writer.
    assert result["reached_video_writer"] is True, result["body"]
