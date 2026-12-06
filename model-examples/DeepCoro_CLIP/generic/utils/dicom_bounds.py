"""Limits checked before an angiogram is expanded in memory.

pydicom reserves its whole output buffer from Rows, Columns, Number of Frames, Samples per Pixel
and Bits Allocated before it decodes a compressed frame, and it inflates a deflated dataset in
full while reading it, so a few bytes of input can declare gigabytes. Inputs outside these limits
are refused without being expanded.
"""

from __future__ import annotations

from io import BytesIO

import pydicom
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.uid import DeflatedExplicitVRLittleEndian

MAX_ROWS = 2048
MAX_COLUMNS = 2048
# Long cines are normal: MHI runs reach 327 frames of 512x512, and 1024x1024 runs of that length
# (327 MiB at 8 bits) must also fit.
MAX_FRAMES = 2048
MAX_DECODED_BYTES = 1024 * 1024 * 1024
_BYTES_PER_SAMPLE = {8: 1, 16: 2}
_SAMPLES_PER_PIXEL = (1, 3)


def read_dicom(data: bytes) -> pydicom.Dataset:
    """Read a Part 10 DICOM from ``data``, refusing a deflated dataset."""
    fp = BytesIO(data)
    read_preamble(fp, False)
    if _read_file_meta_info(fp).get("TransferSyntaxUID") == DeflatedExplicitVRLittleEndian:
        raise ValueError("Deflated Explicit VR Little Endian datasets are not accepted")
    fp.seek(0)
    return pydicom.dcmread(fp)


def within_decode_bounds(dicom: pydicom.Dataset) -> bool:
    """Return ``True`` if decoding the pixel data of ``dicom`` stays within the limits above."""
    if "PixelData" not in dicom or "FloatPixelData" in dicom or "DoubleFloatPixelData" in dicom:
        return False
    try:
        rows = int(dicom.Rows)
        columns = int(dicom.Columns)
        # pydicom decodes a missing, empty or zero Number of Frames as one frame.
        frames = int(dicom.get("NumberOfFrames") or 1)
        samples = int(dicom.SamplesPerPixel)
        bytes_per_sample = _BYTES_PER_SAMPLE[int(dicom.BitsAllocated)]
    except (AttributeError, KeyError, TypeError, ValueError):
        return False
    if not (0 < rows <= MAX_ROWS and 0 < columns <= MAX_COLUMNS and 0 < frames <= MAX_FRAMES):
        return False
    if samples not in _SAMPLES_PER_PIXEL:
        return False
    return rows * columns * frames * samples * bytes_per_sample <= MAX_DECODED_BYTES


def release_decoded_pixels(dicom: pydicom.Dataset) -> None:
    """Drop the array pydicom caches on ``dicom``, so only one decoded run is held at a time."""
    dicom.pixel_array_options()
