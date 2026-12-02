"""Refuse DICOM objects whose declared pixel data is larger than this scorer accepts.

pydicom 3.0.2 allocates the decoded array from Rows, Columns, Number of Frames,
Samples per Pixel and Bits Allocated before it checks that encapsulated (compressed)
pixel data expands to that size, so a few hundred bytes can reserve gigabytes. Call
:func:`check_declared_pixel_size` on the dataset that is about to be decoded.

DeepRV resizes every frame to 256 x 256 and reads the first 143 frames, so the
limits below are well above any XA cine run it scores.
"""

from __future__ import annotations

from typing import Any

from PIL import Image
from pydicom.uid import RLELossless

MAX_ROWS = 1024
MAX_COLUMNS = 1024
MAX_FRAMES = 512
MAX_DECODED_BYTES = 256 * 1024 * 1024

# pydicom decodes JPEG and JPEG 2000 frames with Pillow at the size in each frame's own
# header, before comparing it with Rows and Columns. Pillow refuses frames above twice this.
Image.MAX_IMAGE_PIXELS = MAX_ROWS * MAX_COLUMNS

# An RLE repeat run is two bytes and decodes to at most 128 bytes.
RLE_MAX_EXPANSION = 64


def declared_pixel_bytes(dicom: Any) -> int:
    """Return the decoded size, in bytes, that ``dicom``'s pixel attributes declare."""
    rows = int(dicom.Rows)
    columns = int(dicom.Columns)
    frames = int(getattr(dicom, "NumberOfFrames", 1) or 1)
    samples = int(getattr(dicom, "SamplesPerPixel", 1) or 1)
    bits_allocated = int(dicom.BitsAllocated)
    if min(rows, columns, frames) < 1 or not 1 <= samples <= 4 or not 1 <= bits_allocated <= 64:
        raise ValueError("DICOM pixel attributes are invalid")
    if rows > MAX_ROWS or columns > MAX_COLUMNS:
        raise ValueError(f"DICOM frame of {rows} x {columns} exceeds {MAX_ROWS} x {MAX_COLUMNS}")
    if frames > MAX_FRAMES:
        raise ValueError(f"DICOM declares {frames} frames; at most {MAX_FRAMES} are accepted")
    return rows * columns * frames * samples * -(-bits_allocated // 8)


def check_declared_pixel_size(dicom: Any) -> None:
    """Raise ``ValueError`` unless ``dicom`` can be decoded within this scorer's limits."""
    declared = declared_pixel_bytes(dicom)
    if declared > MAX_DECODED_BYTES:
        raise ValueError(f"DICOM declares {declared} bytes of pixel data; at most {MAX_DECODED_BYTES} are accepted")
    if dicom.file_meta.TransferSyntaxUID == RLELossless:
        compressed = len(dicom.PixelData)
        if declared > compressed * RLE_MAX_EXPANSION:
            raise ValueError(f"RLE pixel data of {compressed} bytes cannot decode to the declared {declared} bytes")
