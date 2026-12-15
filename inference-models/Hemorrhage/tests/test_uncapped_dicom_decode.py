"""Oversized compressed CT slices must be rejected before pixel allocation.

The hemorrhage handler base64-decodes a series and passes it to dicom2nifti
with no matrix cap. pydicom 3.0.2 allocates an encapsulated frame from the
declared rows and columns before it checks that the compressed bytes expand
to that size. These tests fail while that allocation still happens.

The same converter is copied in TotalSegmentator and both ECHO-PRIME images.
BrainGPT_v1.pipeline_script.BrainGPTInference.predict stacks pixel_array with
the same uncapped decode, and is not imported here because that module loads
the Otter model stack before the decode.
"""

import json
import os
import subprocess
import sys
import textwrap
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parents[3]
HEMORRHAGE = REPO / "inference-models" / "Hemorrhage"
CONVERTERS = {
    "hemorrhage": HEMORRHAGE,
    "totalsegmentator": REPO / "inference-models" / "TotalSegmentator",
    "echoprime-generic": REPO / "inference-models" / "ECHO-PRIME" / "generic",
    "echoprime-view": REPO / "inference-models" / "ECHO-PRIME" / "view_classifier",
}

# 4096 is above a head CT matrix (512, and 1024 is already generous). It is
# large enough that the pinned decoder's preallocation moves VmPeak by tens
# of mebibytes, and small enough to measure without exhausting the host.
REJECT_MATRIX = 4096
# Header parsing of a normal series stays well under this. The decoder's
# preallocation of a 4096 matrix does not.
MAX_GROWTH_KB = 8 * 1024

WORKER = textwrap.dedent(
    """
    import base64, json, os, struct, sys
    from io import BytesIO
    from pathlib import Path

    from pydicom.dataset import Dataset, FileMetaDataset
    from pydicom.encaps import encapsulate
    from pydicom.uid import CTImageStorage, JPEGBaseline8Bit, RLELossless, generate_uid
    from utils.genericLogic import BasePredictionService

    def vm_peak_kb():
        for line in open("/proc/self/status"):
            if line.startswith("VmPeak:"):
                return int(line.split()[1])
        raise RuntimeError("VmPeak missing")

    def rle_runs(nbytes):
        chunks = []
        left = nbytes
        while left:
            run = min(128, left)
            chunks.append(bytes([257 - run, 0]))
            left -= run
        return b"".join(chunks)

    def frame(kind, rows, columns, bits):
        if kind == "rle":
            if bits == 8:
                header = struct.pack("<16I", 1, 64, *([0] * 14))
                return header + rle_runs(rows * columns)
            header = struct.pack("<16I", 2, 64, 66, *([0] * 13))
            # Two declared segments, each one literal byte. The decoder
            # allocates rows*columns*2 before it notices the segments are short.
            return header + bytes([0, 0, 0, 0])
        from PIL import Image
        buf = BytesIO()
        Image.new("L", (2, 2), 0).save(buf, format="JPEG", quality=90)
        return buf.getvalue()

    def slice_b64(index, rows, columns, kind, bits, study, series, pixel):
        syntax = RLELossless if kind == "rle" else JPEGBaseline8Bit
        ds = Dataset()
        ds.file_meta = FileMetaDataset()
        ds.file_meta.TransferSyntaxUID = syntax
        ds.file_meta.MediaStorageSOPClassUID = CTImageStorage
        ds.file_meta.MediaStorageSOPInstanceUID = generate_uid()
        ds.file_meta.ImplementationClassUID = generate_uid()
        ds.SOPClassUID = CTImageStorage
        ds.SOPInstanceUID = ds.file_meta.MediaStorageSOPInstanceUID
        ds.StudyInstanceUID = study
        ds.SeriesInstanceUID = series
        ds.Modality = "CT"
        ds.SeriesNumber = 1
        ds.InstanceNumber = index
        ds.ImageType = ["ORIGINAL", "PRIMARY", "AXIAL"]
        ds.Rows = rows
        ds.Columns = columns
        ds.SamplesPerPixel = 1
        ds.PhotometricInterpretation = "MONOCHROME2"
        ds.BitsAllocated = bits
        ds.BitsStored = bits
        ds.HighBit = bits - 1
        ds.PixelRepresentation = 0
        ds.PixelSpacing = [0.5, 0.5]
        ds.SliceThickness = 1.0
        ds.ImageOrientationPatient = [1, 0, 0, 0, 1, 0]
        ds.ImagePositionPatient = [0, 0, float(index)]
        ds.PixelData = encapsulate([pixel])
        ds["PixelData"].is_undefined_length = True
        ds.is_little_endian = True
        ds.is_implicit_VR = False
        buf = BytesIO()
        ds.save_as(buf, write_like_original=False)
        return base64.b64encode(buf.getvalue()).decode("ascii")

    def main():
        spec = json.loads(sys.argv[1])
        work = Path(spec["work"])
        work.mkdir(parents=True, exist_ok=True)
        os.chdir(work)
        os.environ["TMPDIR"] = str(work)
        before = {p.relative_to(work) for p in work.rglob("*")}
        study, series = generate_uid(), generate_uid()
        images = {}
        for index, matrix in enumerate(spec["matrices"], start=1):
            rows, columns = matrix
            images[index] = slice_b64(
                index, rows, columns, spec["kind"], spec["bits"], study, series,
                frame(spec["kind"], rows, columns, spec["bits"]),
            )
        started = vm_peak_kb()
        service = BasePredictionService()
        try:
            _, nifti = service.get_series_from_seriesInstanceImages({1: images})
            status = "accepted"
            detail = list(nifti[0].shape)
        except Exception as exc:
            status = "rejected"
            detail = f"{type(exc).__name__}: {exc}".splitlines()[0][:500]
        created = sorted(str(p) for p in {q.relative_to(work) for q in work.rglob("*")} - before)
        json.dump({
            "status": status,
            "detail": detail,
            "delta_kb": vm_peak_kb() - started,
            "created": created,
        }, sys.stdout)

    if __name__ == "__main__":
        main()
    """
)


