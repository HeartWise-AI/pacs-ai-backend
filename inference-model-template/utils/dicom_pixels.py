"""Shared DICOM pixel decoding and conversion of decoded pixel data to 8-bit display values.

Canonical copy: ``inference-model-template/utils/dicom_pixels.py``. Each inference container keeps an
identical copy in its own ``utils/`` directory (containers are self-contained);
``scripts/tests/test_dicom_pixels.py`` fails if a copy drifts.

Pixel data is decoded only through :func:`decode_pixel_array` / :func:`decode_pixel_frames`.
pydicom sizes its output, and RLE and JPEG decoders size their frames, from the declared
geometry before checking that the encoded bytes match it, so a tiny object can request a
buffer of many gigabytes. :func:`check_pixel_data` reads the geometry once, bounds it, checks
that every encoded frame describes exactly that geometry, and the decoders then decode the
checked buffer with the checked values; pydicom does not read the dataset again.

The models were trained on 8-bit videos. ``pixel_array`` from 10/12/16-bit DICOMs is
``uint16`` and was previously written straight to OpenCV video writers or cast with
``astype(np.uint8)``, which corrupts or wraps the values, and MONOCHROME1 (inverted
grayscale) input was not inverted. This module applies the conversion used by the
DeepCORO-SCAD training intake:

* data that is not already ``uint8`` is windowed to the clip-level 0.5-99.5 percentile range
  and scaled to ``uint8``. A positive linear Modality LUT (RescaleSlope/Intercept) does not
  change the result, so stored values are used directly;
* MONOCHROME1 data is inverted so that higher values are brighter, as in MONOCHROME2.

``uint8`` input in any other photometric interpretation (MONOCHROME2, RGB, YBR_*, PALETTE
COLOR) is returned unchanged, as the same array object, so existing 8-bit behaviour is
byte-identical. Not for CT/MR models that rely on Hounsfield units.
"""

from __future__ import annotations

import struct
from collections.abc import Iterable
from typing import Any, NamedTuple, Optional

import numpy as np

LOW_PERCENTILE = 0.5
HIGH_PERCENTILE = 99.5
_RESCALED_INTERPRETATIONS = {"MONOCHROME1", "MONOCHROME2", "RGB", None}

MAX_ROWS = 4096
MAX_COLUMNS = 4096
MAX_FRAMES = 1024
MAX_SAMPLES_PER_PIXEL = 4
MAX_DECODED_BYTES = 512 * 1024 * 1024
MAX_SERIES_DECODED_BYTES = 2 * 1024 * 1024 * 1024

_PIXEL_KEYWORDS = ("PixelData", "FloatPixelData", "DoubleFloatPixelData")
_RLE_LOSSLESS = "1.2.840.10008.1.2.5"
_JPEG_START_OF_FRAME = {0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF, 0xF7}
_JPEG_STANDALONE = {0x01, *range(0xD0, 0xD8)}


class PixelDataError(ValueError):
    """The pixel data is outside the decode limits or does not match its declared geometry."""


class CheckedPixelData(NamedTuple):
    transfer_syntax: str
    buffer: bytes
    options: dict
    decoded_bytes: int


def to_display_uint8(pixels: np.ndarray, photometric_interpretation: Optional[str] = None) -> np.ndarray:
    """Return ``pixels`` as 8-bit display values (see module docstring)."""
    interpretation = str(photometric_interpretation).strip().upper() if photometric_interpretation else None
    if pixels.dtype != np.uint8 and interpretation in _RESCALED_INTERPRETATIONS:
        values = pixels.astype(np.float32)
        low = float(np.percentile(values, LOW_PERCENTILE))
        high = float(np.percentile(values, HIGH_PERCENTILE))
        pixels = (np.clip((values - low) / max(high - low, 1e-6), 0, 1) * 255).astype(np.uint8)
    if interpretation == "MONOCHROME1" and pixels.dtype == np.uint8:
        pixels = 255 - pixels
    return pixels


def _positive_int(options: dict, name: str, maximum: int) -> int:
    try:
        value = int(options.get(name))
    except (TypeError, ValueError):
        raise PixelDataError(f"invalid {name}: {options.get(name)!r}") from None
    if not 1 <= value <= maximum:
        raise PixelDataError(f"{name} {value} is outside 1..{maximum}")
    return value


