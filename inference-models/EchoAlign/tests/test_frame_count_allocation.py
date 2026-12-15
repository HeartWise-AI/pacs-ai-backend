"""Frame-index allocation must stay bounded by the frames EchoAlign samples.

A DICOM Number of Frames value, or a frame time that stretches the resampled
timeline, is turned into an index before any pixel is decoded. These tests
feed a tiny ultrasound file through that path. They fail while the index grows
with the header, and pass once that index is refused first.

Clinical clips (hundreds of frames, ordinary frame rates) must keep loading.
"""
import base64
import tracemalloc

import numpy as np
import pytest
from pydicom.dataset import FileDataset, FileMetaDataset
from pydicom.uid import ExplicitVRLittleEndian, generate_uid

from models.echoalign.loader import N_FRAMES, TARGET_FPS, read_frames, resample_indices

# Traced Python allocations for one clip. A hostile index is tens or hundreds
# of mebibytes; parsing a small DICOM and sampling 16 frames stays far below this.
ALLOCATION_BUDGET = 8 * 1024 * 1024
CLINICAL_FRAMES = 600
HOSTILE_FRAMES = 2_000_000
# Eight frames at this FrameTime (milliseconds) resample to 20_000_000 indices.
HOSTILE_FRAME_TIME = 104166667
HOSTILE_CINE_FRAMES = 200_000


def _expanded_length(n, src_fps, target_fps=TARGET_FPS):
    if not src_fps or src_fps <= 0 or not target_fps:
        return n
    return max(1, int(round(n / src_fps * target_fps)))


def _write_us(path, number_of_frames, pixel_frames, **tags):
    meta = FileMetaDataset()
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.3.1"
    meta.MediaStorageSOPInstanceUID = generate_uid()
    ds = FileDataset(str(path), {}, file_meta=meta, preamble=b"\0" * 128)
    rows = cols = 8
    frames = np.zeros((pixel_frames, rows, cols), dtype=np.uint8)
    for i in range(pixel_frames):
        frames[i] = i % 256
    ds.Modality = "US"
    ds.Rows, ds.Columns = rows, cols
    ds.NumberOfFrames = number_of_frames
    ds.SamplesPerPixel = 1
    ds.PhotometricInterpretation = "MONOCHROME2"
    ds.BitsAllocated = ds.BitsStored = 8
    ds.HighBit = 7
    ds.PixelRepresentation = 0
    ds.SOPClassUID = meta.MediaStorageSOPClassUID
    ds.SOPInstanceUID = meta.MediaStorageSOPInstanceUID
    for name, value in tags.items():
        setattr(ds, name, value)
    ds.PixelData = frames.tobytes()
    ds.save_as(path, enforce_file_format=True)
    return path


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


def _assert_refused(error, peak):
    assert peak < ALLOCATION_BUDGET, peak
    assert error is not None
    text = f"{type(error).__name__}: {error}".lower()
    assert "reshape" not in text and "pixel" not in text
    assert any(token in text for token in ("frame", "limit", "large", "cap", "bound"))


def _read(path):
    # load_echo passes this target rate; read_frames' own default leaves it unset.
    return read_frames(path, target_fps=TARGET_FPS)


def _sampled_source_indices(n, src_fps, k=N_FRAMES, target_fps=TARGET_FPS):
    """Indices kept for a clip inside the clinical bound. Numpy's rounding, not the loader."""
    if not src_fps or src_fps <= 0 or not target_fps:
        kept = list(range(n))
    else:
        length = _expanded_length(n, src_fps, target_fps)
        scale = src_fps / target_fps
        kept = np.clip(np.round(np.arange(length) * scale).astype(int), 0, n - 1).tolist()
    return [kept[min(i, len(kept) - 1)] for i in range(k)]


def _pixel(frame):
    return frame.getpixel((0, 0))[0]


def test_clinical_clip_without_frame_rate_still_loads(tmp_path):
    path = _write_us(tmp_path / "clinical.dcm", CLINICAL_FRAMES, CLINICAL_FRAMES)
    frames, error, peak = _traced(lambda: _read(path))
    assert error is None and peak < ALLOCATION_BUDGET
    assert [_pixel(frame) for frame in frames] == list(range(N_FRAMES))


def test_clinical_frame_time_keeps_the_resampled_frames(tmp_path):
    import pydicom

    path = _write_us(tmp_path / "paced.dcm", 48, 48, FrameTime=1000.0 / 30.0)
    stored = float(pydicom.dcmread(path, stop_before_pixels=True).FrameTime)
    frames, error, peak = _traced(lambda: _read(path))
    assert error is None and peak < ALLOCATION_BUDGET
    assert [_pixel(frame) for frame in frames] == _sampled_source_indices(48, 1000.0 / stored)


