# main.py
from fastapi import FastAPI, Request
from fastapi.staticfiles import StaticFiles
import json
import os
from datetime import datetime
import signal
import asyncio
import time
import base64

from fastapi.concurrency import run_in_threadpool

from utils import echo_report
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
from utils.fast_request import parse_predict_request, read_body
from utils.resource_config import create_inference_semaphore, load_model_info, model_info_payload
from utils.model_lifecycle import (
    ModelLifecycle,
    install_model_lifecycle_routes,
    records_model_activity,
)

root_path = os.getcwd()

with open(os.path.join(root_path, 'config.json'), 'r') as f:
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
    redoc_url=None  # Disable default redoc
)

PredictionService = CustomPredictionService()

# Mount static files for documentation
app.mount("/docs", StaticFiles(directory=os.path.join(root_path, "docs"), html=True), name="docs")
model_lifecycle = ModelLifecycle(PredictionService, config, inference_lock)
install_model_lifecycle_routes(app, model_lifecycle)

last_request_time = datetime.now()

@app.on_event("startup")
async def startup_event():
    asyncio.create_task(check_inactivity())

async def check_inactivity():
    global last_request_time
    while True:
        await asyncio.sleep(1)  # Async sleep
        current_time = datetime.now()
        time_difference = (current_time - last_request_time).total_seconds()
                
        if time_difference > 600:  # 10 minutes threshold
            if PredictionService.is_initialized: # Only reset server if models are loaded
                print("No requests received for 10 minutes. Restarting server...")
                PredictionService.stop_model()
                os.kill(os.getpid(), signal.SIGTERM)
            else:
                last_request_time = datetime.now()

@app.middleware("http")
async def update_last_request_time(request: Request, call_next):
    global last_request_time
    if records_model_activity(request.url.path):
        last_request_time = datetime.now()
    response = await call_next(request)
    return response

@app.post("/inference/predict")
async def predict(http_request: Request):
    # The body is read and parsed here rather than by FastAPI: see utils/fast_request.py.
    started = time.perf_counter()
    # Memory guard: the whole study arrives base64-encoded in one body (about 1.4 x the study) and is held
    # while clips are decoded. Refuse larger studies before reading them, with an explicit reason.
    declared = http_request.headers.get("content-length")
    if declared and declared.isdigit() and int(declared) > MAX_REQUEST_BYTES:
        print(f"EchoAlign request refused: {int(declared) / 2**30:.1f} GiB > {MAX_REQUEST_BYTES / 2**30:.1f} GiB")
        from logic import skip_result
        result = skip_result("STUDY_TOO_LARGE", f"request of {int(declared) / 2**30:.1f} GiB exceeds the "
                             f"{MAX_REQUEST_BYTES / 2**30:.0f} GiB limit of this model")
        # Skipped before the body is read, so the output mode is unknown: both JSON and HTML fields are returned. An
        # SR in the body was not read either, and the report says so.
        report = PredictionService.structured_report(result, echo_report.MEASURED_NOT_READ)
        failed = None if report is not None else echo_report.not_assessed(echo_report.MODEL_ECHOALIGN, {"predictions": result})
        return HTTPResponse(status=200, success=True, message="Prediction skipped", data={
            "predictions": result, "structuredReport": report, "reportNotAssessed": failed,
            "diagnosis": PredictionService.diagnosis(result),
            "modelRecommendations": {"en": result["attribution"], "fr": result["attribution"], "presentable": False},
            "htmlBase64": base64.b64encode(PredictionService.render_html(
                result, report=report, not_assessed=failed).encode("utf-8")).decode("ascii"),
        }).to_response()
    body = await read_body(http_request)
    received = time.perf_counter()
    body_bytes = len(body)
    request = parse_predict_request(body)
    del body
    print(
        f"EchoAlign request: {body_bytes / 2**20:.0f} MiB received in {received - started:.2f}s, "
        f"parsed in {time.perf_counter() - received:.2f}s"
    )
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

MAX_REQUEST_BYTES = int(os.environ.get("ECHOALIGN_MAX_REQUEST_BYTES", str(16 * 2**30)))
RENDER_REPORT_MAX_BYTES = 4 * 1024 * 1024  # a stored result (all heads + per-clip rows) is well under 1 MB
RENDER_REPORT_DRAIN_BYTES = 64 * 1024 * 1024


class ResultError(ValueError):
    """The stored result cannot be rendered."""


def _reject_constant(name: str):
    raise ValueError(f"{name} is not valid JSON")


async def _bounded_body(request: Request, limit: int):
    """The request body, or None when it is larger than `limit` bytes (drained so nginx passes the 413 on)."""
    body, seen = bytearray(), 0
    async for chunk in request.stream():
        seen += len(chunk)
        if seen <= limit:
            body += chunk
        elif seen > RENDER_REPORT_DRAIN_BYTES:
            break
    return bytes(body) if seen <= limit else None


def _is_text(value) -> bool:
    return isinstance(value, dict) and all(
        isinstance(value.get(lang), str) and value[lang].strip() for lang in ("en", "fr"))


EARLIER_SOURCES = ("2026-12-24.1", "2026-12-25.1")


def _is_skip(value) -> bool:
    return isinstance(value, dict) and _is_text(value.get("reason")) and isinstance(value.get("code"), str)


def _is_grade(grade) -> bool:
    """The measured grade of the stenosis, under its own name."""
    rule = next(rule for rule in echo_report.load_config()["measuredRules"] if rule["metric"] == "asGrading")
    names = rule["gradeLabels"].get(grade.get("grade")) if _is_text(grade) and isinstance(grade.get("grade"), str) else None
    return bool(names) and all(grade[lang].startswith(names[lang]) for lang in names) and isinstance(grade.get("discordant"), bool)


