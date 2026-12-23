"""Runs one model's own predict and render-report endpoints in this process, without weights, GPU or torch.

test_report_chain.py starts it once per model (every model has a module called `logic`):

    python report_chain_worker.py inference-models/<Model>

Libraries that are not installed (torch, cv2, ...) are replaced by placeholders: only the weights, the DICOM
decoding and the forward pass are skipped. The code that writes the JSON result and the code that reads it back
are the model's own. Prints one JSON object.
"""

from __future__ import annotations

import asyncio
import copy
import importlib.abc
import importlib.machinery
import importlib.util
import json
import os
import sys
import traceback
import types
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import report_chain  # noqa: E402

PLACEHOLDERS = frozenset({
    "PIL", "cv2", "huggingface_hub", "joblib", "matplotlib", "pandas", "safetensors", "scipy", "sklearn",
    "tabpfn", "timm", "torch", "torchvision", "transformers", "yaml",
})


class _PlaceholderType(type):
    def __getattr__(cls, name):
        if name.startswith("__"):
            raise AttributeError(name)
        return _placeholder(name)


class _Placeholder(metaclass=_PlaceholderType):
    """Any class, function or decorator of a library that is not installed."""

    def __init__(self, *args, **kwargs):
        pass

    def __call__(self, *args, **kwargs):
        return args[0] if args and callable(args[0]) else _Placeholder()

    def __getattr__(self, name):
        if name.startswith("__"):
            raise AttributeError(name)
        return _Placeholder()


def _placeholder(name: str) -> type:
    return _PlaceholderType(name, (_Placeholder,), {})


