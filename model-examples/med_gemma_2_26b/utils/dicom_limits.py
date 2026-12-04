"""Refuse DICOM instances that would decode to far more memory than a chest X-ray needs.

pydicom 3.0.2 allocates the output of ``pixel_array`` from the dataset's Rows, Columns,
SamplesPerPixel, BitsAllocated and NumberOfFrames, the JPEG decoders allocate from the
codestream's own frame header, the RLE decoder grows each segment until its input ends,
and ``dcmread`` inflates a deflated dataset in one call. None of these sizes are compared
with the bytes actually received before the allocation, so a small file can ask for
gigabytes. :func:`read_dicom` checks every one of those sizes before anything is
decoded and returns the dataset it checked.
"""

from __future__ import annotations

import struct
import zlib
from io import BytesIO
from itertools import pairwise

import pydicom
from pydicom.dataset import Dataset
from pydicom.encaps import generate_frames
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.pixels.utils import get_nr_frames
from pydicom.uid import (
    DeflatedExplicitVRLittleEndian,
    JPEG2000TransferSyntaxes,
    JPEGLSTransferSyntaxes,
    JPEGTransferSyntaxes,
    RLELossless,
)

MAX_ROWS = 8192
MAX_COLUMNS = 8192
MAX_FRAMES = 4
MAX_DECODED_BYTES = 64 * 1024 * 1024
MAX_INFLATED_BYTES = 2 * MAX_DECODED_BYTES
_INFLATE_CHUNK_BYTES = 1024 * 1024

# SOF0-SOF15 (without DHT, JPG and DAC), DHP and JPEG-LS SOF55 share one layout.
_JPEG_FRAME_MARKERS = {*range(0xC0, 0xD0)} - {0xC4, 0xC8, 0xCC} | {0xDE, 0xF7}
_JPEG_SCAN_MARKER = 0xDA
_JPEG_END_MARKER = 0xD9
_JPEG_LS_PRESET_MARKER = 0xF8
_JPEG_LS_OVERSIZE_DIMENSIONS = 4


class OversizedDicomError(ValueError):
    """The instance would decode to more memory than the caps allow."""


def read_dicom(data: bytes) -> Dataset:
    """Parse ``data`` and refuse it if its pixel data would exceed the decode caps."""
    stream = BytesIO(data)
    read_preamble(stream, False)
    if _read_file_meta_info(stream).get("TransferSyntaxUID") == DeflatedExplicitVRLittleEndian:
        _check_inflated_size(stream.read())
    dicom = pydicom.dcmread(BytesIO(data))
    check_pixel_data_size(dicom)
    return dicom


def _check_inflated_size(deflated: bytes) -> None:
    inflater = zlib.decompressobj(-zlib.MAX_WBITS)
    inflated = 0
    chunk = inflater.decompress(deflated, _INFLATE_CHUNK_BYTES)
    while chunk:
        inflated += len(chunk)
        if inflated > MAX_INFLATED_BYTES:
            raise OversizedDicomError(f"deflated dataset exceeds {MAX_INFLATED_BYTES} bytes")
        chunk = inflater.decompress(inflater.unconsumed_tail, _INFLATE_CHUNK_BYTES)


def check_pixel_data_size(dicom: Dataset) -> None:
    """Raise :class:`OversizedDicomError` if decoding the pixel data could over-allocate."""
    try:
        rows = int(dicom.Rows)
        columns = int(dicom.Columns)
        samples = int(dicom.get("SamplesPerPixel") or 1)
        bits = int(dicom.BitsAllocated)
        frames = int(get_nr_frames(dicom, warn=False))
    except (AttributeError, TypeError, ValueError) as e:
        raise OversizedDicomError(f"pixel data size is not declared: {e}") from e
    if frames < 1 or frames > MAX_FRAMES:
        raise OversizedDicomError(f"number of frames {frames} exceeds {MAX_FRAMES}")
    _check_frame_size(rows, columns, samples, bits, frames)

    transfer_syntax = dicom.file_meta.get("TransferSyntaxUID")
    if transfer_syntax is None or not transfer_syntax.is_encapsulated or "PixelData" not in dicom:
        return
    if "ExtendedOffsetTable" in dicom:
        raise OversizedDicomError("extended offset tables are not accepted")

    if transfer_syntax == RLELossless:
        check_frame = _check_rle_frame
    elif transfer_syntax in JPEGTransferSyntaxes or transfer_syntax in JPEGLSTransferSyntaxes:
        check_frame = _check_jpeg_frame
    elif transfer_syntax in JPEG2000TransferSyntaxes:
        check_frame = _check_j2k_frame
    else:
        raise OversizedDicomError(f"transfer syntax {transfer_syntax} is not accepted")

    # Same frame split as pydicom's decoder, which also decodes frames past NumberOfFrames.
    for index, frame in enumerate(generate_frames(dicom.PixelData, number_of_frames=frames)):
        if index >= frames:
            raise OversizedDicomError(f"pixel data holds more than {frames} frames")
        check_frame(frame)


