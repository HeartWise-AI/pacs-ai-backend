"""MedGemma must refuse an oversized DICOM before it decodes pixels.

pydicom 3.0.2, pinned by this image, allocates an encapsulated frame from the
declared rows, columns, and frame count before it checks that the compressed
bytes expand to that size. A chest X-ray report reaches that decoder from both
output handlers. These tests pass a short compressed payload with a large
declared frame through CustomPredictionService.predict, the method the
container calls after the model is loaded.

A fixed image must still be decoded. An instance is too large when its declared
rows or columns exceed 8192, its number of frames exceeds 4, or its declared
uncompressed size exceeds 64 MiB. Declared size is
rows * columns * samples_per_pixel * (bits_allocated // 8) * frames.
The process virtual-memory high-water mark may grow by at most 32 MiB while
the request is handled. Every oversized case below declares at least 78 MiB, so
a handler that still decodes the declared frame fails. CR uses this same code
path as DX and is not given a separate case.
"""

from __future__ import annotations

import argparse
import asyncio
import base64
import json
import struct
import subprocess
import sys
import types
from io import BytesIO
from pathlib import Path

import pytest

MAX_GROWTH_BYTES = 32 * 1024 * 1024
ROOT = Path(__file__).resolve().parents[1]
REPORT = "SYNTHETIC_REPORT"


def _vm_peak() -> int:
    with open("/proc/self/status", encoding="utf-8") as status:
        for line in status:
            if line.startswith("VmPeak:"):
                return int(line.split()[1]) * 1024
    raise RuntimeError("VmPeak is missing from /proc/self/status")


def _snapshot(root: Path) -> set[str]:
    found = set()
    for path in root.rglob("*"):
        if not path.is_file() or path.suffix == ".pyc" or "__pycache__" in path.parts:
            continue
        found.add(path.relative_to(root).as_posix())
    return found


def _rle_frame(pixel_count: int) -> bytes:
    chunks = []
    remaining = pixel_count
    while remaining:
        take = min(128, remaining)
        chunks.append(bytes([257 - take, 0]))
        remaining -= take
    return struct.pack("<16I", 1, 64, *([0] * 14)) + b"".join(chunks)


def _jpeg_frame() -> bytes:
    from PIL import Image

    buffer = BytesIO()
    Image.new("L", (8, 8), 40).save(buffer, format="JPEG")
    return buffer.getvalue()


def _dataset(transfer_syntax: str, rows: int, columns: int, frames: int, frames_bytes: list[bytes]):
    from pydicom.dataset import Dataset, FileMetaDataset
    from pydicom.encaps import encapsulate
    from pydicom.uid import generate_uid

    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = transfer_syntax
    dataset.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.1.1"
    dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
    dataset.Modality = "DX"
    dataset.Rows = rows
    dataset.Columns = columns
    dataset.NumberOfFrames = str(frames)
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelRepresentation = 0
    dataset.PixelData = encapsulate(frames_bytes)
    dataset.is_little_endian = True
    dataset.is_implicit_VR = False
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return base64.b64encode(buffer.getvalue()).decode("ascii")


def _instance(kind: str) -> str:
    from pydicom.uid import JPEGBaseline8Bit, RLELossless

    if kind == "rle-dimensions":
        return _dataset(RLELossless, 16384, 8192, 1, [_rle_frame(128)])
    if kind == "rle-columns":
        return _dataset(RLELossless, 8192, 16384, 1, [_rle_frame(128)])
    if kind == "rle-frames":
        return _dataset(RLELossless, 2048, 2048, 32, [_rle_frame(128)])
    if kind == "rle-bytes":
        return _dataset(RLELossless, 8192, 8192, 2, [_rle_frame(128), _rle_frame(128)])
    if kind == "jpeg-dimensions":
        return _dataset(JPEGBaseline8Bit, 16384, 8192, 1, [b"\xff\xd8\xff\xd9"])
    if kind == "rle-small":
        return _dataset(RLELossless, 64, 64, 1, [_rle_frame(64 * 64)])
    if kind == "jpeg-small":
        return _dataset(JPEGBaseline8Bit, 8, 8, 1, [_jpeg_frame()])
    if kind == "native-small":
        from pydicom.dataset import Dataset, FileMetaDataset
        from pydicom.uid import ExplicitVRLittleEndian, generate_uid

        pixels = bytes([7]) * (32 * 32)
        dataset = Dataset()
        dataset.file_meta = FileMetaDataset()
        dataset.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
        dataset.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.1.1"
        dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
        dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
        dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
        dataset.Modality = "DX"
        dataset.Rows = 32
        dataset.Columns = 32
        dataset.SamplesPerPixel = 1
        dataset.PhotometricInterpretation = "MONOCHROME2"
        dataset.BitsAllocated = 8
        dataset.BitsStored = 8
        dataset.HighBit = 7
        dataset.PixelRepresentation = 0
        dataset.PixelData = pixels
        dataset.is_little_endian = True
        dataset.is_implicit_VR = False
        buffer = BytesIO()
        dataset.save_as(buffer, enforce_file_format=True)
        return base64.b64encode(buffer.getvalue()).decode("ascii")
    raise ValueError(kind)


def _install_import_stubs() -> None:
    model_package = types.ModuleType("model")
    model_package.__path__ = []
    module = types.ModuleType("model.MedGemma")

    class MedGemma:
        def __init__(self, model_path: str):
            self.model_path = model_path

        def generate(self, prompt: str, image=None, max_new_tokens: int = 2000) -> str:
            raise AssertionError("the test replaces this with a recording stub")

    module.MedGemma = MedGemma
    model_package.MedGemma = module
    sys.modules["model"] = model_package
    sys.modules["model.MedGemma"] = module
    sys.path.insert(0, str(ROOT))


