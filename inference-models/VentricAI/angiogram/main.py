# main.py
import asyncio
import base64
import json
import os
import signal
from datetime import datetime, timezone

from fastapi import FastAPI, Request
from fastapi.staticfiles import StaticFiles
from logic import CustomPredictionService
from report_input import ResultError
from starlette.concurrency import run_in_threadpool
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


@app.post("/inference/predict")
async def predict(request: PredictRequest):
    async with model_lifecycle.inference():
        try:
            PredictionService.load_model(config)
        except Exception as e:
            return HTTPResponse(
                status=500, success=False, message=str(e), error_code="MODEL_ERROR"
            ).to_response()

        success, response = await PredictionService.predict(request)
        if not success:
            return response

        output_mode = request.outputMode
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


RENDER_REPORT_MAX_BYTES = 64 * 1024  # a stored result of this model (3 outcomes, its inputs) is about 2 KB
RENDER_REPORT_DRAIN_BYTES = 64 * 1024 * 1024


def _reject_constant(name: str):
    raise ValueError(f"{name} is not valid JSON")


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


def _render_stored_result(payload) -> str:
    if not isinstance(payload, dict) or set(payload) != {"result"}:
        raise ResultError('body must be {"result": <the data object of a JSON-mode prediction>}')
    return CustomPredictionService.report_html(payload["result"])


@app.post("/inference/render-report")
async def render_report(request: Request):
    """HTML report of a stored JSON-mode result. CPU only: no model load, no forward pass, no GPU, and it does not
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
        html = await run_in_threadpool(_render_stored_result, payload)
    except ResultError as e:
        return HTTPResponse(status=422, success=False, error_code="INVALID_RESULT",
                            message=f"Cannot render this result: {e}").to_response()
    except Exception as e:  # a shape the checks let through but the renderer cannot draw
        print(f"render-report failed: {e!r}")
        return HTTPResponse(status=422, success=False, error_code="INVALID_RESULT",
                            message=f"Cannot render this result: {type(e).__name__}").to_response()
    return HTTPResponse(
        status=200,
        success=True,
        message="Report rendered",
        data={"htmlBase64": base64.b64encode(html.encode("utf-8")).decode("ascii"),
              "modelVersion": served_model_info["version"]},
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


DERIVE_INPUTS_MAX_BYTES = 8_000_000


def _derive_inputs(payload) -> dict:
    """The angiogram AI form values computed from upstream results, for the pre-inference form preview."""
    import logic
    if not isinstance(payload, dict) or set(payload) != {"upstreamResults"}:
        raise ValueError('body must be {"upstreamResults": {role: {modelId, modelVersion, jobId, completedAt, result}}}')
    ai = logic.upstream_inputs(payload)
    fields = {}
    for name in logic.form_fields():
        role = logic.field_source(name, ai)
        if role is None:
            continue
        vals = {c: ai["values"].get(c) for c in logic.columns(name)}
        vals = {c: (None if v is None or v != v else round(v, 6)) for c, v in vals.items()}
        first = next((v for v in vals.values() if v is not None), None)
        shown = {lang: logic.CustomPredictionService.derived_text(name, ai, fr=lang == "fr") for lang in ("en", "fr")}
        fields[name] = {"value": first, "columns": vals, "source": role,
                        "sameForAllModels": len(set(vals.values())) == 1,
                        "display": shown if shown["en"] is not None else None}
    return {"fields": fields, "sources": ai["sources"], "warnings": ai["warnings"], "counts": ai["counts"]}


@app.post("/inference/derive-inputs")
async def derive_inputs(request: Request):
    """Preview of the angiogram AI values a prediction would use, from upstream results api-pacs passes in. CPU only:
    no model load and no model activity."""
    if (model_info.model_extra or {}).get("upstreamInputs") is None:
        return HTTPResponse(status=404, success=False, error_code="NOT_SUPPORTED",
                            message="This model reads no upstream results").to_response()
    body = await _bounded_body(request, DERIVE_INPUTS_MAX_BYTES)
    if body is None:
        return HTTPResponse(status=413, success=False, error_code="PAYLOAD_TOO_LARGE",
                            message=f"Body larger than {DERIVE_INPUTS_MAX_BYTES} bytes").to_response()
    try:
        payload = json.loads(body, parse_constant=_reject_constant)
        data = await run_in_threadpool(_derive_inputs, payload)
    except (ValueError, RecursionError) as e:
        return HTTPResponse(status=422, success=False, error_code="INVALID_INPUT", message=str(e)[:300]).to_response()
    return HTTPResponse(status=200, success=True, message="Derived inputs", data=data).to_response()
