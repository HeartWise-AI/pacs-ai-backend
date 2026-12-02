"""EchoPrime must not expand every input frame to 224x224 before it keeps a slice.

The metadata path, the full-DICOM path, and the on-disk DICOM path all call
preprocess_video, which keeps 32 frames and then strides by 2 (16 frames).
A study whose frame count is above that, including a few-megabyte 10x10
ultrasound, has to be rejected or sliced before any full-resolution buffer
is allocated.
"""

import base64
import io
import os
import sys
import threading
from pathlib import Path

import numpy as np
import pytest
import torch
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.uid import ExplicitVRLittleEndian, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import EchoPrime

VIDEO_SIZE = 224
# preprocess_video keeps this many frames, then takes every second one.
FRAMES_KEPT = 32
# float64 working image plus the float32 tensor copied from it.
BYTES_PER_EXPANDED_FRAME = VIDEO_SIZE * VIDEO_SIZE * 3 * (8 + 4)
ALLOCATION_BUDGET = FRAMES_KEPT * BYTES_PER_EXPANDED_FRAME + 48 * 1024 * 1024
ATTACK_FRAMES = 128
ROWS = 10
COLUMNS = 10


def _model():
    model = EchoPrime.EchoPrimeInference.__new__(EchoPrime.EchoPrimeInference)
    model.VIDEO_SIZE = VIDEO_SIZE
    model.FRAMES_TO_TAKE = FRAMES_KEPT
    model.FRAME_STRIDE = 2
    model.DEVICE = torch.device("cpu")
    model.MEAN = torch.tensor([29.110628, 28.076836, 29.096405]).reshape(3, 1, 1, 1)
    model.STD = torch.tensor([47.989223, 46.456997, 47.20083]).reshape(3, 1, 1, 1)
    return model


def _resident_bytes():
    return int(open("/proc/self/statm").read().split()[1]) * os.sysconf("SC_PAGE_SIZE")


class _Allocation:
    def __init__(self):
        self.shapes = []
        self.peak_delta = 0
        self._restore = []

    def __enter__(self):
        seen = set()
        for module in (EchoPrime.np, EchoPrime.video_utils.np):
            if id(module) in seen:
                continue
            seen.add(id(module))
            original = module.zeros

            def wrapped(shape, *args, _original=original, **kwargs):
                if isinstance(shape, int):
                    self.shapes.append((shape,))
                else:
                    self.shapes.append(tuple(shape))
                return _original(shape, *args, **kwargs)

            module.zeros = wrapped
            self._restore.append((module, original))
        self._baseline = _resident_bytes()
        self._peak = self._baseline
        self._stop = False

        def sample():
            while not self._stop:
                resident = _resident_bytes()
                if resident > self._peak:
                    self._peak = resident

        self._thread = threading.Thread(target=sample)
        self._thread.start()
        return self

    def __exit__(self, *_):
        self._stop = True
        self._thread.join()
        for module, original in self._restore:
            module.zeros = original
        self.peak_delta = self._peak - self._baseline

    def expanded_frames(self):
        counts = []
        for shape in self.shapes:
            if len(shape) == 4 and shape[1:] == (VIDEO_SIZE, VIDEO_SIZE, 3):
                counts.append(shape[0])
            elif len(shape) == 4 and shape[0] == 3 and shape[2:] == (VIDEO_SIZE, VIDEO_SIZE):
                counts.append(shape[1])
        return counts


def _assert_within_budget(allocation, label):
    expanded = allocation.expanded_frames()
    over = [count for count in expanded if count > FRAMES_KEPT]
    message = (
        f"{label} expanded frames {expanded}, RSS delta {allocation.peak_delta} bytes; "
        f"keep at most {FRAMES_KEPT} frames within {ALLOCATION_BUDGET} bytes"
    )
    assert not over and allocation.peak_delta <= ALLOCATION_BUDGET, message


def _metadata(frames, rows, columns, channels):
    if channels == 1:
        pixels = np.zeros((frames, rows, columns), dtype=np.uint8)
        pixels[:, 2 : rows - 2, 2 : columns - 2] = 180
    else:
        pixels = np.zeros((frames, rows, columns, channels), dtype=np.uint8)
        pixels[:, 2 : rows - 2, 2 : columns - 2, :] = 180
    return {
        "1": {
            "00280010": {"Value": [rows]},
            "00280011": {"Value": [columns]},
            "00280008": {"Value": [frames]},
            "00280002": {"Value": [channels]},
            "7FE00010": {"InlineBinary": base64.b64encode(pixels.tobytes()).decode("ascii")},
        }
    }


def _dicom_bytes(frames, rows, columns, channels):
    if channels == 1:
        pixels = np.zeros((frames, rows, columns), dtype=np.uint8)
        pixels[:, 2 : rows - 2, 2 : columns - 2] = 180
        photometric = "MONOCHROME2"
    else:
        pixels = np.zeros((frames, rows, columns, channels), dtype=np.uint8)
        pixels[:, 2 : rows - 2, 2 : columns - 2, :] = 180
        photometric = "RGB"
    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.3.1"
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.StudyInstanceUID = generate_uid()
    dataset.SeriesInstanceUID = generate_uid()
    dataset.Modality = "US"
    dataset.NumberOfFrames = frames
    dataset.Rows = rows
    dataset.Columns = columns
    dataset.SamplesPerPixel = channels
    dataset.PhotometricInterpretation = photometric
    if channels > 1:
        dataset.PlanarConfiguration = 0
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelRepresentation = 0
    dataset.PixelData = pixels.tobytes()
    buffer = io.BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()


def test_short_metadata_study_still_preprocesses():
    model = _model()
    with _Allocation() as allocation:
        result = model.process_single_series_instance_metadata(_metadata(8, 32, 32, 3))
    assert tuple(result.shape) == (1, 3, 16, VIDEO_SIZE, VIDEO_SIZE)
    _assert_within_budget(allocation, "short study")


@pytest.mark.parametrize(
    "channels",
    [3, 1],
    ids=["rgb-10x10", "grayscale-10x10"],
)
def test_metadata_does_not_expand_every_frame(channels):
    model = _model()
    with _Allocation() as allocation:
        try:
            model.process_single_series_instance_metadata(
                _metadata(ATTACK_FRAMES, ROWS, COLUMNS, channels)
            )
        except Exception:
            pass
    _assert_within_budget(allocation, f"metadata channels={channels}")


def test_full_dicom_payload_does_not_expand_every_frame():
    model = _model()
    encoded = base64.b64encode(_dicom_bytes(ATTACK_FRAMES, ROWS, COLUMNS, 3)).decode("ascii")
    with _Allocation() as allocation:
        try:
            model.process_series_instance_images({1: {1: encoded}})
        except Exception:
            pass
    _assert_within_budget(allocation, "full dicom payload")


def test_dicom_file_does_not_expand_every_frame(tmp_path):
    model = _model()
    path = tmp_path / "synthetic.dcm"
    path.write_bytes(_dicom_bytes(ATTACK_FRAMES, ROWS, COLUMNS, 3))
    with _Allocation() as allocation:
        try:
            model.process_single_dicom(str(path))
        except Exception:
            pass
    _assert_within_budget(allocation, "dicom file")
