"""Declared DICOM geometry must be rejected before the pixel buffer is allocated.

pydicom 3.0.2, the version pinned by these images, builds an RLE output buffer
from Rows, Columns and Number of Frames before it checks that the compressed
bytes expand to that size. These tests call the product functions that decode
pixels. They fail while that buffer is allocated and pass once every decoder
below refuses first.

A dataset the handler may decode has all of the following:

- Rows and Columns at most 4096
- Number of Frames at most 512
- Rows * Columns * Number of Frames * Samples per Pixel * Bits Allocated / 8
  at most 64 MiB
- for RLE Lossless, every segment expands to exactly the declared plane

The values that are decoded are the values that were checked. A later read of
the same dataset must not be able to change the geometry that is allocated.
"""

import importlib.machinery
import importlib.util
import json
import os
import struct
import sys
import tracemalloc
import types
from io import BytesIO
from pathlib import Path

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate
from pydicom.tag import Tag
from pydicom.uid import ExplicitVRLittleEndian, RLELossless, generate_uid

REPO = Path(__file__).resolve().parents[4]
EXAMPLES = REPO / "inference-models"
CARDIO = EXAMPLES / "DeepCoro_CLIP" / "cardio_syntax"

MAX_ROWS = 4096
MAX_COLUMNS = 4096
MAX_FRAMES = 512
MAX_UNCOMPRESSED_BYTES = 64 * 1024 * 1024

# Direct decoders. Each one reads Dataset.pixel_array before it bounds the frame.
DIRECT_DECODERS = [
    ("DeepCoro_CLIP/cardio_syntax", "process_dicom_video"),
    ("DeepCoro_CLIP/generic", "process_dicom_video"),
    ("DeepCORO-SYNTAX", "_dicom_to_avi"),
    ("DeepCORO-SCAD", "_dicom_to_avi"),
    ("DeepCORO-MACE", "_dicom_to_avi"),
    ("DeepCORO-CTO", "_dicom_to_avi"),
    ("DeepCORO-JEPA", "dicom_to_avi"),
    ("CathEF-CLIP", "_dicom_to_avi"),
    ("DeepRV-CLIP", "_dicom_to_avi"),
]


def _install_torch_stub():
    if getattr(_install_torch_stub, "done", False):
        return

    class _Any:
        def __init__(self, *args, **kwargs):
            pass

        def __call__(self, *args, **kwargs):
            return _Any()

        def __getattr__(self, name):
            return _Any()

        def __iter__(self):
            return iter(())

    class _StubLoader:
        def find_spec(self, fullname, path, target=None):
            if fullname.split(".")[0] in {"torch", "torchvision"}:
                return importlib.machinery.ModuleSpec(fullname, self)
            return None

        def create_module(self, spec):
            module = types.ModuleType(spec.name)
            module.__path__ = []
            module.__package__ = spec.name.rpartition(".")[0]
            module.__file__ = spec.name
            return module

        def exec_module(self, module):
            def missing(name):
                if name[:1].isupper():
                    return type(name, (_Any,), {})
                return _Any()

            module.__getattr__ = missing
            module.Module = type("Module", (_Any,), {})

    sys.meta_path.insert(0, _StubLoader())
    _install_torch_stub.done = True


def _fresh_modules():
    drop = []
    for name in list(sys.modules):
        if name in {
            "logic",
            "models",
            "utils",
            "report_input",
            "attribution",
            "display_calibration",
            "explain",
            "report_html",
            "final_reading",
        } or name.startswith(("models.", "utils.")):
            drop.append(name)
    for name in drop:
        del sys.modules[name]


def load_direct_decoder(model_dir: str, attribute: str):
    """Import one model package and return the function that decodes pixels."""
    _install_torch_stub()
    _fresh_modules()
    directory = str(EXAMPLES / model_dir)
    sys.path.insert(0, directory)
    try:
        import logic

        if attribute == "dicom_to_avi":
            return logic.CustomPredictionService.dicom_to_avi
        return getattr(logic, attribute)
    finally:
        sys.path.remove(directory)


