"""What this container writes to its log: counts and technical facts, never a DICOM value, a UID or a request body.

Print an exception with `error_kind`, not with its text: pydicom, numpy and `KeyError` quote the value they failed on.
"""
from __future__ import annotations

import logging
import os
import traceback
import warnings

import pydicom  # noqa: F401  (first, so that its own logger set-up does not undo the lines below)

# pydicom repeats the value of a malformed element in its warnings, which Python prints on stderr
warnings.filterwarnings("ignore", module=r"pydicom(\.|$)")
logging.getLogger("pydicom").setLevel(logging.CRITICAL + 1)


def error_kind(error: BaseException) -> str:
    """The type of an exception and where it was raised, "ValueError (dicom_pixels.py:93)", without its text."""
    frames = traceback.extract_tb(error.__traceback__)
    return type(error).__name__ + (f" ({os.path.basename(frames[-1].filename)}:{frames[-1].lineno})" if frames else "")
