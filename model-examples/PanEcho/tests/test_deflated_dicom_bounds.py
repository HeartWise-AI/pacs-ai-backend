"""A Deflated Explicit VR upload must not be expanded without a bound.

JSON and HTML prediction both read instances in ``CustomPredictionService._extract_dicoms``.
That read calls ``pydicom.dcmread`` before Number of Frames is checked and before the
bounded pixel decoder runs. These tests fail while that call still materializes a
deflated dataset larger than the pixel budget.
"""

from __future__ import annotations

import base64
import subprocess
import sys
import textwrap
import zlib
from io import BytesIO
from pathlib import Path

from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.uid import DeflatedExplicitVRLittleEndian, ExplicitVRLittleEndian, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

# Same budget as utils.dicom_pixels.MAX_DECODED_BYTES. A bounded inflate may
# use it; the bomb below is larger, and the address limit leaves room for this
# budget but not for the whole bomb.
MAX_INFLATED_BYTES = 512 * 1024 * 1024
PEAK_RESIDENT_SLACK = MAX_INFLATED_BYTES + 88 * 1024 * 1024
ADDRESS_HEADROOM = PEAK_RESIDENT_SLACK + 200 * 1024 * 1024
BOMB_EXPANDED_BYTES = 1024 * 1024 * 1024

US_MULTIFRAME = "1.2.840.10008.5.1.4.1.1.3.1"


def _file_meta_length(blob: bytes) -> int:
    stream = BytesIO(blob)
    read_preamble(stream, False)
    _read_file_meta_info(stream)
    return stream.tell()


def _explicit_multiframe() -> bytes:
    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    dataset.file_meta.MediaStorageSOPClassUID = US_MULTIFRAME
    dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
    dataset.SeriesInstanceUID = generate_uid()
    dataset.Modality = "US"
    dataset.Rows = dataset.Columns = 8
    dataset.SamplesPerPixel = 1
    dataset.NumberOfFrames = 2
    dataset.PhotometricInterpretation = "MONOCHROME2"
    dataset.BitsAllocated = dataset.BitsStored = 8
    dataset.HighBit = 7
    dataset.PixelRepresentation = 0
    dataset.PixelData = b"\x10" * (2 * 8 * 8)
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    return buffer.getvalue()


def _deflated_bomb() -> bytes:
    """Part 10 file whose deflated dataset is zeros and expands to BOMB_EXPANDED_BYTES."""
    dataset = Dataset()
    dataset.file_meta = FileMetaDataset()
    dataset.file_meta.TransferSyntaxUID = DeflatedExplicitVRLittleEndian
    dataset.file_meta.MediaStorageSOPClassUID = US_MULTIFRAME
    dataset.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    dataset.SOPClassUID = dataset.file_meta.MediaStorageSOPClassUID
    dataset.SOPInstanceUID = dataset.file_meta.MediaStorageSOPInstanceUID
    buffer = BytesIO()
    dataset.save_as(buffer, enforce_file_format=True)
    header = buffer.getvalue()[: _file_meta_length(buffer.getvalue())]

    compressor = zlib.compressobj(wbits=-zlib.MAX_WBITS)
    payload = bytearray()
    block = b"\x00" * (1 << 20)
    remaining = BOMB_EXPANDED_BYTES
    while remaining:
        take = block if remaining >= len(block) else block[:remaining]
        payload += compressor.compress(take)
        remaining -= len(take)
    payload += compressor.flush()
    return header + bytes(payload)


def test_explicit_vr_multiframe_is_still_extracted():
    from logic import CustomPredictionService
    from utils.http_utils import PredictRequest

    raw = _explicit_multiframe()
    request = PredictRequest(
        outputMode="JSON",
        seriesInstanceImages={"1": {"1": base64.b64encode(raw).decode("ascii")}},
    )
    service = CustomPredictionService.__new__(CustomPredictionService)
    dicoms = service._extract_dicoms(request)

    assert len(dicoms) == 1
    assert int(dicoms[0].NumberOfFrames) == 2
    assert dicoms[0].file_meta.TransferSyntaxUID == ExplicitVRLittleEndian


def test_deflated_dataset_is_refused_before_it_is_fully_inflated(tmp_path: Path):
    bomb = _deflated_bomb()
    assert len(bomb) < 8 * 1024 * 1024
    meta = BytesIO(bomb)
    read_preamble(meta, False)
    assert _read_file_meta_info(meta).TransferSyntaxUID == DeflatedExplicitVRLittleEndian
    inflater = zlib.decompressobj(-zlib.MAX_WBITS)
    produced = 0
    data = bomb[meta.tell() :]
    while data and produced <= BOMB_EXPANDED_BYTES:
        produced += len(inflater.decompress(data, 1 << 20))
        data = inflater.unconsumed_tail
    assert produced >= BOMB_EXPANDED_BYTES

    bomb_path = tmp_path / "bomb.dcm"
    bomb_path.write_bytes(bomb)
    script = textwrap.dedent(
        """
        import base64, os, resource, sys
        from pathlib import Path

        root, bomb_path, headroom, peak_limit = sys.argv[1:]
        os.chdir(root)
        sys.path.insert(0, root)
        bomb = Path(bomb_path).read_bytes()

        def kilobytes(field):
            for line in open("/proc/self/status"):
                if line.startswith(field):
                    return int(line.split()[1])
            raise SystemExit(field)

        from logic import CustomPredictionService
        from utils.http_utils import PredictRequest

        before = set(Path(root).iterdir())
        base = kilobytes("VmSize:") * 1024
        limit = base + int(headroom)
        resource.setrlimit(resource.RLIMIT_AS, (limit, limit))
        resident_before = kilobytes("VmHWM:")

        request = PredictRequest(
            outputMode="JSON",
            seriesInstanceImages={"1": {"1": base64.b64encode(bomb).decode("ascii")}},
        )
        service = CustomPredictionService.__new__(CustomPredictionService)
        try:
            dicoms = service._extract_dicoms(request)
        except MemoryError:
            sys.exit(2)
        except Exception:
            dicoms = None
        resident_after = kilobytes("VmHWM:")
        if (resident_after - resident_before) * 1024 > int(peak_limit):
            sys.exit(3)
        if set(Path(root).iterdir()) != before:
            sys.exit(5)
        if dicoms:
            sys.exit(4)
        sys.exit(0)
        """
    )
    completed = subprocess.run(
        [
            sys.executable,
            "-c",
            script,
            str(ROOT),
            str(bomb_path),
            str(ADDRESS_HEADROOM),
            str(PEAK_RESIDENT_SLACK),
        ],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        check=False,
    )
    assert completed.returncode == 0, (
        f"deflated dataset was expanded without a bound (status {completed.returncode})\n"
        f"{completed.stdout}\n{completed.stderr}"
    )