def _file_meta(syntax):
    meta = FileMetaDataset()
    meta.TransferSyntaxUID = syntax
    meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.12.1"
    meta.MediaStorageSOPInstanceUID = generate_uid()
    return meta


def _angiogram(rows, columns, frames, syntax):
    dataset = Dataset()
    dataset.file_meta = _file_meta(syntax)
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
    dataset.is_little_endian = True
    dataset.is_implicit_VR = False
    return dataset


def mismatched_rle(rows, columns, frames):
    """RLE whose header declares two stripes for a one-sample frame.

    Orthanc 1.12.5 transcodes ingest to Explicit VR Little Endian. DCMTK 3.6.8
    caps Number of Frames to the fragment count, then rejects this header and
    Orthanc stores the original object. pydicom still allocates from the
    declared Number of Frames.
    """
    header = struct.pack("<16I", 2, 64, 80, *([0] * 13))
    dataset = _angiogram(rows, columns, frames, RLELossless)
    dataset.PixelData = encapsulate([header])
    return dataset


def uncompressed_video(frames=2, size=8):
    pixels = np.arange(frames * size * size, dtype=np.uint8).reshape(frames, size, size)
    dataset = _angiogram(size, size, frames, ExplicitVRLittleEndian)
    dataset.PixelData = pixels.tobytes()
    return dataset


def valid_rle(frames=2, size=8):
    dataset = uncompressed_video(frames, size)
    dataset.compress(RLELossless)
    return dataset


def declared_bytes(dataset) -> int:
    return int(dataset.Rows) * int(dataset.Columns) * int(dataset.NumberOfFrames)


def dicom_bytes(dataset) -> bytes:
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()


def _call(function, dataset, output_path):
    try:
        return function(dataset, output_path)
    except Exception as exc:
        return exc


