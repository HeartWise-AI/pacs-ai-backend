"""What a model container writes to its log and to an error answer: counts and technical facts, never a DICOM value, a UID, a file
name or a part of the request. api-pacs writes the body of an error answer to its own log.

Importing this module covers the whole process; `install_private_errors(app)` covers the answers. The text of an error or of a
warning is never kept, because pydicom, the pixel decoders, numpy, `KeyError` and `OSError` quote the value or the path they failed on:

- an exception is logged with `error_kind`, its type and place, and answered with the name of its type;
- a warning, of any module and with any stacklevel, is printed with its category and place; those of pydicom are not printed;
- a log record keeps its text only when it comes from the code of the model or from uvicorn, and no record keeps a traceback. The
  access log of uvicorn keeps the path without its query string (nginx.conf does the same);
- an exception nothing caught, in the process, a thread or a finalizer, is printed with its type and place.

The source is inference-model-template/utils/private_log.py. A model image is built from its own folder, so each model that uses it
has the same file (scripts/tests/test_private_log_copies.py). Tests: inference-models/tests/private_log_suite.py.
"""
from __future__ import annotations

import functools
import logging
import os
import sys
import threading
import traceback
import warnings

import pydicom  # noqa: F401  (first, so that its own logger set-up does not undo the lines below)

_MODEL = os.path.dirname(os.path.dirname(os.path.abspath(__file__))) + os.sep
_UVICORN = ("uvicorn", "uvicorn.error", "uvicorn.asgi")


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


# -- warnings ---------------------------------------------------------------------------------------------------------------------

def _show_warning(message, category, filename, lineno, file=None, line=None) -> None:
    print(f"Warning: {category.__name__} ({os.path.basename(filename)}:{lineno})", file=file or sys.stderr)


warnings.showwarning = _show_warning
warnings.filterwarnings("ignore", module=r"pydicom(\.|$)")  # one per malformed element: too many to be useful
logging.getLogger("pydicom").setLevel(logging.CRITICAL + 1)


# -- log records ------------------------------------------------------------------------------------------------------------------

def _private_record(make):
    """`make` (the record factory of logging), whose records hold no text of another library and no traceback. At the factory, so that
    no logger, level, handler or later logging configuration goes around it."""
    def record(*args, **kwargs):
        r = make(*args, **kwargs)
        kind = error_kind(r.exc_info[1]) if isinstance(r.exc_info, tuple) and r.exc_info[1] is not None else None
        r.exc_info = r.exc_text = r.stack_info = None
        if r.name == "uvicorn.access" and isinstance(r.args, tuple) and len(r.args) == 5:
            client, method, path, version, status = r.args
            r.args = (client, method, str(path).split("?")[0], version, status)
            return r
        text = None
        if r.name in _UVICORN or r.pathname.startswith(_MODEL):
            try:
                text = r.getMessage().rstrip()
            except Exception:  # arguments that do not fit the message
                text = None
        if text is None or "Traceback (most recent call last)" in text:  # uvicorn logs a failed startup as text
            text = f"{r.name} ({r.filename}:{r.lineno}): text not logged"
        r.msg, r.args = f"{text}: {kind}" if kind else text, ()
        return r
    record.private = True
    return record


if not getattr(logging.getLogRecordFactory(), "private", False):
    logging.setLogRecordFactory(_private_record(logging.getLogRecordFactory()))
logging.raiseExceptions = False  # a record that cannot be written is otherwise printed with its arguments


# -- exceptions nothing caught ----------------------------------------------------------------------------------------------------

def _uncaught(error: BaseException | None) -> None:
    if error is not None:
        print(f"Uncaught error: {error_kind(error)}", file=sys.stderr)


sys.excepthook = lambda kind, error, trace: _uncaught(error)
threading.excepthook = lambda args: _uncaught(args.exc_value)
sys.unraisablehook = lambda args: _uncaught(args.exc_value)


# -- answers ----------------------------------------------------------------------------------------------------------------------

def install_private_errors(app) -> None:
    """The answers of `app` to a request of another shape (422 INVALID_REQUEST) and to every exception its routes, dependencies and
    middleware let through (500 PROCESSING_ERROR): a fixed message and the type of the error."""
    from fastapi.exceptions import RequestValidationError
    from utils.http_utils import HTTPResponse

    async def invalid_request(request, error):
        """The default answer repeats the values of the request."""
        kinds = sorted({str(x.get("type")) for x in error.errors()})
        return HTTPResponse(status=422, success=False, message=f"Invalid request: {', '.join(kinds)}",
                            error_code="INVALID_REQUEST").to_response()

    async def failed(request, error):
        print(f"Unhandled error: {error_kind(error)}")
        return HTTPResponse(status=500, success=False, message=f"Error processing the request: {type(error).__name__}",
                            error_code="PROCESSING_ERROR").to_response()

    app.add_exception_handler(RequestValidationError, invalid_request)
    app.add_exception_handler(Exception, failed)
