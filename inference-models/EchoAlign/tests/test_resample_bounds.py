"""Bounds for EchoAlign's frame-rate resample index.

``load_echo`` (called from ``logic.py`` while the model's one inference slot
is held) asks ``read_frames`` for 16 frames at 24 fps. ``resample_indices``
builds the whole output timeline with NumPy before any pixel is decoded.
A DICOM frame time, cine rate, or display rate must not make that timeline
longer than a small multiple of the frames that are actually read.

These tests fail while that index is uncapped.
"""
import importlib.util
import subprocess
import sys
import types
from pathlib import Path

import numpy as np
import pytest

ROOT = Path(__file__).resolve().parents[1]
LOADER_PATH = ROOT / "models" / "echoalign" / "loader.py"
# frame_indices keeps N_FRAMES positions. The allocated timeline may be a
# small multiple of that, and no larger.
INDEX_MULTIPLE = 4


def _install_torch_stubs():
    def stub(name):
        module = types.ModuleType(name)
        sys.modules[name] = module
        return module

    stub("torch")
    stub("torch.nn")
    stub("torch.nn.functional")
    transforms = stub("torchvision.transforms")
    transforms.InterpolationMode = types.SimpleNamespace(BICUBIC=3)
    stub("torchvision")
    stub("torchvision.transforms.functional")


