# main.py
import asyncio
import base64
import json
import os
import signal
from datetime import datetime, timezone

from fastapi import FastAPI, Request
from fastapi.exceptions import RequestValidationError
from fastapi.staticfiles import StaticFiles
from logic import CustomPredictionService
from report_input import ResultError, predictions_of
from starlette.concurrency import run_in_threadpool
from utils.private_log import error_kind
from utils.resource_config import create_inference_semaphore, load_model_info, model_info_payload
from utils.model_lifecycle import (
    ModelLifecycle,
    install_model_lifecycle_routes,
    records_model_activity,
)
from utils.http_utils import (
    Config,
    HTMLPredictionResponse,
    HTTPResponse,
    JsonPredictionResponse,
    OHIFPredictionResponse,
    PDFPredictionResponse,
    PredictRequest,
    WebAppPredictionResponse,
)

root_path = os.getcwd()

with open(os.path.join(root_path, "config.json")) as f:
    config_dict = json.load(f)

config = Config(**config_dict)

model_info = load_model_info(os.path.join(root_path, "data", "model_info.json"))
served_model_info = model_info_payload(
    model_info,
    source_revision=os.getenv("PACS_AI_SOURCE_REVISION") or None,
    model_version=os.getenv("PACS_AI_MODEL_VERSION") or None,
)
inference_lock = create_inference_semaphore(model_info)

app = FastAPI(
    title="PACS.AI Inference Model API",
    description="API Documentation of PACS.AI Model Inference",
    version="1.0.0",
    docs_url=None,  # Disable default docs
    redoc_url=None,  # Disable default redoc
)

PredictionService = CustomPredictionService()

# Mount static files for documentation
app.mount("/docs", StaticFiles(directory=os.path.join(root_path, "docs"), html=True), name="docs")
model_lifecycle = ModelLifecycle(PredictionService, config, inference_lock)
install_model_lifecycle_routes(app, model_lifecycle)

last_request_time = datetime.now(tz=timezone.utc)


@app.on_event("startup")
async def startup_event():
    asyncio.create_task(check_inactivity())


async def check_inactivity():
    global last_request_time
    while True:
        await asyncio.sleep(1)  # Async sleep
        current_time = datetime.now(tz=timezone.utc)
        time_difference = (current_time - last_request_time).total_seconds()

        if time_difference > 600:  # 10 minutes threshold
            if PredictionService.is_initialized:  # Only reset server if models are loaded
                print("No requests received for 10 minutes. Restarting server...")
                PredictionService.stop_model()
                os.kill(os.getpid(), signal.SIGTERM)
            else:
                last_request_time = datetime.now(tz=timezone.utc)


@app.middleware("http")
async def update_last_request_time(request: Request, call_next):
    global last_request_time
    if records_model_activity(request.url.path):
        last_request_time = datetime.now(tz=timezone.utc)
    return await call_next(request)


@app.exception_handler(RequestValidationError)
async def invalid_request(request: Request, error: RequestValidationError):
    """422 with the kinds of the errors only: the default answer repeats the values of the request."""
    kinds = sorted({str(x.get("type")) for x in error.errors()})
    return HTTPResponse(status=422, success=False, message=f"Invalid request: {', '.join(kinds)}",
                        error_code="INVALID_REQUEST").to_response()


@app.post("/inference/predict")
async def predict(request: PredictRequest):
    async with model_lifecycle.inference():
        try:
            PredictionService.load_model(config)
        except Exception:  # logged by without_error_text
            return HTTPResponse(
                status=500, success=False, message="The model could not be loaded", error_code="MODEL_ERROR"
            ).to_response()

        try:
            success, response = await PredictionService.predict(request)
            return _answer(request.outputMode, response) if success else response
        except Exception as e:  # not left to uvicorn, which logs the text of an error
            print(f"Error in predict: {error_kind(e)}")
            return HTTPResponse(
                status=500, success=False, message=f"Error processing the request: {type(e).__name__}", error_code="PROCESSING_ERROR"
            ).to_response()


def _answer(output_mode: str, response: dict):
    if output_mode == "JSON":
        return HTTPResponse(
            status=200,
            success=True,
            message="Prediction successful",
            data=JsonPredictionResponse(**response),
        ).to_response()

    if output_mode == "OHIF_ANNOTATIONS":
        return HTTPResponse(
            status=200,
            success=True,
            message="Prediction successful",
            data=OHIFPredictionResponse(**response),
        ).to_response()

    if output_mode == "HTML":
        return HTTPResponse(
            status=200,
            success=True,
            message="Prediction successful",
            data=HTMLPredictionResponse(**response),
        ).to_response()

    if output_mode == "WEB_APP":
        return HTTPResponse(
            status=200,
            success=True,
            message="Prediction successful",
            data=WebAppPredictionResponse(**response),
        ).to_response()

    if output_mode == "PDF":
        return HTTPResponse(
            status=200,
            success=True,
            message="Prediction successful",
            data=PDFPredictionResponse(**response),
        ).to_response()

    return HTTPResponse(
        status=400,
        success=False,
        message="Unsupported output mode",
        error_code="UNSUPPORTED_OUTPUT_MODE",
    ).to_response()


