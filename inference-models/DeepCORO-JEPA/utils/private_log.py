"""What a model container writes to its log and to an error answer: counts and technical facts, never a DICOM value, a UID, a file
name or a part of the request. api-pacs writes the body of an error answer to its own log.

Importing this module covers the whole process; main.py imports it before any library. `install_private_errors(app)` covers the
answers. The text of an error or of a warning is never kept, because pydicom, the pixel decoders, numpy, `KeyError` and `OSError`
quote the value or the path they failed on:

- an exception is logged with `error_kind`, its type and place, and answered with the name of its type;
- a warning, of any module and with any stacklevel, is printed with its category and place; those of pydicom are not printed;
- a log record is written without its text, its arguments and its traceback, whoever made it and wherever it says it comes from. Only
  the constant messages of uvicorn in _UVICORN_MESSAGES are kept. The code of a model writes with `print`;
- the access log of uvicorn has the method, the path when it is one of the routes, and the status. nginx.conf keeps none;
- an exception nothing caught, in the process, a thread or a finalizer, is printed with its type and place;
- OpenCV and FFmpeg, which name the file they cannot open on stderr, are silenced. Another C library that writes to stderr itself is
  not covered: Python cannot see it.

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

os.environ["OPENCV_LOG_LEVEL"] = "SILENT"  # both are read when cv2 is imported
os.environ["OPENCV_FFMPEG_LOGLEVEL"] = "-8"  # quiet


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
logging.getLogger("pydicom").disabled = True  # pydicom sets the level itself when it is imported


# -- log records ------------------------------------------------------------------------------------------------------------------

# what is kept, word for word, of the logger "uvicorn.error"
_UVICORN_MESSAGES = frozenset({
    "Waiting for application startup.", "Application startup complete.", "Application startup failed. Exiting.",
    "Waiting for application shutdown.", "Application shutdown complete.", "Application shutdown failed. Exiting.",
    "Shutting down", "Finished server process", "Exception in ASGI application", "Exception in 'lifespan' protocol",
    "Invalid HTTP request received.", "Unsupported upgrade request.", "ASGI callable returned without starting response.",
    "ASGI callable returned without completing response."})
_METHODS = frozenset({"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"})
_routers: list = []  # of the app, given by install_private_errors


def _private_access(args) -> tuple | None:
    """The arguments of a line of uvicorn's access log (client, method, path, HTTP version, status), each from a closed list; None for
    another record. The client is left out: it is what the caller put in X-Forwarded-For."""
    if not (isinstance(args, tuple) and len(args) == 5 and type(args[4]) is int):
        return None
    _, method, path, version, status = args
    path = str(path).split("?")[0]
    known = any(getattr(r, "path", None) == path and "{" not in path for router in _routers for r in router.routes)
    return ("client", method if method in _METHODS else "(other method)", path if known else "(other path)",
            version if version in ("1.0", "1.1", "2") else "?", status)


def _record_error(r: logging.LogRecord) -> BaseException | None:
    """The error a record is about: given with it, as its message, or being handled where it is written (uvicorn logs a failed startup
    as a text)."""
    given = r.exc_info[1] if isinstance(r.exc_info, tuple) else None
    if given is None and isinstance(r.msg, BaseException):
        given = r.msg
    return sys.exc_info()[1] if given is None and r.levelno >= logging.ERROR else given


def _private_record(make):
    """`make` (the record factory of logging), whose records hold a text only from the closed lists above. At the factory, so that no
    logger, level, handler or later logging configuration goes around it."""
    def record(*args, **kwargs):
        r = make(*args, **kwargs)
        error = _record_error(r)
        r.exc_info = r.exc_text = r.stack_info = None
        access = _private_access(r.args) if r.name == "uvicorn.access" else None
        if access:
            r.msg, r.args = '%s - "%s %s HTTP/%s" %d', access
            return r
        text = r.msg.rstrip() if r.name == "uvicorn.error" and isinstance(r.msg, str) and not r.args else None
        if text not in _UVICORN_MESSAGES:
            logger = r.name if r.name in sys.modules or r.name in ("root", "uvicorn.error") else "a logger"
            text = f"{logger} ({r.filename}:{r.lineno}): text not logged"
        r.msg, r.args = f"{text}: {error_kind(error)}" if error is not None else text, ()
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

    _routers[:] = [app.router]  # its routes are added after this call
    app.add_exception_handler(RequestValidationError, invalid_request)
    app.add_exception_handler(Exception, failed)
