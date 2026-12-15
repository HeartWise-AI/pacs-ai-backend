"""Segmentation DICOM decode must refuse oversized pixel matrices first.

``get_series_from_seriesInstanceImages`` is the call
``CustomPredictionService._handle_ohif_annotations_output`` makes before any
model runs. It must reject a series, before pydicom or dicom2nifti decode
pixel data and without creating a file, when any of these is exceeded:

- 2048 rows or 2048 columns on an instance
- 2048 instances in the series
- 2048 frames on an instance
- 2 GiB estimated decoded bytes, computed as
  rows * columns * samples_per_pixel * (bits_allocated // 8) * frames * instances

Frames default to 1 when Number of Frames is absent. A four-slice 16x16
uncompressed CT series is inside these bounds and must still convert.

The same helper is copied into Hemorrhage and called from its OHIF handler.
Both copies are covered. EchoPrime's unused copy of the helper is not called
by that model and is not covered here.
"""

import base64
import json
import os
import struct
import subprocess
import sys
from io import BytesIO
from pathlib import Path

import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate
from pydicom.uid import (
    CTImageStorage,
    ExplicitVRLittleEndian,
    JPEGBaseline8Bit,
    RLELossless,
    UID,
    generate_uid,
)

MAX_ROWS = 2048
MAX_COLUMNS = 2048
MAX_INSTANCES = 2048
MAX_FRAMES = 2048
MAX_DECODED_BYTES = 2 * 1024**3

ENHANCED_CT = UID("1.2.840.10008.5.1.4.1.1.2.1")
MODEL_ROOTS = {
    "TotalSegmentator": Path(__file__).resolve().parents[1],
    "Hemorrhage": Path(__file__).resolve().parents[2] / "Hemorrhage",
}


def _status_kb():
    values = {}
    for line in Path("/proc/self/status").read_text().splitlines():
        if line.startswith(("VmHWM:", "VmPeak:")):
            key, value = line.split()[:2]
            values[key] = int(value)
    return values


def _rle_frame():
    # 16-bit mono needs two RLE segments. The header says so; the bytes do not expand to the matrix.
    header = struct.pack("<16I", 2, 64, 66, *([0] * 13))
    return header + b"\x81\x00"