def assert_rejected_before_allocation(function, dataset, output_path):
    declared = declared_bytes(dataset)
    tracemalloc.start()
    try:
        result = _call(function, dataset, output_path)
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()

    ceiling = min(8 * 1024 * 1024, declared // 4)
    assert peak < ceiling, f"allocated {peak} bytes for a {declared}-byte declared frame"
    assert not isinstance(result, str) or not os.path.exists(result)
    assert not os.path.exists(output_path)
    if isinstance(result, np.ndarray):
        assert result.nbytes < ceiling


def assert_small_video_decodes(function, dataset, output_path):
    result = function(dataset, output_path)
    assert result == output_path
    assert os.path.exists(output_path)
    assert os.path.getsize(output_path) > 0


HOSTILE_TAGS = {
    Tag(0x00280010): "Rows",
    Tag(0x00280011): "Columns",
    Tag(0x00280008): "NumberOfFrames",
}
HOSTILE_GEOMETRY = {"Rows": 1024, "Columns": 1024, "NumberOfFrames": 16}


class SwitchingGeometry(Dataset):
    """First read of each geometry tag is the stored value; the next read is not.

    pydicom records element ids and then reads the tags again to size the
    output. A check that does not decode the values it just read follows that
    second read.
    """

    def __init__(self):
        super().__init__()
        self._geometry_reads = {name: 0 for name in HOSTILE_GEOMETRY}

    def __getitem__(self, key):
        name = None
        try:
            name = HOSTILE_TAGS.get(Tag(key))
        except (TypeError, ValueError):
            name = None
        if name is not None:
            self._geometry_reads[name] += 1
            if self._geometry_reads[name] == 2:
                self._dict[Tag(key)].value = HOSTILE_GEOMETRY[name]
        return Dataset.__getitem__(self, key)


def switching_rle():
    pixels = np.arange(2 * 8 * 8, dtype=np.uint8).reshape(2, 8, 8)
    dataset = SwitchingGeometry()
    dataset.file_meta = _file_meta(ExplicitVRLittleEndian)
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
    dataset.SeriesInstanceUID = generate_uid()
    dataset.Modality = "XA"
    dataset.Rows = 8
    dataset.Columns = 8
    dataset.NumberOfFrames = 2
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.PixelRepresentation = 0
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelData = pixels.tobytes()
    dataset.is_little_endian = True
    dataset.is_implicit_VR = False
    dataset.compress(RLELossless)
    dataset._geometry_reads = {name: 0 for name in HOSTILE_GEOMETRY}
    for tag, name in HOSTILE_TAGS.items():
        dataset._dict[tag].value = {"Rows": 8, "Columns": 8, "NumberOfFrames": 2}[name]
    return dataset


@pytest.fixture(scope="module")
def cardio_decoder():
    return load_direct_decoder("DeepCoro_CLIP/cardio_syntax", "process_dicom_video")


def test_oversized_frame_count_is_rejected_before_allocation(tmp_path, cardio_decoder):
    # 64 x 64 x 513 is under the byte cap and over the frame cap.
    dataset = mismatched_rle(64, 64, MAX_FRAMES + 1)
    assert declared_bytes(dataset) < MAX_UNCOMPRESSED_BYTES
    assert_rejected_before_allocation(cardio_decoder, dataset, str(tmp_path / "frames.avi"))


def test_oversized_byte_count_is_rejected_before_allocation(tmp_path, cardio_decoder):
    # 4096 x 2048 x 16 is inside the row, column and frame caps and over 64 MiB.
    dataset = mismatched_rle(MAX_ROWS, 2048, 16)
    assert int(dataset.Rows) <= MAX_ROWS
    assert int(dataset.Columns) <= MAX_COLUMNS
    assert int(dataset.NumberOfFrames) <= MAX_FRAMES
    assert declared_bytes(dataset) > MAX_UNCOMPRESSED_BYTES
    assert_rejected_before_allocation(cardio_decoder, dataset, str(tmp_path / "bytes.avi"))


def test_rle_that_cannot_fill_its_frame_is_rejected_before_allocation(tmp_path, cardio_decoder):
    # Inside every cap. The header still does not expand to one plane.
    dataset = mismatched_rle(512, 512, 4)
    assert declared_bytes(dataset) < MAX_UNCOMPRESSED_BYTES
    assert_rejected_before_allocation(cardio_decoder, dataset, str(tmp_path / "short.avi"))


def test_small_uncompressed_and_rle_videos_still_decode(tmp_path, cardio_decoder):
    assert_small_video_decodes(cardio_decoder, uncompressed_video(), str(tmp_path / "raw.avi"))
    assert_small_video_decodes(cardio_decoder, valid_rle(), str(tmp_path / "rle.avi"))


def test_geometry_is_the_geometry_that_was_checked(tmp_path, cardio_decoder):
    dataset = switching_rle()
    output = str(tmp_path / "switch.avi")
    tracemalloc.start()
    try:
        result = _call(cardio_decoder, dataset, output)
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    hostile = 1024 * 1024 * 16
    assert peak < hostile // 4
    assert not os.path.exists(output) or (isinstance(result, str) and os.path.getsize(output) < 1024 * 1024)


def _cardio_service():
    _install_torch_stub()
    directory = str(CARDIO)
    if directory not in sys.path:
        sys.path.insert(0, directory)
    _fresh_modules()
    import logic

    return logic.CustomPredictionService()


def _predict_request(dataset, output_mode):
    directory = str(CARDIO)
    if directory not in sys.path:
        sys.path.insert(0, directory)
    from utils.http_utils import PredictRequest

    encoded = __import__("base64").b64encode(dicom_bytes(dataset)).decode("ascii")
    return PredictRequest(
        seriesInstanceImages={1: {1: encoded}},
        outputMode=output_mode,
    )


@pytest.mark.parametrize("handler_name", ["_handle_json_output", "_handle_html_output"])
def test_predict_handlers_reject_the_stored_rle_before_allocation(tmp_path, monkeypatch, handler_name):
    monkeypatch.chdir(tmp_path)
    dataset = mismatched_rle(64, 64, MAX_FRAMES + 1)
    dataset.SeriesInstanceUID = "1.2.826.0.1.3680043.10.543.1"
    service = _cardio_service()
    # predict() loads this before the handler. Without it, inference returns
    # before the DICOM is decoded, which is not the path a running model takes.
    import logic

    logic.CustomPredictionService.model_config = json.loads(
        (CARDIO / "models" / "config.json").read_text(encoding="utf-8")
    )
    request = _predict_request(dataset, "JSON" if handler_name.endswith("json_output") else "HTML")
    tracemalloc.start()
    try:
        __import__("asyncio").run(getattr(service, handler_name)(request))
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    assert peak < declared_bytes(dataset) // 4
    assert list(tmp_path.glob("*.avi")) == []


@pytest.mark.parametrize("model_dir,attribute", DIRECT_DECODERS)
def test_every_direct_decoder_rejects_before_allocation(tmp_path, model_dir, attribute):
    function = load_direct_decoder(model_dir, attribute)
    dataset = mismatched_rle(64, 64, MAX_FRAMES + 1)
    assert_rejected_before_allocation(function, dataset, str(tmp_path / "out.avi"))


def _load_module(path: Path, name: str):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def test_every_dicom_display_pixels_copy_rejects_before_allocation():
    dataset = mismatched_rle(512, 512, 4)
    copies = sorted(EXAMPLES.glob("**/utils/dicom_pixels.py"))
    copies.append(REPO / "inference-model-template" / "utils" / "dicom_pixels.py")
    assert copies
    for path in copies:
        module = _load_module(path, "dicom_pixels_" + path.parent.parent.name)
        tracemalloc.start()
        try:
            try:
                result = module.dicom_display_pixels(dataset)
            except Exception as exc:
                result = exc
            _, peak = tracemalloc.get_traced_memory()
        finally:
            tracemalloc.stop()
        assert peak < declared_bytes(dataset) // 4, path
        if isinstance(result, np.ndarray):
            assert result.nbytes < declared_bytes(dataset) // 4


def test_echo_and_panecho_loaders_reject_before_allocation(tmp_path):
    dataset = mismatched_rle(512, 512, 4)
    loaders = []

    echo_utils = EXAMPLES / "ECHO-PRIME" / "generic" / "utils"
    sys.path.insert(0, str(echo_utils.parent))
    try:
        loaders.append(_load_module(echo_utils / "video_utils.py", "echo_generic_video_utils").load_pixel_array)
    finally:
        sys.path.remove(str(echo_utils.parent))

    panecho = EXAMPLES / "PanEcho"
    sys.path.insert(0, str(panecho))
    try:
        loaders.append(
            _load_module(panecho / "models" / "view_classifier_utils.py", "panecho_view_utils").load_pixel_array
        )
    finally:
        sys.path.remove(str(panecho))

    skimage = types.ModuleType("skimage")
    skimage.morphology = types.ModuleType("skimage.morphology")
    sys.modules.setdefault("skimage", skimage)
    sys.modules.setdefault("skimage.morphology", skimage.morphology)
    view = EXAMPLES / "ECHO-PRIME" / "view_classifier"
    sys.path.insert(0, str(view))
    try:
        loaders.append(_load_module(view / "models" / "utils.py", "echo_view_utils").load_pixel_array)
    finally:
        sys.path.remove(str(view))

    for loader in loaders:
        tracemalloc.start()
        try:
            try:
                result = loader(dataset)
            except Exception as exc:
                result = exc
            _, peak = tracemalloc.get_traced_memory()
        finally:
            tracemalloc.stop()
        assert peak < declared_bytes(dataset) // 4, loader
        if isinstance(result, np.ndarray):
            assert result.nbytes < declared_bytes(dataset) // 4
