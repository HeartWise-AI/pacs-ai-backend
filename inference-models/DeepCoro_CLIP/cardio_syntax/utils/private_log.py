"""What this container writes to its log and to an error answer: counts and technical facts, never a DICOM value, a UID, a file
name or a part of the request.

An exception is logged with `error_kind` and answered with the name of its type, never with its text: pydicom, numpy, `KeyError`
and `OSError` quote the value or the path they failed on. api-pacs writes the body of an error answer to its own log.
"""
from __future__ import annotations

import functools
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


def without_error_text(function):
    """`function`, whose errors are logged by type and place and raised again without their text. For load_model and stop_model:
    utils/model_lifecycle.py keeps the text of an error and returns it in its answers."""
    @functools.wraps(function)
    def call(*args, **kwargs):
        try:
            return function(*args, **kwargs)
        except Exception as e:
            kind, name = error_kind(e), type(e).__name__
        print(f"{function.__name__} failed: {kind}")
        raise RuntimeError(name)  # outside `except`: the first error is not attached to this one
    return call
