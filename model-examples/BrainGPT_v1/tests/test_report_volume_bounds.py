"""Bounds for the BrainGPT report volume.

The report keeps 24 slices. These tests are the contract for that path:

- Rows, columns, and the number of slices (separate instances or frames of
  one multi-frame instance, across every series in the request) are capped
  before pixel data is decoded.
- A study inside those caps is still reported from a 24-slice sample.
- Building that sample must not allocate a floating-point array of the
  whole study. No floating array, and no stack of floating slices, may
  hold more than 24 frames.

The neural net is replaced with a stub that returns a fixed marker. Volume
decoding and ``BrainGPTInference.predict`` are the real implementation.
"""

from __future__ import annotations

import asyncio
import base64
import sys
from contextlib import contextmanager
from io import BytesIO
from pathlib import Path
from types import ModuleType

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.pixels.decoders.base import Decoder
from pydicom.uid import CTImageStorage, ExplicitVRLittleEndian, generate_uid

ROOT = Path(__file__).resolve().parents[1]

SAMPLE_SLICES = 24
MAX_ROWS = 1024
MAX_COLUMNS = 1024
MAX_SLICES = 2048
REPORT_MARKER = "SAMPLE_OK"


class _Tensor:
    def unsqueeze(self, _dim):
        return self

    def to(self, *_args, **_kwargs):
        return self


class _Model:
    dtype = "float32"

    def generate(self, **_kwargs):
        return ["marker"]


class _Tokenizer:
    def __call__(self, _prompts, return_tensors=None):
        return {"input_ids": _Tensor(), "attention_mask": _Tensor()}

    def decode(self, _ids):
        return f"<answer>{REPORT_MARKER}"


def _install_import_stubs() -> None:
    torch = ModuleType("torch")

    def device(name="cpu"):
        return name

    torch.device = device
    torch.stack = lambda tensors, dim=0: _Tensor()

    @contextmanager
    def no_grad():
        yield

    torch.no_grad = no_grad
    cuda = ModuleType("torch.cuda")
    cuda.is_available = lambda: False
    torch.cuda = cuda
    sys.modules["torch"] = torch
    sys.modules["torch.cuda"] = cuda

    transforms = ModuleType("torchvision.transforms")
    transforms.InterpolationMode = type("InterpolationMode", (), {"BICUBIC": "bicubic"})
    transforms.Compose = lambda steps: None
    transforms.Resize = lambda *args, **kwargs: None
    transforms.ToTensor = lambda *args, **kwargs: None
    transforms.Normalize = lambda *args, **kwargs: None
    torchvision = ModuleType("torchvision")
    torchvision.transforms = transforms
    sys.modules["torchvision"] = torchvision
    sys.modules["torchvision.transforms"] = transforms

    otter = ModuleType("otter")
    otter.__path__ = []
    modeling = ModuleType("otter.modeling_otter")
    modeling.OtterForConditionalGeneration = type("OtterForConditionalGeneration", (), {})
    otter.modeling_otter = modeling
    sys.modules["otter"] = otter
    sys.modules["otter.modeling_otter"] = modeling


_install_import_stubs()
sys.path.insert(0, str(ROOT))

from logic import CustomPredictionService  # noqa: E402
from pipeline_script import BrainGPTInference  # noqa: E402
from utils.http_utils import PredictRequest  # noqa: E402


class _Log:
    def __init__(self):
        self.shapes: list[tuple[int, ...]] = []
        self.astype_elements: list[tuple[str, int]] = []
        self.stack_inputs: list[tuple[str, int]] = []
        self.stack_results: list[tuple[str, int]] = []

    def reset(self):
        self.__init__()


LOG = _Log()


class _PixelView(np.ndarray):
    def astype(self, dtype, *args, **kwargs):
        result = np.ndarray.astype(self, dtype, *args, **kwargs)
        if result.dtype.kind == "f":
            LOG.astype_elements.append((str(result.dtype), int(result.size)))
        return result


_REAL_AS_ARRAY = Decoder.as_array
_REAL_STACK = np.stack


def _recording_as_array(self, *args, **kwargs):
    array, meta = _REAL_AS_ARRAY(self, *args, **kwargs)
    LOG.shapes.append(tuple(int(value) for value in array.shape))
    try:
        viewed = array.view(_PixelView)
    except (TypeError, ValueError):
        viewed = array
    return viewed, meta