def _is_section(section) -> bool:
    if not isinstance(section, dict) or not isinstance(section.get("id"), str) or not _is_text(section.get("title")):
        return False
    lists = [section.get(key) for key in ("measured", "ai", "notes")]
    grade, screening = section.get("measuredGrade"), section.get("asScreening")
    return (all(isinstance(items, list) for items in lists)
            and all(isinstance(row, dict) and isinstance(row.get("display"), str) for row in lists[0] + lists[1])
            and all(isinstance(row.get("flagged"), bool) and _is_text(row.get("label")) for row in lists[1])
            and all(_is_text(note) for note in lists[2])
            and (grade is None or _is_grade(grade))
            and (screening is None or isinstance(screening, dict)
                 and screening.get("grade") in (None, *echo_report.load_config()["asScreening"]["grades"])
                 and screening.get("moderateOrSevereCalled") in (None, True, False)))


def _heads_lost(predictions, report) -> bool:
    """Whether a result of 0.1.10 or earlier lacks an output that it had: every release stores the outputs of all the
    rules with its zeroShotScores, the key heads twice, and from 0.1.6 a report that names those it shows."""
    heads = predictions.get("allHeads")
    if predictions.get("skipReason") or not isinstance(heads, dict):
        return False
    had = set(predictions["keyHeads"])
    if "zeroShotScores" in predictions or "perClip" in predictions:
        had.update(rule["key"] for rule in echo_report.load_config()["aiRules"][echo_report.MODEL_ECHOALIGN])
    for section in (report or {}).get("sections") or []:
        had.update(row["key"] for row in section["ai"])
    return not had <= set(heads)


def _stored_report(result):
    """What render_html draws as stored: the structured report or, when it could not be built, what took its place.
    None for 0.1.10 and earlier (no ``conclusionSources``, no ``reportNotAssessed``), whose page is built again with
    the wording of that time."""
    report = result.get("structuredReport")
    if report is not None and not isinstance(report, dict):
        raise ResultError("result.structuredReport is damaged")
    if report is None or "conclusionSources" not in report:
        if "reportNotAssessed" not in result:
            return None
        failed = result["reportNotAssessed"]
        if (report is not None or not isinstance(failed, dict) or not _is_text(failed.get("text"))
                or not isinstance(failed.get("complete"), bool) or not isinstance(failed.get("aiFlagged"), list)
                or not all(_is_text(item) for item in failed["aiFlagged"])):
            raise ResultError("result has neither a structuredReport nor a reportNotAssessed that can be drawn")
        return {"not_assessed": failed}
    sources, conclusion = report["conclusionSources"], report.get("conclusion")
    if (report.get("schema") != echo_report.SCHEMA or not isinstance(report.get("sections"), list)
            or not isinstance(sources, dict) or not all(isinstance(sources.get(k), bool) for k in ("measured", "ai"))
            or not isinstance(conclusion, list)
            or not all(isinstance(item, dict) and _is_text(item.get("line")) for item in conclusion)
            or not (conclusion or _is_text(report.get("noAbnormalityText")))
            or not isinstance(report.get("noAbnormality"), bool) or not isinstance(report.get("hasMeasured"), bool)
            or "aiSkipped" not in report or not (report["aiSkipped"] is None or _is_skip(report["aiSkipped"]))
            or (report["noAbnormality"] and not report["sections"])
            or not all(map(_is_section, report["sections"]))
            or (report.get("incompleteText") is not None and not _is_text(report["incompleteText"]))):
        raise ResultError("result.structuredReport is damaged")
    # 0.1.11 and 0.1.12 said "no abnormality" of an AI result that the measured values overrule.
    problem = echo_report.contradiction(report, sections=report.get("thresholdsVersion") not in EARLIER_SOURCES)
    if problem:
        raise ResultError(f"result.structuredReport is damaged: {problem}")
    return {"report": report}


def _render_stored_result(payload) -> str:
    if not isinstance(payload, dict) or "result" not in payload or not set(payload) <= {"result", "measured", "sex"}:
        raise ResultError('body must be {"result": <the data object of a JSON-mode prediction>, '
                          '"measured": <optional echo-sr-measurements result>, "sex": <optional>}')
    measured = payload.get("measured")
    if measured is not None and not (isinstance(measured, dict) and measured.get("schema") == "echo-sr-measurements/1"):
        raise ResultError("measured must be an echo-sr-measurements/1 result")
    result = payload["result"]
    predictions = result.get("predictions") if isinstance(result, dict) else None
    if not isinstance(predictions, dict) or not isinstance(predictions.get("keyHeads"), dict) \
            or not isinstance(predictions.get("summary"), dict):
        raise ResultError("result.predictions with summary and keyHeads is required")
    stored = _stored_report(result)
    if stored is None:
        # A study refused for its size by 0.1.11 or 0.1.12 has no report field either. With measured values the earlier
        # wording would call them normal without a graded one.
        earlier = not (predictions.get("skipReason") and measured is not None and "structuredReport" not in result
                       or _heads_lost(predictions, result.get("structuredReport")))
        return CustomPredictionService.render_html(predictions, measured, payload.get("sex"), earlier_wording=earlier)
    if measured is None:
        # The page of the prediction: its SR values and the patient sex are only in the stored report.
        return CustomPredictionService.render_html(predictions, **stored)
    return CustomPredictionService.render_html(predictions, measured, payload.get("sex") or (stored.get("report") or {}).get("sex"))


@app.post("/inference/render-report")
async def render_report(request: Request):
    """HTML report of a stored JSON-mode result. CPU only: no model load, no
    forward pass, and it does not count as model activity."""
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
        status=200, success=True, message="Report rendered",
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