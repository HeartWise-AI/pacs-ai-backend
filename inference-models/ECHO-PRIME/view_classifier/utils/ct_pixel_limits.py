"""Refuse CT instances whose pixel data would decode beyond CT bounds.

pydicom allocates a frame from the declared Rows and Columns, and JPEG
decoders allocate from the codestream's own frame header, before either
checks that the compressed bytes expand to that size. Deflated datasets are
inflated whole inside dcmread. Everything here reads headers only, so it runs
before any of those allocations.
"""

import math
import struct
from collections.abc import Iterable
from io import BytesIO
from itertools import pairwise

import pydicom
from pydicom.dataset import Dataset
from pydicom.encaps import generate_frames
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.uid import (
    ExplicitVRBigEndian,
    ExplicitVRLittleEndian,
    ImplicitVRLittleEndian,
    JPEG2000TransferSyntaxes,
    JPEGLSTransferSyntaxes,
    JPEGTransferSyntaxes,
    RLELossless,
)

# CT is reconstructed at 512x512; 1024 leaves room for high-resolution matrices.
MAX_MATRIX = 1024
# 2048 slices of a 512x512 16-bit matrix.
MAX_DECODED_BYTES = 1 << 30
MAX_J2K_TILES = 1024

NATIVE_SYNTAXES = {ImplicitVRLittleEndian, ExplicitVRLittleEndian, ExplicitVRBigEndian}
JPEG_SYNTAXES = set(JPEGTransferSyntaxes) | set(JPEGLSTransferSyntaxes)
J2K_SYNTAXES = set(JPEG2000TransferSyntaxes)
SUPPORTED_SYNTAXES = NATIVE_SYNTAXES | JPEG_SYNTAXES | J2K_SYNTAXES | {RLELossless}

# SOF0-SOF15 (except DHT, JPG and DAC), DHP and JPEG-LS SOF55.
_JPEG_FRAME_MARKERS = (set(range(0xC0, 0xD0)) - {0xC4, 0xC8, 0xCC}) | {0xDE, 0xF7}
_JPEG_STANDALONE_MARKERS = set(range(0xD0, 0xD8)) | {0x01}


class PixelLimitError(ValueError):
    pass


def read_ct_instance(raw: bytes, force: bool = False) -> Dataset:
    """Parse a DICOM instance and refuse it if its pixel data exceeds CT bounds."""
    fp = BytesIO(raw)
    read_preamble(fp, force)
    syntax = _read_file_meta_info(fp).get("TransferSyntaxUID")
    if syntax is not None and syntax not in SUPPORTED_SYNTAXES:
        raise PixelLimitError(f"Transfer syntax {syntax} is not supported for CT pixel data")

    ds = pydicom.dcmread(BytesIO(raw), force=force)
    _check_pixel_data(ds)
    return ds


def check_decoded_size(datasets: Iterable[Dataset]) -> None:
    """Refuse a request whose instances together decode beyond the CT budget."""
    total = sum(_decoded_bytes(ds) for ds in datasets)
    if total > MAX_DECODED_BYTES:
        raise PixelLimitError(
            f"Series would decode to {total} bytes, above the {MAX_DECODED_BYTES} byte limit"
        )


def _header_int(ds: Dataset, keyword: str, default: int | None = None) -> int:
    try:
        return int(ds.get(keyword) or default)
    except (TypeError, ValueError):
        raise PixelLimitError(f"{keyword} is missing or not a single integer") from None