def _recording_stack(arrays, axis=0, out=None, *, dtype=None, casting="same_kind"):
    seq = list(arrays)
    floating = 0
    dtypes = []
    for item in seq:
        if isinstance(item, np.ndarray) and item.dtype.kind == "f":
            floating += int(item.size)
            if str(item.dtype) not in dtypes:
                dtypes.append(str(item.dtype))
    LOG.stack_inputs.append((",".join(dtypes), floating))
    result = _REAL_STACK(seq, axis=axis, out=out, dtype=dtype, casting=casting)
    if isinstance(result, np.ndarray) and result.dtype.kind == "f":
        LOG.stack_results.append((str(result.dtype), int(result.size)))
    return result


Decoder.as_array = _recording_as_array
np.stack = _recording_stack


def _dicom_bytes(rows: int, cols: int, instance: int, frames: int = 1) -> bytes:
    dataset = Dataset()
    dataset.SOPClassUID = CTImageStorage
    dataset.SOPInstanceUID = generate_uid()
    dataset.StudyInstanceUID = "1.2.3"
    dataset.SeriesInstanceUID = "1.2.3.4"
    dataset.Modality = "CT"
    dataset.InstanceNumber = instance
    dataset.SeriesNumber = 1
    dataset.Rows = rows
    dataset.Columns = cols
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.BitsAllocated = 16
    dataset.BitsStored = 16
    dataset.HighBit = 15
    dataset.PixelRepresentation = 0
    if frames > 1:
        dataset.NumberOfFrames = str(frames)
        pixels = np.zeros((frames, rows, cols), dtype=np.uint16)
    else:
        pixels = np.zeros((rows, cols), dtype=np.uint16)
    dataset.PixelData = pixels.tobytes()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    dataset.file_meta.MediaStorageSOPClassUID = CTImageStorage
    dataset.file_meta.MediaStorageSOPInstanceUID = dataset.SOPInstanceUID
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()


def _request(series: list[list[bytes]], output_mode: str) -> PredictRequest:
    encoded = {
        series_number: {
            instance_number: base64.b64encode(payload).decode()
            for instance_number, payload in enumerate(instances, start=1)
        }
        for series_number, instances in enumerate(series, start=1)
    }
    return PredictRequest(seriesInstanceImages=encoded, outputMode=output_mode)


def _report(success: bool, payload) -> str:
    if not success:
        body = getattr(payload, "body", b"")
        return body.decode() if isinstance(body, (bytes, bytearray)) else str(payload)
    if isinstance(payload, dict) and "htmlBase64" in payload:
        return base64.b64decode(payload["htmlBase64"]).decode()
    if isinstance(payload, dict):
        return str(payload.get("diagnosis", ""))
    return str(payload)


def _decoded_frames() -> tuple[int, int, int]:
    frames = rows = cols = 0
    max_rows = 0
    max_cols = 0
    for shape in LOG.shapes:
        if len(shape) == 2:
            frame_rows, frame_cols = shape
            count = 1
        elif len(shape) == 3:
            count, frame_rows, frame_cols = shape
        else:
            count, frame_rows, frame_cols = shape[0], shape[-2], shape[-1]
        frames += count
        max_rows = max(max_rows, frame_rows)
        max_cols = max(max_cols, frame_cols)
        rows = max_rows
        cols = max_cols
    return frames, rows, cols


def _assert_decode_within_caps() -> None:
    frames, rows, cols = _decoded_frames()
    assert rows <= MAX_ROWS, f"decoded rows {rows}"
    assert cols <= MAX_COLUMNS, f"decoded columns {cols}"
    assert frames <= MAX_SLICES, f"decoded slices {frames}"


def _assert_float_sample(rows: int, cols: int) -> None:
    limit = SAMPLE_SLICES * rows * cols
    for dtype, size in LOG.astype_elements:
        assert size <= limit, f"astype {dtype} holds {size} elements; limit is {limit}"
    for dtype, size in LOG.stack_inputs:
        assert size <= limit, f"stacked {dtype} inputs hold {size} elements; limit is {limit}"
    for dtype, size in LOG.stack_results:
        assert size <= limit, f"stack result {dtype} holds {size} elements; limit is {limit}"


