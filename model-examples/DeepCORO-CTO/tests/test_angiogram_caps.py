"""Normal long angiogram cines must fit the pixel caps; deflated data and absurd frame counts must not.

MHI runs reach 327 frames of 512x512 at 8 bits. A 256-frame cap refused them and failed the whole
study, because check_pixel_geometry raises out of _decode_dicoms.
"""

import base64
import sys
from io import BytesIO
from pathlib import Path

import pytest
from pydicom.dataset import Dataset, FileMetaDataset
from pydicom.uid import DeflatedExplicitVRLittleEndian, ExplicitVRLittleEndian, generate_uid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import logic  # noqa: E402
from utils.http_utils import PredictRequest  # noqa: E402

XA_SOP = "1.2.840.10008.5.1.4.1.1.12.1"


def _header(rows: int, columns: int, frames: int, bits: int = 8) -> Dataset:
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.TransferSyntaxUID = ExplicitVRLittleEndian
    ds.Rows, ds.Columns, ds.NumberOfFrames = rows, columns, frames
    ds.SamplesPerPixel = 1
    ds.BitsAllocated = ds.BitsStored = bits
    ds.HighBit = bits - 1
    ds.PixelRepresentation = 0
    ds.PhotometricInterpretation = "MONOCHROME2"
    return ds


@pytest.mark.parametrize(
    ("rows", "columns", "frames"),
    [
        pytest.param(512, 512, 327, id="512-square-327-frames"),
        pytest.param(1024, 1024, 327, id="1024-square-327-frames"),
    ],
)
def test_long_8bit_cine_is_accepted(rows, columns, frames):
    logic.check_pixel_geometry(_header(rows, columns, frames))


def test_2049_frames_are_refused():
    with pytest.raises(logic.PixelDataRefused):
        logic.check_pixel_geometry(_header(128, 128, 2049))


def test_deflated_dataset_is_refused():
    ds = Dataset()
    ds.file_meta = FileMetaDataset()
    ds.file_meta.TransferSyntaxUID = DeflatedExplicitVRLittleEndian
    ds.file_meta.MediaStorageSOPClassUID = ds.SOPClassUID = XA_SOP
    ds.SOPInstanceUID = ds.file_meta.MediaStorageSOPInstanceUID = generate_uid()
    ds.Modality = "XA"
    buffer = BytesIO()
    ds.save_as(buffer, enforce_file_format=True, little_endian=True, implicit_vr=False)
    request = PredictRequest(
        seriesInstanceImages={1: {1: base64.b64encode(buffer.getvalue()).decode("ascii")}},
        outputMode="JSON",
    )
    service = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    with pytest.raises(logic.PixelDataRefused):
        service._decode_dicoms(request)