def test_clinical_cine_rate_still_loads(tmp_path):
    path = _write_us(tmp_path / "cine.dcm", 48, 48, CineRate=30)
    frames, error, peak = _traced(lambda: _read(path))
    assert error is None and len(frames) == N_FRAMES and peak < ALLOCATION_BUDGET
    assert [_pixel(frame) for frame in frames] == _sampled_source_indices(48, 30.0)


@pytest.mark.parametrize("src_fps", [None, 0, -1])
def test_resample_indices_does_not_materialize_a_hostile_frame_count(src_fps):
    length = _expanded_length(HOSTILE_FRAMES, src_fps)
    assert length >= HOSTILE_FRAMES
    _, error, peak = _traced(lambda: resample_indices(HOSTILE_FRAMES, src_fps, TARGET_FPS))
    _assert_refused(error, peak)


def test_resample_indices_does_not_materialize_an_expanded_timeline():
    src_fps = 1000.0 / HOSTILE_FRAME_TIME
    assert _expanded_length(8, src_fps) >= HOSTILE_FRAMES
    _, error, peak = _traced(lambda: resample_indices(8, src_fps, TARGET_FPS))
    _assert_refused(error, peak)


def test_hostile_number_of_frames_is_refused_before_the_index_is_built(tmp_path):
    path = _write_us(tmp_path / "hostile.dcm", HOSTILE_FRAMES, 2)
    assert path.stat().st_size < 4096
    _, error, peak = _traced(lambda: _read(path))
    _assert_refused(error, peak)


def test_hostile_frame_time_is_refused_before_the_index_is_built(tmp_path):
    src_fps = 1000.0 / HOSTILE_FRAME_TIME
    assert _expanded_length(8, src_fps) >= HOSTILE_FRAMES
    path = _write_us(tmp_path / "slow.dcm", 8, 8, FrameTime=HOSTILE_FRAME_TIME)
    _, error, peak = _traced(lambda: _read(path))
    _assert_refused(error, peak)


@pytest.mark.parametrize("tag", ["CineRate", "RecommendedDisplayFrameRate"])
def test_hostile_integer_frame_rate_is_refused_before_the_index_is_built(tmp_path, tag):
    # The smallest positive integer rate stretches the timeline to 24 times the header count.
    assert _expanded_length(HOSTILE_CINE_FRAMES, 1) >= HOSTILE_FRAMES
    path = _write_us(tmp_path / "rate.dcm", HOSTILE_CINE_FRAMES, 2, **{tag: 1})
    assert path.stat().st_size < 64 * 1024
    _, error, peak = _traced(lambda: _read(path))
    _assert_refused(error, peak)


class _Model:
    def __init__(self):
        self.encoded = False

    def encode_clips(self, batch):
        self.encoded = True
        raise AssertionError("model invoked")


def _service():
    import logic

    service = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    service.models = {logic.MODEL_KEY: _Model()}
    service.default_selection = "multiframe"
    service.batch_size = 1
    return service


def _predict(service, payload):
    from utils.http_utils import PredictRequest

    request = PredictRequest(
        outputMode="JSON",
        seriesInstanceImages={"1": {"1": base64.b64encode(payload).decode("ascii")}},
    )
    return service._run_inference(request)


def _assert_inference_refused(value, error, peak, model):
    assert peak < ALLOCATION_BUDGET, peak
    assert model.encoded is False
    if error is None:
        assert value["clipsUsed"] == 0
        assert value.get("skipReason")
        return
    _assert_refused(error, peak)


def test_inference_refuses_a_hostile_number_of_frames_before_building_the_index(tmp_path):
    path = _write_us(tmp_path / "hostile.dcm", HOSTILE_FRAMES, 2)
    service = _service()
    value, error, peak = _traced(lambda: _predict(service, path.read_bytes()))
    _assert_inference_refused(value, error, peak, service.models["echoalign"])


def test_inference_refuses_a_hostile_frame_time_before_building_the_index(tmp_path):
    path = _write_us(tmp_path / "slow.dcm", 8, 8, FrameTime=HOSTILE_FRAME_TIME)
    service = _service()
    value, error, peak = _traced(lambda: _predict(service, path.read_bytes()))
    _assert_inference_refused(value, error, peak, service.models["echoalign"])


def test_inference_still_skips_a_single_frame_without_allocating(tmp_path):
    path = _write_us(tmp_path / "still.dcm", 1, 1)
    service = _service()
    value, error, peak = _traced(lambda: _predict(service, path.read_bytes()))
    assert error is None and peak < ALLOCATION_BUDGET
    assert value["clipsUsed"] == 0 and value["skipped"]["single_frame"] == 1
    assert service.models["echoalign"].encoded is False