def _decoded_bytes(ds: Dataset) -> int:
    rows = _header_int(ds, "Rows")
    columns = _header_int(ds, "Columns")
    if not (1 <= rows <= MAX_MATRIX and 1 <= columns <= MAX_MATRIX):
        raise PixelLimitError(
            f"Rows x Columns {rows}x{columns} exceed the {MAX_MATRIX}x{MAX_MATRIX} CT matrix limit"
        )
    if _header_int(ds, "SamplesPerPixel") != 1:
        raise PixelLimitError("CT pixel data must have one sample per pixel")
    bits_allocated = _header_int(ds, "BitsAllocated")
    if bits_allocated not in (8, 16):
        raise PixelLimitError(
            f"Bits Allocated {bits_allocated} is not supported for CT pixel data"
        )
    frames = _header_int(ds, "NumberOfFrames", 1)
    if frames < 1:
        raise PixelLimitError(f"Number of Frames {frames} is invalid")
    return rows * columns * (bits_allocated // 8) * frames


def _check_pixel_data(ds: Dataset) -> None:
    syntax = ds.file_meta.get("TransferSyntaxUID")
    if syntax not in SUPPORTED_SYNTAXES:
        raise PixelLimitError(f"Transfer syntax {syntax} is not supported for CT pixel data")
    if "PixelData" not in ds:
        raise PixelLimitError("Instance has no Pixel Data")

    _decoded_bytes(ds)
    if syntax in NATIVE_SYNTAXES:
        return
    if "ExtendedOffsetTable" in ds:
        raise PixelLimitError("Extended Offset Table is not supported for CT pixel data")

    rows, columns = int(ds.Rows), int(ds.Columns)
    frames = _header_int(ds, "NumberOfFrames", 1)
    try:
        encoded_frames = list(generate_frames(ds.PixelData, number_of_frames=frames))
    except Exception as exc:
        raise PixelLimitError(f"Encapsulated Pixel Data is malformed: {exc}") from None

    for frame in encoded_frames:
        if syntax == RLELossless:
            _check_rle_frame(frame, rows * columns)
        elif syntax in J2K_SYNTAXES:
            _check_j2k_frame(frame, rows, columns)
        else:
            _check_jpeg_frame(frame, rows, columns)


def _check_rle_frame(frame: bytes, plane_bytes: int) -> None:
    # Each segment decodes to one byte plane; all-literal runs cost one extra
    # byte per 128, plus an even-length pad byte.
    limit = plane_bytes + plane_bytes // 128 + 2
    if len(frame) < 64:
        raise PixelLimitError("RLE frame is shorter than its header")
    header = struct.unpack("<16I", frame[:64])
    count = header[0]
    if not 1 <= count <= 15:
        raise PixelLimitError(f"RLE frame declares {count} segments")
    bounds = [*header[1 : count + 1], len(frame)]
    for start, end in pairwise(bounds):
        if end - start > limit:
            raise PixelLimitError("RLE segment would expand beyond the decoded Rows x Columns")


def _check_jpeg_frame(frame: bytes, rows: int, columns: int) -> None:
    if frame[:2] != b"\xff\xd8":
        raise PixelLimitError("JPEG frame does not start with an SOI marker")
    offset = 2
    frame_headers = 0
    while True:
        if offset + 2 > len(frame) or frame[offset] != 0xFF:
            raise PixelLimitError("JPEG frame header could not be read")
        marker = frame[offset + 1]
        if marker == 0xFF:
            offset += 1
            continue
        if marker in _JPEG_STANDALONE_MARKERS:
            offset += 2
            continue
        if marker == 0xDA:
            break
        if offset + 4 > len(frame):
            raise PixelLimitError("JPEG frame header could not be read")
        (length,) = struct.unpack(">H", frame[offset + 2 : offset + 4])
        if length < 2:
            raise PixelLimitError("JPEG frame header could not be read")
        if marker in _JPEG_FRAME_MARKERS:
            if offset + 10 > len(frame):
                raise PixelLimitError("JPEG frame header could not be read")
            height, width = struct.unpack(">HH", frame[offset + 5 : offset + 9])
            components = frame[offset + 9]
            if (height, width, components) != (rows, columns, 1):
                raise PixelLimitError(
                    f"JPEG frame dimensions {height}x{width} with {components} components "
                    f"do not match Rows x Columns {rows}x{columns}"
                )
            frame_headers += 1
        elif marker == 0xF8 and frame[offset + 4 : offset + 5] == b"\x04":
            raise PixelLimitError("JPEG-LS oversize image dimension marker is not supported")
        offset += 2 + length
    if frame_headers == 0:
        raise PixelLimitError("JPEG frame has no frame header before its scan")


def _check_j2k_frame(frame: bytes, rows: int, columns: int) -> None:
    if frame[:4] != b"\xff\x4f\xff\x51" or len(frame) < 42:
        raise PixelLimitError("JPEG 2000 frame does not start with SOC and SIZ markers")
    xsiz, ysiz, xosiz, yosiz, xtsiz, ytsiz, xtosiz, ytosiz = struct.unpack(">8I", frame[8:40])
    (components,) = struct.unpack(">H", frame[40:42])
    if (ysiz, xsiz, components) != (rows, columns, 1) or xosiz or yosiz or xtosiz or ytosiz:
        raise PixelLimitError(
            f"JPEG 2000 image dimensions {ysiz}x{xsiz} with {components} components "
            f"do not match Rows x Columns {rows}x{columns}"
        )
    if (
        not xtsiz
        or not ytsiz
        or math.ceil(xsiz / xtsiz) * math.ceil(ysiz / ytsiz) > MAX_J2K_TILES
    ):
        raise PixelLimitError(f"JPEG 2000 tiling exceeds {MAX_J2K_TILES} tiles")