def _run(root: Path, spec: dict) -> dict:
    env = os.environ.copy()
    env["PYTHONPATH"] = os.pathsep.join(
        [str(root), *env.get("PYTHONPATH", "").split(os.pathsep)]
    )
    env["PYTHONPATH"] = env["PYTHONPATH"].strip(os.pathsep)
    completed = subprocess.run(
        [sys.executable, "-c", WORKER, json.dumps(spec)],
        cwd=root,
        env=env,
        text=True,
        capture_output=True,
        check=False,
    )
    assert completed.returncode == 0, completed.stderr
    return json.loads(completed.stdout)


def _rejected(result: dict) -> None:
    assert result["created"] == [], result
    assert result["delta_kb"] < MAX_GROWTH_KB, result
    assert result["status"] == "rejected", result
    text = str(result["detail"]).lower()
    assert any(token in text for token in ("row", "column", "dimension", "decoded")), result


def test_head_ct_matrix_still_converts(tmp_path):
    result = _run(
        HEMORRHAGE,
        {
            "work": str(tmp_path),
            "kind": "rle",
            "bits": 8,
            "matrices": [[512, 512]] * 4,
        },
    )
    assert result["created"] == [], result
    assert result["delta_kb"] < MAX_GROWTH_KB, result
    assert result["status"] == "accepted", result
    assert result["detail"] == [512, 512, 4]


@pytest.mark.parametrize("root", list(CONVERTERS.values()), ids=list(CONVERTERS))
def test_rle_series_over_ct_matrix_is_rejected_before_allocation(tmp_path, root):
    result = _run(
        root,
        {
            "work": str(tmp_path),
            "kind": "rle",
            "bits": 8,
            "matrices": [[REJECT_MATRIX, REJECT_MATRIX]] * 4,
        },
    )
    _rejected(result)


def test_sixteen_bit_rle_series_is_rejected_before_allocation(tmp_path):
    result = _run(
        HEMORRHAGE,
        {
            "work": str(tmp_path),
            "kind": "rle",
            "bits": 16,
            "matrices": [[REJECT_MATRIX, REJECT_MATRIX]] * 4,
        },
    )
    _rejected(result)


def test_jpeg_series_over_ct_matrix_is_rejected_before_allocation(tmp_path):
    result = _run(
        HEMORRHAGE,
        {
            "work": str(tmp_path),
            "kind": "jpeg",
            "bits": 8,
            "matrices": [[REJECT_MATRIX, REJECT_MATRIX]] * 4,
        },
    )
    _rejected(result)


def test_a_later_slice_cannot_skip_the_matrix_check(tmp_path):
    result = _run(
        HEMORRHAGE,
        {
            "work": str(tmp_path),
            "kind": "rle",
            "bits": 8,
            "matrices": [[8, 8], [8, 8], [8, 8], [REJECT_MATRIX, REJECT_MATRIX]],
        },
    )
    _rejected(result)


def test_one_oversized_slice_is_rejected_for_its_matrix(tmp_path):
    result = _run(
        HEMORRHAGE,
        {
            "work": str(tmp_path),
            "kind": "rle",
            "bits": 8,
            "matrices": [[REJECT_MATRIX, REJECT_MATRIX]],
        },
    )
    _rejected(result)
