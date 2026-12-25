# main.py
import asyncio
import json
import os
import signal
from datetime import datetime, timezone

from fastapi import FastAPI, Request
from fastapi.exceptions import RequestValidationError
from fastapi.staticfiles import StaticFiles
from logic import CustomPredictionService
from utils.resource_config import create_inference_semaphore, load_model_info, model_info_payload
from utils.model_lifecycle import (
    ModelLifecycle,
    install_model_lifecycle_routes,
    records_model_activity,
)
from utils.private_log import error_kind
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
