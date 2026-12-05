# main.py
from fastapi import FastAPI, Request
from fastapi.staticfiles import StaticFiles
import json
import os
import signal
import asyncio

from utils.http_utils import (
    Config,
    HTMLPredictionResponse, 
    OHIFPredictionResponse, 
    HTTPResponse, 
    PDFPredictionResponse, 
    PredictRequest, 
    JsonPredictionResponse, 
    WebAppPredictionResponse
)
from logic import CustomPredictionService
from utils.resource_config import create_inference_semaphore, load_model_info, model_info_payload
from utils.idle_watchdog import ModelActivity
from utils.model_lifecycle import (
    ModelLifecycle,
    install_model_lifecycle_routes,
    records_model_activity,
)

root_path = os.getcwd()

# Semaphore to ensure only 1 inference runs at a time (GPU can only handle one)
model_info = load_model_info(os.path.join(root_path, "data", "model_info.json"))
served_model_info = model_info_payload(
    model_info,
    source_revision=os.getenv("PACS_AI_SOURCE_REVISION") or None,
    model_version=os.getenv("PACS_AI_MODEL_VERSION") or None,
)
inference_lock = create_inference_semaphore(model_info)

with open(os.path.join(root_path, 'config.json'), 'r') as f:
    config_dict = json.load(f)

config = Config(**config_dict)

app = FastAPI(
    title="PACS.AI Inference Model API",
    description="API Documentation of PACS.AI Model Inference",
    version="1.0.0",
    docs_url=None,  # Disable default docs
    redoc_url=None  # Disable default redoc
)

PredictionService = CustomPredictionService()

# Mount static files for documentation
app.mount("/docs", StaticFiles(directory=os.path.join(root_path, "docs"), html=True), name="docs")
model_lifecycle = ModelLifecycle(PredictionService, config, inference_lock)
install_model_lifecycle_routes(app, model_lifecycle)

model_activity = ModelActivity()

@app.on_event("startup")
async def startup_event():
    asyncio.create_task(check_inactivity())

async def check_inactivity():
    idle_timeout = model_info.resources.idleTimeoutSeconds
    while True:
        await asyncio.sleep(1)  # Async sleep
        # Counted from the end of the last model request, never while one is running.
        if model_activity.idle_restart_due(idle_timeout):
            if PredictionService.is_initialized: # Only reset server if models are loaded
                print(f"No model request for {idle_timeout} s. Restarting server...")
                PredictionService.stop_model()
                os.kill(os.getpid(), signal.SIGTERM)
            else:
                model_activity.touch()

@app.middleware("http")
async def update_last_request_time(request: Request, call_next):
    if records_model_activity(request.url.path):
        model_activity.started()
        try:
            return await call_next(request)
        finally:
            model_activity.finished()
    return await call_next(request)

@app.post("/inference/predict")
async def predict(request: PredictRequest):
    # Acquire lock to ensure only one inference at a time
    async with model_lifecycle.inference():
        try:
            PredictionService.load_model(config)
        except Exception as e:
            return HTTPResponse(
                status=500,
                success=False,
                message=str(e),
                error_code="MODEL_ERROR"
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
                data=JsonPredictionResponse(**response)
            ).to_response()

        elif output_mode == "OHIF_ANNOTATIONS":
            return HTTPResponse(
                status=200,
                success=True,
                message="Prediction successful",
                data=OHIFPredictionResponse(**response)
            ).to_response()

        elif output_mode == "HTML":
            return HTTPResponse(
                status=200,
                success=True,
                message="Prediction successful",
                data=HTMLPredictionResponse(**response)
            ).to_response()

        elif output_mode == "WEB_APP":
            return HTTPResponse(
                status=200,
                success=True,
                message="Prediction successful",
                data=WebAppPredictionResponse(**response)
            ).to_response()

        elif output_mode == "PDF":
            return HTTPResponse(
                status=200,
                success=True,
                message="Prediction successful",
                data=PDFPredictionResponse(**response)
            ).to_response()

        else:
            return HTTPResponse(
                status=400,
                success=False,
                message="Unsupported output mode",
                error_code="UNSUPPORTED_OUTPUT_MODE"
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
        
        with open(os.path.join(data_path, "model_facts.json"), "r") as f:
            model_facts = json.load(f)
            
        return HTTPResponse(
            status=200,
            success=True,
            message="Model facts retrieved successfully",
            data=model_facts
        ).to_response()
    
    except Exception as e:
        return HTTPResponse(
            status=500,
            success=False,
            message="Failed to read model facts",
            error_code="MODEL_ERROR"
        ).to_response()

if __name__ == "__main__":
    import uvicorn
    uvicorn.run("main:app", host="0.0.0.0", port=8000, reload=True)