def _rle_segment_length(frame: bytes, start: int, end: int, limit: int) -> int:
    """Bytes pydicom's RLE segment decoder would produce, counting no further than ``limit``."""
    length = 0
    position = start
    while position < end and length <= limit:
        header = frame[position]
        if header > 128:
            if position + 1 < end:
                length += 257 - header
            position += 2
        elif header < 128:
            length += min(header + 1, end - position - 1)
            position += header + 2
        else:
            position += 1
    return length


def _check_rle_frame(frame: bytes, rows: int, columns: int, samples: int, bits_allocated: int) -> None:
    if bits_allocated % 8:
        raise PixelDataError(f"RLE with {bits_allocated} bits allocated")
    if len(frame) < 64:
        raise PixelDataError("RLE frame is shorter than its header")
    header = struct.unpack("<16L", frame[:64])
    segments = samples * bits_allocated // 8
    if header[0] != segments or segments > 15:
        raise PixelDataError(f"RLE header has {header[0]} segments, expected {segments}")
    offsets = [*header[1 : segments + 1], len(frame)]
    plane = rows * columns
    for start, end in zip(offsets, offsets[1:], strict=False):
        if not 64 <= start < end <= len(frame):
            raise PixelDataError("RLE segment offsets are out of order")
        # pydicom tolerates trailing padding in a decoded segment; anything shorter fails to decode.
        if not plane <= _rle_segment_length(frame, start, end, 2 * plane) <= 2 * plane:
            raise PixelDataError("RLE segment does not expand to the declared frame")


def _jpeg_geometry(frame: bytes) -> tuple[int, int, int]:
    if frame[:2] != b"\xff\xd8":
        raise PixelDataError("JPEG frame has no start-of-image marker")
    # Decoders differ on which frame header wins, so exactly one is accepted.
    geometries = []
    position = 2
    while position + 4 <= len(frame):
        if frame[position] != 0xFF:
            break
        marker = frame[position + 1]
        if marker == 0xFF:
            position += 1
            continue
        if marker in _JPEG_STANDALONE:
            position += 2
            continue
        if marker in (0xD9, 0xDA):
            break
        length = int.from_bytes(frame[position + 2 : position + 4], "big")
        if marker in _JPEG_START_OF_FRAME:
            segment = frame[position + 4 : position + 2 + length]
            if len(segment) < 6:
                break
            geometries.append(
                (int.from_bytes(segment[1:3], "big"), int.from_bytes(segment[3:5], "big"), segment[5])
            )
        position += 2 + length
    if len(geometries) != 1:
        raise PixelDataError(f"JPEG frame has {len(geometries)} frame headers")
    return geometries[0]


def _j2k_geometry(frame: bytes) -> tuple[int, int, int]:
    # DICOM carries the raw codestream, which starts with SOC followed by SIZ.
    siz = frame[4:42]
    if frame[:4] != b"\xff\x4f\xff\x51" or len(siz) < 38:
        raise PixelDataError("JPEG 2000 frame does not start with a SIZ marker")
    width, height, x_offset, y_offset = struct.unpack(">4L", siz[4:20])
    return height - y_offset, width - x_offset, int.from_bytes(siz[36:38], "big")


