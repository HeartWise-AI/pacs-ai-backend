"""Normal long angiogram cines must fit the decode bounds; deflated data and absurd frame counts must not.

MHI runs reach 327 frames of 512x512 at 8 bits. A 64 MiB cap skipped them, and any 1024x1024 run
over 64 frames, without a message to the reader.
"""

import sys
from io import BytesIO
from pathlib import Path

import numpy as np
import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.encaps import encapsulate, generate_frames
from pydicom.uid import (
    DeflatedExplicitVRLittleEndian,
    ExplicitVRLittleEndian,
    RLELossless,
    generate_uid,
)

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from utils.dicom_bounds import read_dicom, within_decode_bounds  # noqa: E402
from utils.dicom_pixels import check_pixel_data  # noqa: E402

XA_SOP = "1.2.840.10008.5.1.4.1.1.12.1"


def _base() -> Dataset:
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.MediaStorageSOPClassUID = ds.SOPClassUID = XA_SOP
    ds.SOPInstanceUID = ds.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    ds.Modality = "XA"
    ds.SamplesPerPixel = 1
    ds.PhotometricInterpretation = "MONOCHROME2"
    ds.PixelRepresentation = 0
    ds.BitsAllocated = ds.BitsStored = 8
    ds.HighBit = 7
    return ds


def _rle_cine(rows: int, columns: int, frames: int) -> Dataset:
    """An RLE cine of one repeated constant frame: real encoding, small in memory."""
    one = _base()
    one.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    one.Rows, one.Columns, one.NumberOfFrames = rows, columns, 1
    one.PixelData = np.zeros((rows, columns), dtype=np.uint8).tobytes()
    one.compress(RLELossless, encoding_plugin="pydicom")
    frame = next(generate_frames(one.PixelData, number_of_frames=1))
    ds = _base()
    ds.file_meta.TransferSyntaxUID = RLELossless
    ds.Rows, ds.Columns, ds.NumberOfFrames = rows, columns, frames
    ds.PixelData = encapsulate([frame] * frames)
    buffer = BytesIO()
    ds.save_as(buffer, enforce_file_format=True)
    return read_dicom(buffer.getvalue())


@pytest.mark.parametrize(
    ("rows", "columns", "frames"),
    [
        pytest.param(512, 512, 327, id="512-square-327-frames"),
        pytest.param(1024, 1024, 327, id="1024-square-327-frames"),
    ],
)
def test_long_8bit_cine_is_accepted(rows, columns, frames):
    cine = _rle_cine(rows, columns, frames)
    assert within_decode_bounds(cine)
    # The shared decode helper is the second gate on the same path; it must not refuse it either.
    check_pixel_data(cine)


def test_2049_frames_are_refused():
    assert not within_decode_bounds(_rle_cine(128, 128, 2049))


def test_deflated_dataset_is_refused():
    ds = _base()
    ds.file_meta.TransferSyntaxUID = DeflatedExplicitVRLittleEndian
    buffer = BytesIO()
    ds.save_as(buffer, enforce_file_format=True, little_endian=True, implicit_vr=False)
    with pytest.raises(ValueError, match="Deflated"):
        read_dicom(buffer.getvalue())
