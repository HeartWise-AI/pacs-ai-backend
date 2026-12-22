# main.py
import asyncio
import json
import os

from fastapi import FastAPI, Request
from fastapi.staticfiles import StaticFiles
from logic import CustomPredictionService
from utils.resource_config import create_inference_semaphore, load_model_info, model_info_payload
from utils.diagnostic_contract import verified_preprocessing_contract
from utils.idle_watchdog import IdleWatchdog, restart_when_idle
from utils.model_lifecycle import (
    MODEL_ACTIVITY_PATHS,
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

with open(os.path.join(root_path, "models/config.json")) as f:
    config_dict = json.load(f)

config = Config(**config_dict)

model_info = load_model_info(os.path.join(root_path, "data", "model_info.json"))
served_model_info = model_info_payload(
    model_info,
    source_revision=os.getenv("PACS_AI_SOURCE_REVISION") or None,
    model_version=os.getenv("PACS_AI_MODEL_VERSION") or None,
)
with open(os.path.join(root_path, "data", "model_info.json")) as handle:
    declared_contract = json.load(handle)["preprocessingContract"]
if declared_contract.get("forwardBatchSize") != config.forward_batch_size:
    raise RuntimeError("preprocessingContract.forwardBatchSize does not match the configured forward_batch_size")
if declared_contract.get("phaseRule") != {
    "notCoronaryThreshold": config.phase_rule.not_coronary_threshold,
    "deviceThresholdContrast": config.phase_rule.device_threshold_contrast,
    "deviceThresholdNoContrast": config.phase_rule.device_threshold_no_contrast,
}:
    raise RuntimeError("preprocessingContract.phaseRule does not match the configured phase_rule")
served_model_info["preprocessingContract"] = verified_preprocessing_contract(
    root_path, declared_contract, config.model_path, config.class_mapping,
    os.getenv("PACS_AI_SOURCE_REVISION"),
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

idle_watchdog = IdleWatchdog(model_info.resources.idleTimeoutSeconds)


@app.on_event("startup")
async def startup_event():
    app.state.inactivity_task = asyncio.create_task(check_inactivity())  # the event loop keeps only a weak reference


async def check_inactivity():
    await restart_when_idle(idle_watchdog, model_lifecycle)


RESTARTING_PATHS = MODEL_ACTIVITY_PATHS | {"/inference/model/runtime"}  # an unload is still answered


def refused_while_restarting(request: Request):
    if not (idle_watchdog.restarting and request.url.path in RESTARTING_PATHS):
        return None
    return HTTPResponse(
        status=503,
        success=False,
        message="The inference process is restarting",
        error_code="MODEL_RESTARTING",
    ).to_response()


@app.middleware("http")
async def track_model_requests(request: Request, call_next):
    refused = refused_while_restarting(request)
    if refused is not None:
        return refused
    if records_model_activity(request.url.path):
        with idle_watchdog.request():
            return await call_next(request)
    response = await call_next(request)
    # A runtime request that entered just before the unload would otherwise report UNLOADED.
    return refused_while_restarting(request) or response


@app.post("/inference/predict")
async def predict(request: PredictRequest):
    if not any((request.seriesInstanceImages or {}).values()):
        return HTTPResponse(
            status=400,
            success=False,
            message="Classifier requires at least one video",
            error_code="INVALID_REQUEST",
        ).to_response()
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