def check_pixel_data(dicom: Any) -> CheckedPixelData:
    """Read the pixel geometry of ``dicom`` once and refuse anything that could not be decoded within limits."""
    from pydicom.encaps import generate_frames
    from pydicom.pixels import as_pixel_options
    from pydicom.uid import (
        UID,
        JPEG2000TransferSyntaxes,
        JPEGLSTransferSyntaxes,
        JPEGTransferSyntaxes,
    )

    file_meta = getattr(dicom, "file_meta", None) or {}
    transfer_syntax = UID(str(file_meta.get("TransferSyntaxUID", "") or ""))
    if not transfer_syntax:
        raise PixelDataError("no Transfer Syntax UID")
    keywords = [keyword for keyword in _PIXEL_KEYWORDS if keyword in dicom]
    if len(keywords) != 1:
        raise PixelDataError("expected exactly one pixel data element")
    element = dicom[keywords[0]]
    buffer = element.value
    if not isinstance(buffer, (bytes, bytearray)):
        raise PixelDataError("pixel data is not loaded")
    buffer = bytes(buffer)

    options = as_pixel_options(dicom)
    rows = _positive_int(options, "rows", MAX_ROWS)
    columns = _positive_int(options, "columns", MAX_COLUMNS)
    frames = _positive_int(options, "number_of_frames", MAX_FRAMES)
    samples = _positive_int(options, "samples_per_pixel", MAX_SAMPLES_PER_PIXEL)
    bits_allocated = _positive_int(options, "bits_allocated", 64)
    item_size = 1 if bits_allocated <= 8 else 2 if bits_allocated <= 16 else 4 if bits_allocated <= 32 else 8
    decoded_bytes = rows * columns * frames * samples * item_size
    if decoded_bytes > MAX_DECODED_BYTES:
        raise PixelDataError(f"{decoded_bytes} decoded bytes exceed {MAX_DECODED_BYTES}")
    extended_offsets = options.get("extended_offsets")
    # pydicom ignores a mismatched table when decoding, which would split frames differently than checked here.
    if extended_offsets and len(extended_offsets[0]) != len(extended_offsets[1]):
        raise PixelDataError("Extended Offset Table and its lengths do not match")
    options.update(
        rows=rows,
        columns=columns,
        number_of_frames=frames,
        samples_per_pixel=samples,
        bits_allocated=bits_allocated,
        pixel_keyword=keywords[0],
        pixel_vr=element.VR,
    )

    if transfer_syntax.is_encapsulated:
        if transfer_syntax == _RLE_LOSSLESS:
            codec = "rle"
        elif transfer_syntax in JPEGTransferSyntaxes or transfer_syntax in JPEGLSTransferSyntaxes:
            codec = "jpeg"
        elif transfer_syntax in JPEG2000TransferSyntaxes:
            codec = "j2k"
        else:
            raise PixelDataError(f"unsupported transfer syntax {transfer_syntax}")
        found = 0
        try:
            for frame in generate_frames(buffer, number_of_frames=frames, extended_offsets=extended_offsets):
                found += 1
                if found > frames:
                    break
                _check_encoded_frame(codec, frame, rows, columns, samples, bits_allocated)
        except PixelDataError:
            raise
        except Exception as exc:
            raise PixelDataError(f"unreadable encapsulated pixel data: {exc}") from None
        if found != frames:
            raise PixelDataError(f"pixel data holds {found} frames, Number of Frames is {frames}")

    return CheckedPixelData(str(transfer_syntax), buffer, options, decoded_bytes)


def _check_encoded_frame(codec: str, frame: bytes, rows: int, columns: int, samples: int, bits_allocated: int) -> None:
    if codec == "rle":
        _check_rle_frame(frame, rows, columns, samples, bits_allocated)
        return
    geometry = _jpeg_geometry(frame) if codec == "jpeg" else _j2k_geometry(frame)
    if geometry != (rows, columns, samples):
        raise PixelDataError(f"codestream geometry {geometry} does not match {(rows, columns, samples)}")


def check_series_pixel_data(datasets: Iterable[Any]) -> None:
    """Check every instance of a series and bound the series as a whole."""
    total = sum(check_pixel_data(dicom).decoded_bytes for dicom in datasets)
    if total > MAX_SERIES_DECODED_BYTES:
        raise PixelDataError(f"series of {total} decoded bytes exceeds {MAX_SERIES_DECODED_BYTES}")


def _decoder_arguments(checked: CheckedPixelData, decoding_plugin: str) -> dict:
    return {**checked.options, "allow_excess_frames": False, "decoding_plugin": decoding_plugin}


def decode_pixel_array(dicom: Any, decoding_plugin: str = "") -> np.ndarray:
    """Decode all frames of ``dicom`` as ``dicom.pixel_array`` would, after :func:`check_pixel_data`."""
    from pydicom.pixels import get_decoder

    checked = check_pixel_data(dicom)
    decoder = get_decoder(checked.transfer_syntax)
    return decoder.as_array(checked.buffer, **_decoder_arguments(checked, decoding_plugin))[0]


def decode_pixel_frames(dicom: Any, indices: Iterable[int], decoding_plugin: str = "") -> list[np.ndarray]:
    """Decode only the frames at ``indices``, after :func:`check_pixel_data`."""
    from pydicom.pixels import get_decoder

    checked = check_pixel_data(dicom)
    decoder = get_decoder(checked.transfer_syntax)
    arguments = _decoder_arguments(checked, decoding_plugin)
    return [frame for frame, _ in decoder.iter_array(checked.buffer, indices=list(indices), **arguments)]


def dicom_display_pixels(dicom: Any) -> np.ndarray:
    """Decode ``dicom`` with :func:`decode_pixel_array` and convert it with :func:`to_display_uint8`."""
    return to_display_uint8(decode_pixel_array(dicom), getattr(dicom, "PhotometricInterpretation", None))