class _PlaceholderFinder(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    """Last on sys.meta_path: an installed library is used as it is."""

    def find_spec(self, fullname, path=None, target=None):
        if fullname.partition(".")[0] in PLACEHOLDERS:
            return importlib.machinery.ModuleSpec(fullname, self, is_package=True)
        return None

    def create_module(self, spec):
        module = types.ModuleType(spec.name)
        module.__getattr__ = lambda name: _missing(name)
        return module

    def exec_module(self, module):
        pass


def _missing(name: str) -> type:
    if name.startswith("__"):
        raise AttributeError(name)
    return _placeholder(name)


# -- replaying a prediction ------------------------------------------------------------------------------------
#
# Each function makes the model's predict endpoint answer for the prediction behind `example` and returns the
# request metadata. `None` for the example stands for a study without usable input.


def _answers(**methods):
    import logic
    for name, method in methods.items():
        if not hasattr(logic.CustomPredictionService, name):
            raise LookupError(f"CustomPredictionService has no {name}: update report_chain_worker.py")
        setattr(logic.CustomPredictionService, name, method)


def _clip(example, candidate):
    """DeepCORO-*, DeepRV-CLIP, CathEF-CLIP: raw head outputs -> _postprocess -> JSON."""
    import logic
    service = logic.CustomPredictionService
    if not hasattr(service, "_class_mapping"):
        service._class_mapping = json.loads(Path("models/class_mapping.json").read_text(encoding="utf-8"))
    attribution = None
    if example is not None:
        predictions = example["predictions"]
        if hasattr(service, "_stored_candidates"):
            raw = list(service()._stored_candidates(predictions))
        else:  # CathEF-CLIP
            raw = logic.representatives(logic.checked_result(example, service._class_mapping["y_true_cat"]["threshold"]))
        if candidate >= len(raw):
            return None
        attribution = predictions.get("attribution")

    def run(self, dicoms, attribution_sink=None, **kwargs):
        if attribution is not None:
            attribution_sink.append(attribution)
        return None if example is None else {}

    _answers(_decode_dicoms=lambda self, request: [], _run_inference=run,
             _postprocess=lambda self, outputs: copy.deepcopy(raw[candidate]))
    return {}


def _dinov3(example, candidate):
    import logic
    if candidate:
        return None
    if example is not None:
        heads, preds, source = logic.CustomPredictionService()._stored_inputs(example["predictions"])
        _answers(_selected_heads=lambda self, request: heads)
    _answers(_decode_dicoms=lambda self, request: [],
             _run_inference=lambda self, dicoms, heads: None if example is None else (preds, source),
             _postprocess=lambda self, outputs: outputs)
    return {}


def _jepa(example, candidate):
    if candidate:
        return None
    _answers(_predict=lambda self, request: None if example is None else copy.deepcopy(example["predictions"]))
    return {}


def _ventricai(example, candidate):
    if candidate:
        return None
    if example is None:
        return {}  # required form values are missing: "not scored"
    outcomes = {entry["id"]: entry["probability"] for entry in example["predictions"]["outcomes"]}
    _answers(probabilities=lambda self, values, ai=None: dict(outcomes))
    return dict(example["predictions"]["inputs"])


def _echoalign(example, candidate):
    import logic
    if candidate:
        return None
    predictions = (logic.skip_result("NO_VIDEO_CLIPS", "no usable transthoracic echo clips in the study")
                   if example is None else example["predictions"])
    _answers(_run_inference=lambda self, request: copy.deepcopy(predictions))
    return {}


REPLAYS = {
    "CathEF-CLIP": _clip,
    "DeepCORO-CTO": _clip,
    "DeepCORO-JEPA": _jepa,
    "DeepCORO-MACE": _clip,
    "DeepCORO-SCAD": _clip,
    "DeepCORO-SYNTAX": _clip,
    "DeepECG-CLIP-DINOv3": _dinov3,
    "DeepRV-CLIP": _clip,
    "EchoAlign": _echoalign,
    "VentricAI/angiogram": _ventricai,
    "VentricAI/clinical": _ventricai,
}


# -- requests --------------------------------------------------------------------------------------------------


def _request(app, method: str, path: str, payload=None) -> tuple[int, dict]:
    body = b"" if payload is None else json.dumps(payload).encode("utf-8")
    sent: list[dict] = []
    incoming = [{"type": "http.request", "body": body, "more_body": False}]

    async def receive():
        return incoming.pop(0) if incoming else {"type": "http.disconnect"}

    async def send(message):
        sent.append(message)

    scope = {
        "type": "http", "asgi": {"version": "3.0"}, "http_version": "1.1", "method": method, "scheme": "http",
        "path": path, "raw_path": path.encode(), "query_string": b"", "root_path": "",
        "headers": [(b"content-type", b"application/json"), (b"content-length", str(len(body)).encode())],
        "client": ("127.0.0.1", 1), "server": ("127.0.0.1", 80), "app": app, "state": {},
    }
    asyncio.run(asyncio.wait_for(app(scope, receive, send), 60))
    status = next(m["status"] for m in sent if m["type"] == "http.response.start")
    raw = b"".join(m.get("body", b"") for m in sent if m["type"] == "http.response.body")
    return status, json.loads(raw)


def run(directory: Path) -> dict:
    key = directory.resolve().relative_to(report_chain.MODEL_ROOT).as_posix()
    outcome: dict = {"model": key, "samples": {}}
    replay = REPLAYS.get(key)
    if replay is None:
        raise LookupError(f"no replay for {key}: add one to REPLAYS in scripts/tests/report_chain_worker.py")
    example = report_chain.example_result(directory)
    os.chdir(directory)  # main.py reads config.json, data/ and docs/ from the working directory
    sys.path.insert(0, str(Path.cwd()))
    sys.meta_path.append(_PlaceholderFinder())
    import main
    from logic import CustomPredictionService

    CustomPredictionService.is_initialized = True
    CustomPredictionService.load_model = lambda self, config: None

    status, info = _request(main.app, "GET", "/inference/model-info")
    outcome["modelName"] = info["data"]["modelName"]
    outcome["renderReport"] = (info["data"].get("capabilities") or {}).get("renderReport") is True

    def predict(sample):
        for candidate in range(64):
            metadata = replay(sample, candidate)
            if metadata is None:
                break
            # A new service per request, as the endpoint builds it.
            status, answer = _request(main.app, "POST", "/inference/predict", {
                "outputMode": "JSON", "seriesInstanceImages": {}, "seriesInstanceMetadata": {},
                "additionalMetadata": metadata})
            if status != 200 or answer.get("success") is not True:
                raise RuntimeError(f"predict answered HTTP {status}: {answer.get('message')}")
            yield answer["data"]

    def render(result):
        status, answer = _request(main.app, "POST", report_chain.REPORT_ENDPOINT, {"result": result})
        html = (answer.get("data") or {}).get("htmlBase64") if status == 200 else None
        return {"status": status, "message": answer.get("message"), "html": html}

    samples = {"report example": example, "predict example": report_chain.documented_prediction(directory),
               "no usable input": None}
    for name, sample in samples.items():
        if sample is None and name == "predict example":
            continue
        written = list(predict(sample))
        # Several raw outputs round to the same stored numbers; one of them wrote the sample.
        result = next((r for r in written if r == sample), written[0])
        stored = report_chain.as_stored(result, outcome["modelName"])
        outcome["samples"][name] = {
            "isWhatPredictWrites": result == sample,
            "keys": sorted(result),
            "bare": render(result),
            "chain": render(report_chain.sent_to_model(stored)),
        }
    return outcome


if __name__ == "__main__":
    real_stdout, sys.stdout = sys.stdout, sys.stderr  # the models print
    try:
        answer = run(Path(sys.argv[1]).resolve())
    except Exception as error:  # reported by the test with the model's name
        traceback.print_exc()
        answer = {"error": f"{type(error).__name__}: {error}"}
    print(json.dumps(answer), file=real_stdout)