@pytest.fixture
def service(monkeypatch):
    monkeypatch.chdir(ROOT)
    CustomPredictionService.is_initialized = True
    brain = BrainGPTInference()
    brain.transform_pipeline = lambda _image: _Tensor()
    brain.model = _Model()
    brain.tokenizer = _Tokenizer()
    CustomPredictionService._brain_gpt = brain
    LOG.reset()
    yield CustomPredictionService()
    LOG.reset()


def _run(service: CustomPredictionService, request: PredictRequest):
    LOG.reset()
    return asyncio.run(service.predict(request))


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_long_series_is_sampled_without_full_float_volume(service, output_mode):
    rows, cols, count = 32, 32, 48
    request = _request(
        [[_dicom_bytes(rows, cols, instance) for instance in range(1, count + 1)]],
        output_mode,
    )
    success, payload = _run(service, request)
    text = _report(success, payload)
    assert REPORT_MARKER in text, text
    _assert_decode_within_caps()
    _assert_float_sample(rows, cols)


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_multiframe_instance_is_sampled_without_full_float_volume(service, output_mode):
    rows, cols, frames = 32, 32, 48
    request = _request([[_dicom_bytes(rows, cols, 1, frames=frames)]], output_mode)
    success, payload = _run(service, request)
    _assert_decode_within_caps()
    _assert_float_sample(rows, cols)
    text = _report(success, payload)
    assert REPORT_MARKER in text, text


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_matrix_at_row_and_column_cap_is_reported(service, output_mode):
    request = _request([[_dicom_bytes(MAX_ROWS, MAX_COLUMNS, 1)]], output_mode)
    success, payload = _run(service, request)
    assert REPORT_MARKER in _report(success, payload)
    _assert_decode_within_caps()
    _assert_float_sample(MAX_ROWS, MAX_COLUMNS)


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
@pytest.mark.parametrize(
    ("rows", "cols"),
    [(MAX_ROWS + 1, 32), (32, MAX_COLUMNS + 1)],
)
def test_oversize_matrix_is_refused_before_decode(service, output_mode, rows, cols):
    request = _request([[_dicom_bytes(rows, cols, 1)]], output_mode)
    success, payload = _run(service, request)
    assert LOG.shapes == [], f"decoded {len(LOG.shapes)} arrays, first {LOG.shapes[:1]}"
    assert LOG.astype_elements == []
    assert LOG.stack_inputs == []
    assert LOG.stack_results == []
    assert REPORT_MARKER not in _report(success, payload)


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_too_many_instances_are_refused_before_decode(service, output_mode):
    count = MAX_SLICES + 1
    request = _request(
        [[_dicom_bytes(4, 4, instance) for instance in range(1, count + 1)]],
        output_mode,
    )
    success, payload = _run(service, request)
    assert not LOG.shapes, f"decoded {len(LOG.shapes)} instances, first {LOG.shapes[:1]}"
    assert LOG.stack_results == []
    assert REPORT_MARKER not in _report(success, payload)


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_instances_split_across_series_share_the_slice_cap(service, output_mode):
    first = [_dicom_bytes(4, 4, instance) for instance in range(1, 1026)]
    second = [_dicom_bytes(4, 4, instance) for instance in range(1, 1025)]
    request = _request([first, second], output_mode)
    success, payload = _run(service, request)
    assert not LOG.shapes, f"decoded {len(LOG.shapes)} instances, first {LOG.shapes[:1]}"
    assert LOG.stack_results == []
    assert REPORT_MARKER not in _report(success, payload)


@pytest.mark.parametrize("output_mode", ["HTML", "JSON"])
def test_too_many_frames_are_refused_before_decode(service, output_mode):
    request = _request([[_dicom_bytes(4, 4, 1, frames=MAX_SLICES + 1)]], output_mode)
    success, payload = _run(service, request)
    assert LOG.shapes == [], f"decoded shapes {LOG.shapes}"
    assert LOG.stack_results == []
    assert REPORT_MARKER not in _report(success, payload)


def test_slice_count_at_cap_is_reported_from_the_sample_only(service):
    rows, cols, count = 4, 4, MAX_SLICES
    request = _request(
        [[_dicom_bytes(rows, cols, instance) for instance in range(1, count + 1)]],
        "JSON",
    )
    success, payload = _run(service, request)
    assert REPORT_MARKER in _report(success, payload)
    _assert_decode_within_caps()
    _assert_float_sample(rows, cols)