def _refused(response: dict) -> bool:
    if "htmlBase64" in response:
        return False
    diagnosis = str(response.get("diagnosis") or "")
    recommendations = response.get("modelRecommendations") or {}
    english = recommendations.get("en") if isinstance(recommendations, dict) else ""
    text = f"{diagnosis}\n{english}".lower()
    if "no valid images" in text or "no images provided" in text:
        return False
    return "error" in text or "exceed" in text or "reject" in text or "too large" in text


def _accepted(response: dict, output_mode: str) -> bool:
    if output_mode == "HTML":
        encoded = response.get("htmlBase64")
        if not isinstance(encoded, str):
            return False
        return REPORT in base64.b64decode(encoded).decode("utf-8")
    return response.get("diagnosis") == REPORT


async def _predict(output_mode: str, images: dict[int, str]) -> dict:
    from logic import CustomPredictionService
    from utils.http_utils import PredictRequest

    called = {"inference": False}

    class RecordingModel:
        def generate(self, prompt: str, image=None, max_new_tokens: int = 2000) -> str:
            called["inference"] = True
            if image is None:
                raise AssertionError("inference ran without a decoded frame")
            return REPORT

    CustomPredictionService.is_initialized = True
    CustomPredictionService.supported_output_modes = ["HTML", "JSON"]
    CustomPredictionService.model_info = {
        "modelName": "MedGemma_2_26B",
        "supportedOutputModes": ["HTML", "JSON"],
    }
    CustomPredictionService.models["medgemma"] = RecordingModel()
    service = CustomPredictionService()
    success, response = await service.predict(
        PredictRequest(outputMode=output_mode, seriesInstanceImages={1: images})
    )
    if not success or not isinstance(response, dict):
        raise AssertionError(f"predict returned {success!r} {response!r}")
    response["_inference_called"] = called["inference"]
    return response


def _child(case: str) -> int:
    _install_import_stubs()
    output_mode, _, shape = case.partition(":")
    kinds = {
        "dimensions": ["rle-dimensions"],
        "columns": ["rle-columns"],
        "frames": ["rle-frames"],
        "bytes": ["rle-bytes"],
        "jpeg": ["jpeg-dimensions"],
        "small-then-bomb": ["rle-small", "rle-dimensions"],
        "bomb-then-small": ["rle-dimensions", "rle-small"],
        "rle-small": ["rle-small"],
        "jpeg-small": ["jpeg-small"],
        "native-small": ["native-small"],
    }[shape]
    images = {index + 1: _instance(kind) for index, kind in enumerate(kinds)}
    before_files = _snapshot(ROOT)
    before_peak = _vm_peak()
    response = asyncio.run(_predict(output_mode, images))
    after_peak = _vm_peak()
    created = sorted(_snapshot(ROOT) - before_files)
    oversized = shape not in {"rle-small", "jpeg-small", "native-small"}
    print(
        json.dumps(
            {
                "vm_peak_delta": after_peak - before_peak,
                "refused": _refused(response),
                "accepted": _accepted(response, output_mode),
                "inference_called": response["_inference_called"],
                "files_created": created,
                "oversized": oversized,
            }
        )
    )
    return 0


def _run(case: str) -> dict:
    completed = subprocess.run(
        [sys.executable, str(Path(__file__).resolve()), "--child", case],
        check=False,
        capture_output=True,
        text=True,
    )
    if completed.returncode != 0:
        raise AssertionError(
            f"{case} exited {completed.returncode}\n{completed.stdout}\n{completed.stderr}"
        )
    line = completed.stdout.strip().splitlines()[-1]
    return json.loads(line)


def _assert_refused(case: str) -> None:
    result = _run(case)
    assert result["vm_peak_delta"] < MAX_GROWTH_BYTES, result
    assert result["files_created"] == [], result
    assert result["inference_called"] is False, result
    assert result["refused"] is True, result
    assert result["accepted"] is False, result


def _assert_accepted(case: str) -> None:
    result = _run(case)
    assert result["files_created"] == []
    assert result["inference_called"] is True
    assert result["accepted"] is True
    assert result["refused"] is False
    assert result["vm_peak_delta"] < MAX_GROWTH_BYTES, result


@pytest.mark.parametrize(
    "case",
    [
        "HTML:dimensions",
        "HTML:columns",
        "HTML:frames",
        "HTML:bytes",
        "HTML:jpeg",
        "HTML:small-then-bomb",
        "JSON:dimensions",
        "JSON:columns",
        "JSON:frames",
        "JSON:bytes",
        "JSON:jpeg",
        "JSON:bomb-then-small",
    ],
)
def test_oversized_dicom_is_refused_before_pixel_decode(case: str) -> None:
    _assert_refused(case)


@pytest.mark.parametrize(
    "case",
    ["HTML:rle-small", "JSON:rle-small", "HTML:jpeg-small", "JSON:native-small"],
)
def test_small_dicom_is_still_decoded(case: str) -> None:
    _assert_accepted(case)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--child", action="store_true")
    parser.add_argument("case", nargs="?")
    args = parser.parse_args()
    if not args.child:
        raise SystemExit("run this file with pytest")
    return _child(args.case)


if __name__ == "__main__":
    raise SystemExit(main())
