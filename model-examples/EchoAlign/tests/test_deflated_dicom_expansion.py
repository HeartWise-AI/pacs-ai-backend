"""A deflated DICOM must not be expanded before EchoAlign refuses it.

pydicom 3.0.2, pinned by this image, decompresses a Deflated Explicit VR Little
Endian dataset with zlib and no output limit inside ``dcmread``. That happens
before ``stop_before_pixels`` is applied, and the clip loader reads the same
bytes again with no flag at all. Both JSON and HTML prediction call
``CustomPredictionService._guarded_inference``, which is the first of those
reads. ``read_frames`` is the second.

The file below is a few dozen kilobytes on the wire and inflates to 32 MiB of
pixel data. Handling it may retain at most 8 MiB. A handler that inflates the
dataset, or writes the original bytes out and reads them back, fails. An
ordinary explicit-VR ultrasound clip must still load.
"""

from __future__ import annotations

import asyncio
import base64
import builtins
import json
import os
import tracemalloc
from io import BytesIO

import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.uid import DeflatedExplicitVRLittleEndian, ExplicitVRLittleEndian, generate_uid

from logic import MODEL_KEY, CustomPredictionService
from models.echoalign.loader import read_frames
from utils.http_utils import PredictRequest

EXPANDED_BYTES = 32 * 1024 * 1024
ALLOCATION_BUDGET = 8 * 1024 * 1024
WIRE_BUDGET = 64 * 1024
US_MULTIFRAME = "1.2.840.10008.5.1.4.1.1.3.1"


def _ultrasound(transfer_syntax: str, pixel_data: bytes) -> bytes:
    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = transfer_syntax
    dataset.file_meta.MediaStorageSOPClassUID = US_MULTIFRAME
    dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
    dataset.Modality = "US"
    dataset.NumberOfFrames = 2
    dataset.Rows = 8
    dataset.Columns = 8
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelRepresentation = 0
    dataset.PixelData = pixel_data
    dataset.is_little_endian = True
    dataset.is_implicit_VR = False
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()


def _bomb() -> bytes:
    payload = _ultrasound(DeflatedExplicitVRLittleEndian, b"\x00" * EXPANDED_BYTES)
    assert len(payload) < WIRE_BUDGET, len(payload)
    return payload


def _traced(fn):
    tracemalloc.start()
    try:
        try:
            value = fn()
        except Exception as exc:
            value, error = None, exc
        else:
            error = None
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    return value, error, peak


def _assert_bounded(peak: int) -> None:
    assert peak < ALLOCATION_BUDGET, peak


class _Model:
    def __init__(self):
        self.encoded = False

    def encode_clips(self, batch):
        self.encoded = True
        raise AssertionError("deflated instance reached the encoder")


def _service() -> tuple[CustomPredictionService, _Model]:
    service = CustomPredictionService()
    model = _Model()
    service.models[MODEL_KEY] = model
    service.default_selection = "multiframe"
    service.batch_size = 1
    return service, model


def _request(payload: bytes) -> PredictRequest:
    encoded = base64.b64encode(payload).decode("ascii")
    return PredictRequest(outputMode="JSON", seriesInstanceImages={1: {1: encoded}})


@pytest.mark.parametrize("handler", ["_handle_json_output", "_handle_html_output"])
def test_inference_does_not_expand_deflated_explicit_vr(monkeypatch, handler):
    payload = _bomb()
    written = []
    real_open = builtins.open

    def tracking_open(file, mode="r", *args, **kwargs):
        if any(flag in str(mode) for flag in ("w", "a", "x", "+")):
            written.append(os.fspath(file))
        return real_open(file, mode, *args, **kwargs)

    monkeypatch.setattr(builtins, "open", tracking_open)
    service, model = _service()

    def run():
        return asyncio.run(getattr(service, handler)(_request(payload)))

    value, _error, peak = _traced(run)

    _assert_bounded(peak)
    assert not model.encoded
    assert not any(path.endswith("clip.dcm") for path in written)
    if isinstance(value, dict):
        predictions = value.get("predictions") if "predictions" in value else None
        if isinstance(predictions, dict):
            assert predictions.get("clipsUsed") == 0


def test_clip_loader_does_not_expand_deflated_explicit_vr(tmp_path):
    path = tmp_path / "clip.dcm"
    path.write_bytes(_bomb())
    _value, error, peak = _traced(lambda: read_frames(path))

    _assert_bounded(peak)
    assert error is not None


def test_predict_route_does_not_expand_deflated_explicit_vr(monkeypatch):
    """POST /inference/predict does not check credentials and is the route a caller posts to."""
    import main
    from fastapi import Request

    payload = _bomb()
    _, model = _service()
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True, raising=False)
    monkeypatch.setattr(main.PredictionService, "models", {MODEL_KEY: model}, raising=False)
    monkeypatch.setattr(main.PredictionService, "default_selection", "multiframe", raising=False)
    monkeypatch.setattr(main.PredictionService, "batch_size", 1, raising=False)

    body = json.dumps(_request(payload).model_dump(mode="json")).encode("utf-8")
    sent = False

    async def receive():
        nonlocal sent
        if sent:
            return {"type": "http.request", "body": b"", "more_body": False}
        sent = True
        return {"type": "http.request", "body": body, "more_body": False}

    request = Request(
        {
            "type": "http",
            "asgi": {"version": "3.0"},
            "http_version": "1.1",
            "method": "POST",
            "scheme": "http",
            "path": "/inference/predict",
            "raw_path": b"/inference/predict",
            "query_string": b"",
            "headers": [
                (b"content-type", b"application/json"),
                (b"content-length", str(len(body)).encode("ascii")),
            ],
            "client": ("127.0.0.1", 9),
            "server": ("echoalign", 80),
        },
        receive,
    )

    response, error, peak = _traced(lambda: asyncio.run(main.predict(request)))

    _assert_bounded(peak)
    assert error is None
    assert not model.encoded
    # The body is far under the declared-length cap, so that cap is not the refusal.
    assert response.status_code != 413
    assert b"GiB" not in response.body


def test_explicit_vr_clip_still_loads(tmp_path):
    path = tmp_path / "clip.dcm"
    frames = 2
    path.write_bytes(_ultrasound(ExplicitVRLittleEndian, bytes(range(8 * 8 * frames))))
    value, error, peak = _traced(lambda: read_frames(path))

    _assert_bounded(peak)
    assert error is None
    assert value is not None and len(value) > 0


@pytest.fixture(autouse=True)
def _restore_service_state():
    models = dict(CustomPredictionService.models)
    initialized = CustomPredictionService.is_initialized
    yield
    CustomPredictionService.models.clear()
    CustomPredictionService.models.update(models)
    CustomPredictionService.is_initialized = initialized