def loader_module():
    """The real ``loader.py``. Importing the package also imports the weight loader."""
    if str(ROOT) not in sys.path:
        sys.path.insert(0, str(ROOT))
    try:
        import torch  # noqa: F401
    except ModuleNotFoundError:
        _install_torch_stubs()
    spec = importlib.util.spec_from_file_location("echoalign_loader_under_test", LOADER_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def index_limit(loader):
    return loader.N_FRAMES * INDEX_MULTIPLE


def write_us(path, frames, frame_time=None, cine_rate=None, display_rate=None):
    import pydicom
    from pydicom.dataset import FileDataset, FileMetaDataset
    from pydicom.uid import ExplicitVRLittleEndian, generate_uid

    meta = FileMetaDataset()
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.3.1"
    meta.MediaStorageSOPInstanceUID = generate_uid()
    ds = FileDataset(str(path), {}, file_meta=meta, preamble=b"\0" * 128)
    ds.Modality = "US"
    ds.SOPClassUID = meta.MediaStorageSOPClassUID
    ds.SOPInstanceUID = meta.MediaStorageSOPInstanceUID
    ds.Rows = 8
    ds.Columns = 8
    ds.NumberOfFrames = frames
    ds.SamplesPerPixel = 1
    ds.PhotometricInterpretation = "MONOCHROME2"
    ds.BitsAllocated = 8
    ds.BitsStored = 8
    ds.HighBit = 7
    ds.PixelRepresentation = 0
    if frame_time is not None:
        ds.FrameTime = str(frame_time)
    if cine_rate is not None:
        ds.CineRate = str(cine_rate)
    if display_rate is not None:
        ds.RecommendedDisplayFrameRate = str(display_rate)
    ds.PixelData = bytes(frames * 8 * 8)
    ds.save_as(path, enforce_file_format=True)
    return path


class UnboundedIndex(BaseException):
    def __init__(self, size):
        self.size = size
        super().__init__(size)


def _guard_arange(loader, monkeypatch):
    real = loader.np.arange
    limit = index_limit(loader)

    def guarded(stop, *args, **kwargs):
        size = int(stop)
        if size > limit:
            raise UnboundedIndex(size)
        return real(stop, *args, **kwargs)

    monkeypatch.setattr(loader.np, "arange", guarded)


def _assert_read_is_bounded(loader, path, monkeypatch):
    _guard_arange(loader, monkeypatch)
    try:
        loader.read_frames(path, target_fps=loader.TARGET_FPS)
    except UnboundedIndex as exc:
        pytest.fail(f"resampled index of {exc.size} elements was requested before pixel decode")
    except (ValueError, OverflowError):
        return


def test_resample_indices_length_follows_decoded_frames():
    loader = loader_module()
    # 8 frames at 0.05 fps -> 24 fps is 3840 output positions, and all of them are built.
    kept = loader.resample_indices(8, 0.05, loader.TARGET_FPS)
    assert len(kept) <= index_limit(loader)


def test_declared_frame_count_does_not_set_the_index_length():
    loader = loader_module()
    kept = loader.resample_indices(100_000, 30.0, loader.TARGET_FPS)
    assert len(kept) <= index_limit(loader)


def test_missing_frame_rate_does_not_index_every_declared_frame():
    loader = loader_module()
    kept = loader.resample_indices(100_000, None, loader.TARGET_FPS)
    assert len(kept) <= index_limit(loader)


def test_normal_rate_keeps_the_frames_the_model_reads():
    loader = loader_module()
    frames, rate = 90, 30.0
    kept = loader.resample_indices(frames, rate, loader.TARGET_FPS)
    scale = rate / loader.TARGET_FPS
    expected = [min(frames - 1, int(np.round(i * scale))) for i in range(loader.N_FRAMES)]
    assert list(kept[: loader.N_FRAMES]) == expected


@pytest.mark.parametrize(
    "tags",
    [
        {"frame_time": "100000"},
        {"cine_rate": "0.01"},
        {"display_rate": "0.01"},
    ],
)
def test_dicom_rate_timeline_is_bounded(tmp_path, tags):
    loader = loader_module()
    path = write_us(tmp_path / "clip.dcm", frames=4, **tags)
    lengths = []
    real = loader.resample_indices

    def record(n, src_fps, target_fps):
        kept = real(n, src_fps, target_fps)
        lengths.append(len(kept))
        return kept

    loader.resample_indices = record
    try:
        loader.read_frames(path, target_fps=loader.TARGET_FPS)
    finally:
        loader.resample_indices = real
    assert lengths and lengths[0] <= index_limit(loader)


def test_load_echo_bounds_the_index_before_the_tensor(tmp_path):
    loader = loader_module()
    path = write_us(tmp_path / "clip.dcm", frames=4, frame_time="100000")
    lengths = []
    real = loader.resample_indices

    def record(n, src_fps, target_fps):
        kept = real(n, src_fps, target_fps)
        lengths.append((len(kept), target_fps))
        return kept

    loader.resample_indices = record
    try:
        loader.load_echo(path)
    except (AttributeError, ImportError, ModuleNotFoundError, TypeError):
        # The tensor conversion needs torch. The index is built before that.
        pass
    finally:
        loader.resample_indices = real
    assert lengths and lengths[0][0] <= index_limit(loader)
    assert lengths[0][1] == loader.TARGET_FPS


@pytest.mark.parametrize(
    "tags",
    [
        {"frame_time": "1000000000000000"},
        {"cine_rate": "1e-12"},
        {"display_rate": "1e-12"},
    ],
)
def test_extreme_dicom_rate_is_rejected_before_allocation(tmp_path, monkeypatch, tags):
    loader = loader_module()
    path = write_us(tmp_path / "clip.dcm", frames=2, **tags)
    _assert_read_is_bounded(loader, path, monkeypatch)


def test_extreme_frame_time_does_not_exhaust_the_address_space(tmp_path):
    path = write_us(tmp_path / "clip.dcm", frames=2, frame_time="1000000000000000")
    completed = subprocess.run(
        [sys.executable, str(Path(__file__).resolve()), str(path)],
        cwd=ROOT,
        capture_output=True,
        text=True,
        timeout=60,
        check=False,
    )
    assert completed.returncode == 0, completed.stderr


if __name__ == "__main__":
    import resource

    # Import first: the CUDA build of torch maps several gibibytes. One more
    # gibibyte is far too small for the timeline a 16-digit frame time asks for.
    module = loader_module()
    with open("/proc/self/statm", encoding="ascii") as statm:
        mapped = int(statm.read().split()[0]) * resource.getpagesize()
    resource.setrlimit(resource.RLIMIT_AS, (mapped + (1 << 30),) * 2)
    try:
        module.read_frames(sys.argv[1], target_fps=module.TARGET_FPS)
    except MemoryError:
        sys.exit(2)
    except (ValueError, OverflowError):
        sys.exit(0)
    sys.exit(0)
