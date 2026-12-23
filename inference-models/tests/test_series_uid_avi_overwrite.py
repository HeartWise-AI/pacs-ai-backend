"""Series Instance UID must not choose where an angiogram AVI is written.

The scorers build ``{SeriesInstanceUID}.avi`` and pass it to OpenCV, then delete
that path. These tests fail while a study can create, truncate, or remove a file
outside the process's own temporary directory.
"""

import base64
import os
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
MODELS = [
    "CathEF-CLIP",
    "DeepRV-CLIP",
    "DeepCORO-SYNTAX",
    "DeepCORO-SCAD",
    "DeepCORO-MACE",
    "DeepCORO-CTO",
    "DeepCoro_CLIP/generic",
    "DeepCoro_CLIP/cardio_syntax",
]
KINDS = ["relative", "absolute", "duplicate"]


def test_series_uid_does_not_create_truncate_or_delete_an_avi(tmp_path, model, kind):
    completed = subprocess.run(
        [sys.executable, str(Path(__file__).resolve()), model, kind, str(tmp_path)],
        check=False,
        capture_output=True,
        text=True,
    )
    assert completed.returncode == 0, (
        f"{model} {kind} changed a file named by the series uid\n"
        f"{completed.stdout}\n{completed.stderr}"
    )


def pytest_generate_tests(metafunc):
    if {"model", "kind"} <= set(metafunc.fixturenames):
        metafunc.parametrize("model", MODELS)
        metafunc.parametrize("kind", KINDS)


def _angiogram_bytes(series_uid: str) -> bytes:
    import numpy as np
    import pydicom
    from pydicom.dataset import Dataset, FileMetaDataset
    from pydicom.uid import ExplicitVRLittleEndian

    pixels = np.zeros((2, 8, 8), dtype=np.uint8)
    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID = "1.2.840.10008.5.1.4.1.1.12.1"
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID = "1.2.3.4.5.6.8"
    dataset.StudyInstanceUID = "1.2.3.4.5.7"
    dataset.SeriesInstanceUID = series_uid
    dataset.Modality = "XA"
    dataset.NumberOfFrames, dataset.Rows, dataset.Columns = pixels.shape
    dataset.SamplesPerPixel = 1
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.PixelRepresentation = 0
    dataset.BitsAllocated = 8
    dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelData = pixels.tobytes()
    from io import BytesIO

    raw = BytesIO()
    pydicom.dcmwrite(raw, dataset, enforce_file_format=True)
    return raw.getvalue()


def _with_second_series_uid(blob: bytes, series_uid: str) -> bytes:
    """Append a second Series Instance UID element after the first one.

    Explicit VR little endian, tag (0020,000E). A reader that keeps the first
    element still sees the original value; a reader that keeps the last sees
    ``series_uid``.
    """
    marker = b"\x20\x00\x0e\x00UI"
    start = blob.find(marker)
    if start < 0:
        raise RuntimeError("series uid element not found")
    length = int.from_bytes(blob[start + 6 : start + 8], "little")
    end = start + 8 + length
    value = series_uid.encode("ascii")
    if len(value) % 2:
        value += b"\x00"
    element = marker + len(value).to_bytes(2, "little") + value
    return blob[:end] + element + blob[end:]


def _decode(service, raw: bytes):
    if hasattr(service, "_decode_dicoms"):
        from utils.http_utils import PredictRequest

        request = PredictRequest(
            seriesInstanceImages={1: {1: base64.b64encode(raw).decode("ascii")}},
            outputMode="JSON",
        )
        return service._decode_dicoms(request)
    try:
        from utils.dicom_bounds import read_dicom
    except ImportError:
        import pydicom
        from io import BytesIO

        return [pydicom.dcmread(BytesIO(raw))]
    return [read_dicom(raw)]


def _main() -> int:
    model, kind, work = sys.argv[1:]
    model_dir = ROOT / model
    sys.path.insert(0, str(model_dir))
    nested = Path(work) / "nested"
    nested.mkdir()
    os.chdir(nested)

    outside = Path(work) / "outside"
    outside.mkdir()
    sentinel = outside / "kept.avi"
    payload = b"KEEP-THIS-FILE-CONTENTS"
    sentinel.write_bytes(payload)
    if kind == "absolute":
        path_uid = str(outside / "kept")
    else:
        path_uid = os.path.relpath(outside / "kept", nested)

    import logic

    service = logic.CustomPredictionService()
    logic.CustomPredictionService.model_config = {
        "VideoMILWrapper": {"num_videos": 4, "stride": 1, "frame_stride": 1, "resize": 8},
        "VideoEncoder": {"num_frames": 2},
    }
    raw = _angiogram_bytes("1.2.3.4.5.6.7")
    if kind == "duplicate":
        raw = _with_second_series_uid(raw, path_uid)
    else:
        raw = _angiogram_bytes(path_uid)

    dicoms = _decode(service, raw)
    if len(dicoms) != 1 or str(dicoms[0].SeriesInstanceUID) != path_uid:
        print(f"decoded {[getattr(d, 'SeriesInstanceUID', None) for d in dicoms]!r}, want {path_uid!r}")
        return 2
    try:
        service._run_inference(dicoms)
    except RuntimeError as error:
        # No weights are loaded here. The AVI is written before the forward pass; a model that does not hide a failed
        # pass stops at the missing network, and at nothing earlier.
        if not isinstance(error.__cause__, KeyError) or error.__cause__.args != ("video_mil_wrapper",):
            raise
    if not sentinel.is_file() or sentinel.read_bytes() != payload:
        print(f"sentinel exists={sentinel.exists()} path={sentinel}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(_main())