def _instance(
    *,
    rows,
    columns,
    instance_number,
    study_uid,
    series_uid,
    syntax,
    bits,
    frames=None,
    sop_class=CTImageStorage,
    frame_groups=0,
):
    file_meta = FileMetaDataset()
    file_meta.MediaStorageSOPClassUID = sop_class
    file_meta.MediaStorageSOPInstanceUID = generate_uid()
    file_meta.TransferSyntaxUID = syntax
    dataset = Dataset()
    dataset.file_meta = file_meta
    dataset.SOPClassUID = sop_class
    dataset.SOPInstanceUID = file_meta.MediaStorageSOPInstanceUID
    dataset.Modality = "CT"
    dataset.StudyInstanceUID = study_uid
    dataset.SeriesInstanceUID = series_uid
    dataset.SeriesNumber = 1
    dataset.InstanceNumber = instance_number
    dataset.ImageOrientationPatient = [1, 0, 0, 0, 1, 0]
    dataset.ImagePositionPatient = [0, 0, float(instance_number)]
    dataset.PixelSpacing = [1, 1]
    dataset.SliceThickness = 1
    dataset.Rows = rows
    dataset.Columns = columns
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.BitsAllocated = bits
    dataset.BitsStored = bits
    dataset.HighBit = bits - 1
    dataset.PixelRepresentation = 0
    if frames:
        dataset.NumberOfFrames = str(frames)
    if syntax == ExplicitVRLittleEndian:
        dataset.PixelData = (b"\x00" * (bits // 8)) * (rows * columns)
    elif syntax == JPEGBaseline8Bit:
        dataset.PixelData = encapsulate([b"\xff\xd8\xff\xd9"])
    else:
        dataset.PixelData = encapsulate([_rle_frame()])
    if frame_groups:
        groups = []
        for index in range(frame_groups):
            frame = Dataset()
            orientation = Dataset()
            orientation.ImageOrientationPatient = [1, 0, 0, 0, 1, 0]
            position = Dataset()
            position.ImagePositionPatient = [0, 0, float(index)]
            frame.PlaneOrientationSequence = [orientation]
            frame.PlanePositionSequence = [position]
            content = Dataset()
            content.InStackPositionNumber = index + 1
            content.DimensionIndexValues = [index + 1]
            frame.FrameContentSequence = [content]
            groups.append(frame)
        dataset.PerFrameFunctionalGroupsSequence = groups
        dataset.NumberOfFrames = str(frame_groups)
    dataset.is_little_endian = True
    dataset.is_implicit_VR = False
    buffer = BytesIO()
    dataset.save_as(buffer, write_like_original=False)
    return buffer.getvalue()


def _series(count, **kwargs):
    study_uid, series_uid = generate_uid(), generate_uid()
    return [
        _instance(
            instance_number=index,
            study_uid=study_uid,
            series_uid=series_uid,
            **kwargs,
        )
        for index in range(1, count + 1)
    ]


def _case_bytes(case):
    if case == "raw-ok":
        return _series(4, rows=16, columns=16, syntax=ExplicitVRLittleEndian, bits=16)
    if case == "rle-classic-over-rows":
        return _series(4, rows=MAX_ROWS + 2048, columns=MAX_COLUMNS + 2048, syntax=RLELossless, bits=16)
    if case == "rle-classic-one":
        return _series(1, rows=MAX_ROWS + 2048, columns=MAX_COLUMNS + 2048, syntax=RLELossless, bits=16)
    if case == "rle-enhanced-one":
        return _series(
            1,
            rows=MAX_ROWS + 2048,
            columns=MAX_COLUMNS + 2048,
            syntax=RLELossless,
            bits=16,
            sop_class=ENHANCED_CT,
            frame_groups=4,
        )
    if case == "jpeg-classic-over-rows":
        return _series(
            4,
            rows=MAX_ROWS + 2048,
            columns=MAX_COLUMNS + 2048,
            syntax=JPEGBaseline8Bit,
            bits=8,
        )
    if case == "rle-too-many-frames":
        return _series(
            4,
            rows=64,
            columns=64,
            syntax=RLELossless,
            bits=16,
            frames=MAX_FRAMES + 2049,
        )
    if case == "rle-decoded-bytes":
        # Each axis is inside its own cap. The product is just over 2 GiB.
        return _series(4, rows=MAX_ROWS, columns=MAX_COLUMNS, syntax=RLELossless, bits=16, frames=257)
    if case == "raw-too-many-slices":
        return _series(MAX_INSTANCES + 1, rows=8, columns=8, syntax=ExplicitVRLittleEndian, bits=16)
    raise KeyError(case)


def _declared_matrix_bytes(case):
    """Bytes of one decoded frame, or of every frame when the frame count is the bomb."""
    if case == "jpeg-classic-over-rows":
        return 4096 * 4096
    if case == "rle-too-many-frames":
        return 64 * 64 * 2 * (MAX_FRAMES + 2049)
    if case == "rle-decoded-bytes":
        return MAX_ROWS * MAX_COLUMNS * 2 * 257
    if case in {"rle-classic-over-rows", "rle-classic-one", "rle-enhanced-one"}:
        return 4096 * 4096 * 2
    return 0


def _run_child(model_name, case, workdir):
    completed = subprocess.run(
        [sys.executable, str(Path(__file__).resolve()), model_name, case],
        cwd=workdir,
        check=False,
        capture_output=True,
        text=True,
    )
    if completed.returncode != 0 or not completed.stdout.strip():
        raise AssertionError(
            f"{model_name} {case} exited {completed.returncode}\n"
            f"stdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
        )
    return json.loads(completed.stdout.strip().splitlines()[-1])


def _assert_refused_without_matrix(model_name, case, tmp_path):
    payload = _run_child(model_name, case, tmp_path)
    declared = _declared_matrix_bytes(case)
    assert payload["files"] == 0
    assert payload["ok"] is False
    assert payload["hwm_delta"] * 1024 < declared // 2
    assert payload["peak_delta"] * 1024 < declared // 2
    return payload


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_series_inside_bounds_converts(model_name, tmp_path):
    payload = _run_child(model_name, "raw-ok", tmp_path)
    assert payload["ok"] is True
    assert payload["shape"] == [16, 16, 4]
    assert payload["files"] == 0


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_oversized_rle_series_is_refused_before_allocation(model_name, tmp_path):
    _assert_refused_without_matrix(model_name, "rle-classic-over-rows", tmp_path)


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_single_enhanced_rle_instance_is_refused_before_allocation(model_name, tmp_path):
    _assert_refused_without_matrix(model_name, "rle-enhanced-one", tmp_path)


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_oversized_jpeg_series_is_refused_before_allocation(model_name, tmp_path):
    import gdcm

    assert gdcm.Version.GetVersion() == "3.0.25"
    _assert_refused_without_matrix(model_name, "jpeg-classic-over-rows", tmp_path)


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_excess_frame_count_is_refused_before_allocation(model_name, tmp_path):
    _assert_refused_without_matrix(model_name, "rle-too-many-frames", tmp_path)


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_estimated_decoded_bytes_are_refused_before_allocation(model_name, tmp_path):
    _assert_refused_without_matrix(model_name, "rle-decoded-bytes", tmp_path)


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_single_classic_slice_does_not_allocate_its_matrix(model_name, tmp_path):
    _assert_refused_without_matrix(model_name, "rle-classic-one", tmp_path)


@pytest.mark.parametrize("model_name", sorted(MODEL_ROOTS))
def test_excess_slice_count_is_refused(model_name, tmp_path):
    payload = _run_child(model_name, "raw-too-many-slices", tmp_path)
    assert payload["files"] == 0
    assert payload["ok"] is False


def _child(model_name, case):
    root = MODEL_ROOTS[model_name]
    sys.path.insert(0, str(root))
    from utils.genericLogic import BasePredictionService

    blobs = _case_bytes(case)
    encoded = {
        "1": {str(index + 1): base64.b64encode(blob).decode("ascii") for index, blob in enumerate(blobs)}
    }
    before = _status_kb()
    before_files = set(os.listdir("."))
    outcome = {"ok": False, "error": "", "shape": None}
    try:
        _, nifti_images = BasePredictionService().get_series_from_seriesInstanceImages(encoded)
        outcome["ok"] = True
        outcome["shape"] = list(nifti_images[0].shape)
    except Exception as exc:
        outcome["error"] = f"{type(exc).__name__}: {exc}".splitlines()[0]
    after = _status_kb()
    outcome["hwm_delta"] = after["VmHWM:"] - before["VmHWM:"]
    outcome["peak_delta"] = after["VmPeak:"] - before["VmPeak:"]
    outcome["files"] = len(set(os.listdir(".")) - before_files)
    print(json.dumps(outcome))


if __name__ == "__main__":
    _child(sys.argv[1], sys.argv[2])
