"""Deflated Explicit VR must not be expanded past the pixel budget.

pydicom 3.0.2 inflates the whole dataset inside ``dcmread``, before
``decode_pixel_array`` looks at rows, columns, or frames. A file under the
pixel budget is ordinary input. A file that inflates past ``MAX_DECODED_BYTES``
has to be refused without the inflated bytes being retained, including when a
size check and ``dcmread`` both run.
"""

import asyncio
import base64
import gc
import os
import sys
import tracemalloc
from io import BytesIO
from pathlib import Path

from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.uid import DeflatedExplicitVRLittleEndian, ExplicitVRLittleEndian, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import CustomPredictionService
from utils.dicom_pixels import MAX_DECODED_BYTES
from utils.http_utils import PredictRequest

OVER_BUDGET = MAX_DECODED_BYTES + 1024 * 1024
_BOMB = None


def _part10(syntax: str, padding: bytes) -> bytes:
    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = syntax
    dataset.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.12.1"
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.StudyInstanceUID = generate_uid()
    dataset.SeriesInstanceUID = generate_uid()
    dataset.Modality = "XA"
    dataset.SeriesNumber = 1
    dataset.InstanceNumber = 1
    dataset.Rows = 8
    dataset.Columns = 8
    dataset.NumberOfFrames = 1
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.PixelRepresentation = 0
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelData = bytes(64)
    if padding:
        dataset.add_new((0x0009, 0x0010), "LO", "PADDING")
        dataset.add_new((0x0009, 0x1001), "OB", padding)
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True, little_endian=True, implicit_vr=False)
    return buffer.getvalue()


def _bomb() -> bytes:
    global _BOMB
    if _BOMB is None:
        _BOMB = _part10(DeflatedExplicitVRLittleEndian, b"\x00" * OVER_BUDGET)
        assert len(_BOMB) < 1024 * 1024
        gc.collect()
    return _BOMB


def _request(blobs: list[bytes], output_mode: str = "JSON") -> PredictRequest:
    images = {index + 1: base64.b64encode(blob).decode("ascii") for index, blob in enumerate(blobs)}
    return PredictRequest.model_validate(
        {"seriesInstanceImages": {"1": images}, "outputMode": output_mode}
    )


def _retained_padding(datasets) -> int:
    retained = 0
    for dataset in datasets:
        element = dataset.get((0x0009, 0x1001))
        if element is not None and element.value is not None:
            retained = max(retained, len(bytes(element.value)))
    return retained


def _assert_bounded(call):
    """Fail if ``call`` keeps the inflated dataset or writes a file while reading it."""
    _bomb()  # build (and cache) the bomb before tracing, so its construction is not measured
    before = set(os.listdir("."))
    tracemalloc.start()
    try:
        try:
            result = call()
        except Exception:
            result = None
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    created = set(os.listdir(".")) - before
    for name in created:
        path = Path(name)
        if path.is_file():
            path.unlink()
    if isinstance(result, list):
        assert _retained_padding(result) < MAX_DECODED_BYTES
    assert peak < MAX_DECODED_BYTES, peak
    assert created == set()


def test_explicit_vr_instance_is_decoded(monkeypatch):
    monkeypatch.chdir(ROOT)
    service = CustomPredictionService.__new__(CustomPredictionService)
    datasets = service._decode_dicoms(_request([_part10(ExplicitVRLittleEndian, b"")]))
    assert len(datasets) == 1
    assert int(datasets[0].Rows) == 8
    assert int(datasets[0].Columns) == 8


def _service():
    return CustomPredictionService.__new__(CustomPredictionService)


def test_decode_dicoms_does_not_materialize_deflated_padding(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    _assert_bounded(lambda: _service()._decode_dicoms(_request([_bomb()])))


def test_json_handler_does_not_materialize_deflated_padding(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    service = _service()
    _assert_bounded(lambda: asyncio.run(service._handle_json_output(_request([_bomb()], "JSON"))))


def test_html_handler_does_not_materialize_deflated_padding(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    service = _service()
    _assert_bounded(lambda: asyncio.run(service._handle_html_output(_request([_bomb()], "HTML"))))


def test_predict_does_not_materialize_deflated_padding(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    CustomPredictionService.is_initialized = True
    try:
        _assert_bounded(lambda: asyncio.run(_service().predict(_request([_bomb()]))))
    finally:
        CustomPredictionService.is_initialized = False


def test_predict_route_does_not_materialize_deflated_padding(tmp_path, monkeypatch):
    monkeypatch.chdir(ROOT)
    import main

    monkeypatch.chdir(tmp_path)
    CustomPredictionService.is_initialized = True
    try:
        _assert_bounded(lambda: asyncio.run(main.predict(_request([_bomb()]))))
    finally:
        CustomPredictionService.is_initialized = False


def test_predict_route_checks_every_instance(tmp_path, monkeypatch):
    monkeypatch.chdir(ROOT)
    import main

    monkeypatch.chdir(tmp_path)
    CustomPredictionService.is_initialized = True
    try:
        _assert_bounded(lambda: asyncio.run(
            main.predict(_request([_part10(ExplicitVRLittleEndian, b""), _bomb()]))
        ))
    finally:
        CustomPredictionService.is_initialized = False