RENDER_REPORT_MAX_BYTES = 5 * 1024 * 1024  # a result with six explanation crops is about 250 KB


def _reject_constant(name: str):
    raise ValueError(f"{name} is not valid JSON")


RENDER_REPORT_DRAIN_BYTES = 64 * 1024 * 1024


async def _bounded_body(request: Request, limit: int) -> bytes | None:
    """The request body, or None when it is larger than `limit` bytes. An oversized body is read and dropped (up to
    RENDER_REPORT_DRAIN_BYTES) so that nginx, which streams the body unbuffered, passes the 413 on instead of a 502."""
    body, seen = bytearray(), 0
    async for chunk in request.stream():
        seen += len(chunk)
        if seen <= limit:
            body += chunk
        elif seen > RENDER_REPORT_DRAIN_BYTES:
            break
    return bytes(body) if seen <= limit else None


def report_language(value: str | None) -> str | None:
    """"en" or "fr" from the `language` query parameter ("fr-CA" is "fr"); None (the default report) for anything else."""
    code = (value or "").strip().lower().replace("_", "-").split("-")[0]
    return code if code in ("en", "fr") else None


def _render_stored_result(payload, language: str | None = None) -> tuple[str, str]:
    """(HTML, report header version) of a stored result. Both follow the model version of the stored result, not
    the served one: a v13 result keeps its v13 display values and is headed "v13-cal1"."""
    if not isinstance(payload, dict) or set(payload) != {"result"}:
        raise ResultError('body must be {"result": <the data object of a JSON-mode prediction>}')
    preds = predictions_of(payload["result"])
    return CustomPredictionService.report_html(preds, language), CustomPredictionService.report_model_version(preds)


@app.post("/inference/render-report")
async def render_report(request: Request, language: str | None = None):
    """HTML report of a stored JSON-mode result, in the `language` asked for (en, fr), else in English and French. CPU only: no model load, no forward pass, no GPU, and it does not
    count as model activity (the idle timer and the inference semaphore are left alone)."""
    body = await _bounded_body(request, RENDER_REPORT_MAX_BYTES)
    if body is None:
        return HTTPResponse(status=413, success=False, error_code="PAYLOAD_TOO_LARGE",
                            message=f"Body larger than {RENDER_REPORT_MAX_BYTES} bytes").to_response()
    try:
        payload = json.loads(body, parse_constant=_reject_constant)
    except (ValueError, RecursionError) as e:
        return HTTPResponse(status=422, success=False, error_code="INVALID_RESULT",
                            message=f"Body is not valid JSON: {type(e).__name__}").to_response()
    try:
        html, report_version = await run_in_threadpool(_render_stored_result, payload, report_language(language))
    except ResultError as e:
        return HTTPResponse(status=422, success=False, error_code="INVALID_RESULT",
                            message=f"Cannot render this result: {e}").to_response()
    except Exception as e:  # a shape the checks let through but the renderer cannot draw
        print(f"render-report failed: {error_kind(e)}")
        return HTTPResponse(status=422, success=False, error_code="INVALID_RESULT",
                            message=f"Cannot render this result: {type(e).__name__}").to_response()
    return HTTPResponse(
        status=200,
        success=True,
        message="Report rendered",
        data={"htmlBase64": base64.b64encode(html.encode("utf-8")).decode("ascii"),
              "modelVersion": served_model_info["version"],
              "reportModelVersion": report_version},
    ).to_response()


@app.get("/inference/model-info")
async def get_model_info():
    try:
        return HTTPResponse(
            status=200,
            success=True,
            message="Model info retrieved successfully",
            data=served_model_info,
        ).to_response()

    except Exception:
        return HTTPResponse(
            status=500,
            success=False,
            message="Failed to read model info",
            error_code="MODEL_ERROR",
        ).to_response()


@app.get("/inference/model-facts")
async def get_model_facts():
    try:
        data_path = os.path.join(root_path, "data")

        with open(os.path.join(data_path, "model_facts.json")) as f:
            model_facts = json.load(f)

        return HTTPResponse(
            status=200,
            success=True,
            message="Model facts retrieved successfully",
            data=model_facts,
        ).to_response()

    except Exception:
        return HTTPResponse(
            status=500,
            success=False,
            message="Failed to read model facts",
            error_code="MODEL_ERROR",
        ).to_response()


if __name__ == "__main__":
    import uvicorn

    uvicorn.run("main:app", host="0.0.0.0", port=8000, reload=True)