def _check_frame_size(rows: int, columns: int, samples: int, bits: int, frames: int = 1) -> None:
    if rows < 1 or columns < 1 or samples < 1 or bits < 1:
        raise OversizedDicomError(
            f"invalid pixel data size {rows}x{columns}x{samples} at {bits} bits"
        )
    if rows > MAX_ROWS or columns > MAX_COLUMNS:
        raise OversizedDicomError(f"image size {rows}x{columns} exceeds {MAX_ROWS}x{MAX_COLUMNS}")
    decoded_bytes = rows * columns * samples * ((bits + 7) // 8) * frames
    if decoded_bytes > MAX_DECODED_BYTES:
        raise OversizedDicomError(
            f"decoded pixel data of {decoded_bytes} bytes exceeds {MAX_DECODED_BYTES}"
        )


def _check_rle_frame(frame: bytes) -> None:
    if len(frame) < 64:
        raise OversizedDicomError("RLE header is truncated")
    count, *offsets = struct.unpack("<16L", frame[:64])
    if count > 15:
        raise OversizedDicomError(f"RLE header lists {count} segments")
    offsets = [*offsets[:count], len(frame)]
    for start, end in pairwise(offsets):
        if _rle_segment_length(frame[start:end]) > MAX_DECODED_BYTES:
            raise OversizedDicomError(f"RLE segment expands beyond {MAX_DECODED_BYTES} bytes")


def _rle_segment_length(segment: bytes) -> int:
    """Return the length pydicom's ``_rle_decode_segment`` would produce, without decoding."""
    length = position = 0
    end = len(segment)
    while position < end and length <= MAX_DECODED_BYTES:
        header = segment[position]
        position += 1
        if header > 128:
            if position < end:
                length += 257 - header
            position += 1
        elif header < 128:
            length += min(header + 1, end - position)
            position += header + 1
    return length


def _check_jpeg_frame(frame: bytes) -> None:
    if frame[:2] != b"\xff\xd8":
        raise OversizedDicomError("JPEG frame does not start with SOI")
    position, end = 2, len(frame)
    seen_frame_header = False
    while position + 1 < end:
        if frame[position] != 0xFF:
            position = frame.find(b"\xff", position)
            if position == -1:
                break
            continue
        marker = frame[position + 1]
        if marker == 0xFF:
            position += 1
            continue
        if marker == _JPEG_END_MARKER:
            break
        if marker in (0x00, 0x01) or 0xD0 <= marker <= 0xD7:
            position += 2
            continue
        if position + 4 > end:
            break
        length = struct.unpack(">H", frame[position + 2 : position + 4])[0]
        segment = frame[position + 4 : position + 2 + length]
        if marker in _JPEG_FRAME_MARKERS:
            if len(segment) < 6:
                raise OversizedDicomError("JPEG frame header is truncated")
            precision, rows, columns, components = struct.unpack(">BHHB", segment[:6])
            _check_frame_size(rows, columns, components, precision)
            seen_frame_header = True
        elif marker == _JPEG_LS_PRESET_MARKER and segment[:1] == bytes(
            [_JPEG_LS_OVERSIZE_DIMENSIONS]
        ):
            raise OversizedDicomError("JPEG-LS oversize image dimensions are not accepted")
        position += 2 + length
        if marker == _JPEG_SCAN_MARKER:
            if not seen_frame_header:
                raise OversizedDicomError("JPEG scan starts before a frame header")
            position = _next_jpeg_marker(frame, position)
    if not seen_frame_header:
        raise OversizedDicomError("JPEG frame header is missing")


def _next_jpeg_marker(frame: bytes, position: int) -> int:
    """Skip entropy-coded data: 0xFF followed by 0x00-0x7F (stuffing) or RSTn is not a marker."""
    while (position := frame.find(b"\xff", position)) != -1 and position + 1 < len(frame):
        following = frame[position + 1]
        if following >= 0x80 and following != 0xFF and not 0xD0 <= following <= 0xD7:
            return position
        position += 1
    return len(frame)


def _check_j2k_frame(frame: bytes) -> None:
    # DICOM PS3.5 A.4.4 forbids the JP2 file header, whose boxes could hide the real SIZ.
    if frame[:4] != b"\xff\x4f\xff\x51" or len(frame) < 44:
        raise OversizedDicomError("JPEG 2000 frame does not start with SOC and SIZ")
    width, height, x_offset, y_offset = struct.unpack(">IIII", frame[8:24])
    (components,) = struct.unpack(">H", frame[40:42])
    precisions = frame[42 : 42 + 3 * components : 3]
    if len(precisions) != components:
        raise OversizedDicomError("JPEG 2000 SIZ marker is truncated")
    precision = max(((size & 0x7F) + 1 for size in precisions), default=0)
    _check_frame_size(height - y_offset, width - x_offset, components, precision)
