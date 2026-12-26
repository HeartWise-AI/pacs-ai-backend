"""Runs one model's own predict and render-report endpoints in this process, without weights, GPU or torch.

test_report_chain.py starts it once per model (every model has a module called `logic`):

    python report_chain_worker.py inference-models/<Model>

The weights, the DICOM decoding and the forward pass are replaced: a replay gives the raw network outputs behind a
documented example. All that follows is the model's own code: the postprocessing of those outputs, the JSON result,
and the report input that reads it back. torch and scipy.special are always the few functions below, so the test does
the same with and without them; other libraries that are not installed are placeholders. Prints one JSON object.
"""

from __future__ import annotations

import asyncio
import contextlib
import importlib.abc
import importlib.machinery
import importlib.util
import json
import math
import os
import sys
import traceback
import types
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import report_chain  # noqa: E402

PLACEHOLDERS = frozenset({
    "PIL", "cv2", "huggingface_hub", "joblib", "matplotlib", "pandas", "safetensors", "scipy", "sklearn",
    "tabpfn", "timm", "torch", "torchvision", "transformers", "yaml",
})
# Never the installed library, whose float32 and import order would change the replay.
REPLACED = frozenset({"scipy", "timm", "torch", "torchvision", "transformers"})


class Tensor:
    """What the postprocessing code asks of a torch tensor, in float64."""

    def __init__(self, values):
        self.values = np.asarray(values, dtype="float64")

    def detach(self):
        return self

    float = cpu = detach

    def reshape(self, *shape):
        return Tensor(self.values.reshape(*shape))

    def squeeze(self, dim=None):
        return Tensor(self.values.squeeze(dim))

    def sigmoid(self):
        return Tensor(_expit(self.values))

    def numel(self):
        return self.values.size

    def item(self):
        return self.values.item()

    def tolist(self):
        return self.values.tolist()

    @property
    def ndim(self):
        return self.values.ndim

    def __getitem__(self, index):
        return Tensor(self.values[index])

    def __iter__(self):
        return (Tensor(value) for value in self.values)

    def __float__(self):
        return self.values.item()


def _expit(x):
    return 1.0 / (1.0 + np.exp(-np.asarray(x, dtype="float64")))


def _softmax(x, axis=-1):
    e = np.exp(x - np.max(x, axis=axis, keepdims=True))
    return e / e.sum(axis=axis, keepdims=True)


def _logit(p: float) -> float:
    p = min(max(float(p), 1e-12), 1.0 - 1e-12)
    return math.log(p / (1.0 - p))


FUNCTIONS = {
    "torch": {
        "Tensor": Tensor,
        "sigmoid": Tensor.sigmoid,
        "clamp": lambda t, min=None, max=None: Tensor(np.clip(t.values, min, max)),
        "softmax": lambda t, dim=-1: Tensor(_softmax(t.values, dim)),
        "argmax": lambda t: Tensor(np.argmax(t.values)),
        "stack": lambda items: items,
    },
    "scipy.special": {"expit": _expit, "softmax": _softmax},
}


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

    def __enter__(self):
        return self

    def __exit__(self, *_exc):
        return False


def _placeholder(name: str) -> type:
    return _PlaceholderType(name, (_Placeholder,), {})


class _PlaceholderFinder(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    def __init__(self, names):
        self.names = names

    def find_spec(self, fullname, path=None, target=None):
        if fullname.partition(".")[0] in self.names:
            return importlib.machinery.ModuleSpec(fullname, self, is_package=True)
        return None

    def create_module(self, spec):
        module = types.ModuleType(spec.name)
        module.__getattr__ = lambda name: _missing(name)
        vars(module).update(FUNCTIONS.get(spec.name, {}))
        return module

    def exec_module(self, module):
        pass


def _missing(name: str) -> type:
    if name.startswith("__"):
        raise AttributeError(name)
    return _placeholder(name)


# -- replaying a prediction ------------------------------------------------------------------------------------
#
# Each function makes the network of the model give the raw outputs behind `example`, and returns the metadata of the
# request, or None when there is no such candidate. `None` for the example stands for a study without usable input.
# Replace the network, never the code after it: an echoed example passes whatever that code does.


def _answers(**methods):
    import logic
    for name, method in methods.items():
        if not hasattr(logic.CustomPredictionService, name):
            raise LookupError(f"CustomPredictionService has no {name}: update report_chain_worker.py")
        setattr(logic.CustomPredictionService, name, method)


def _head_output(value, spec) -> Tensor:
    if spec["task"] == "binary_classification":
        return Tensor([_logit(value)])
    if spec["task"] == "multiclass_classification":
        return Tensor([math.log(max(p, 1e-12)) for p in value])
    return Tensor([value])


def _clip(example, candidate):
    """DeepCORO-CTO, -MACE, -SCAD, -SYNTAX, DeepRV-CLIP, CathEF-CLIP: one tensor per head."""
    import logic
    service = logic.CustomPredictionService
    if not hasattr(service, "_class_mapping"):
        service._class_mapping = json.loads(Path("models/class_mapping.json").read_text(encoding="utf-8"))
    heads = service._class_mapping
    outputs, attribution = None, None
    if example is None:
        if candidate:
            return None
    else:
        predictions = example["predictions"]
        if hasattr(service, "_stored_candidates"):
            raw = list(service()._stored_candidates(predictions))
        else:  # CathEF-CLIP
            raw = logic.representatives(logic.checked_result(example, heads["y_true_cat"]["threshold"]))
        if candidate >= len(raw):
            return None
        # The candidate also holds values _postprocess derives; the network gives the checkpoint's heads only.
        outputs = {head: _head_output(raw[candidate][head], spec) for head, spec in heads.items()
                   if head in raw[candidate]}
        attribution = predictions.get("attribution")

    def run(self, dicoms, attribution_sink=None, **kwargs):
        if attribution is not None:
            attribution_sink.append(attribution)
        return outputs

    _answers(_decode_dicoms=lambda self, request: [], _run_inference=run)
    return {}


def _panecho(example, candidate):
    """One tensor per head, as _run_inference gives them for a study. Without an example the study has no clip."""
    import logic
    if candidate:
        return None
    _answers(_start_timer=lambda self: None, _report_timer=lambda self: None)  # they ask torch for the memory of a GPU
    if example is None:
        _answers(_extract_dicoms=lambda self, request: [])
        return {}
    mapping = json.loads(Path("models/output_class_mapping.json").read_text(encoding="utf-8"))
    predictions, binary, outputs = example["predictions"], example["binaryProbabilities"], {}
    for head, spec in mapping.items():
        name = spec["description"]
        value = binary[name] if name in binary else predictions.get(f"{name} (uncorrected)", predictions[name])
        outputs[head] = Tensor([value])
    prepare = logic.CustomPredictionService._prepare_dicoms_for_inference
    _answers(_extract_dicoms=lambda self, request: [None], _run_inference=lambda self, dicoms: outputs,
             _prepare_dicoms_for_inference=lambda self, dicoms, metadata: (
                 (dicoms, example["viewSelection"]) if dicoms else prepare(self, dicoms, metadata)))
    return {}


class _BlankVideo(_Placeholder):
    """A video of one frame, or a batch of one; the fake network does not look at it."""

    shape = (1,)

    def to(self, *args, **kwargs):
        return self

    unsqueeze = permute = contiguous = cpu = numpy = to


def _clip_generic(example, candidate):
    """The whole _run_inference runs, on one blank video; the network answers one tensor per head."""
    import logic
    import report_input
    if candidate:
        return None
    service = logic.CustomPredictionService
    heads, runs = service.read_class_mapping(), []
    if example is not None and example["predictions"]:
        config = json.loads(Path("models/config.json").read_text(encoding="utf-8"))
        config["VideoMILWrapper"]["num_videos"] = config["VideoEncoder"]["num_frames"] = 1
        service.model_config = config
        names = {suffix: prob for suffix, prob, _call, _word in report_input.FINDINGS.values()}
        outputs = {}
        for head, spec in heads.items():
            values = example["predictions"][spec["name"]]
            prob = next((prob for suffix, prob in names.items() if head.endswith(f"_{suffix}")), None)
            outputs[head] = Tensor([values["regression"] if prob is None else _logit(values[prob])])

        class Network(_Placeholder):
            def __call__(self, videos, video_mask):
                return dict(outputs)

        service.models["video_mil_wrapper"] = Network()
        torch = sys.modules["torch"]
        torch.from_numpy = lambda values: _BlankVideo()
        torch.zeros = lambda shape, **options: np.zeros(shape)
        runs = [types.SimpleNamespace(SeriesInstanceUID="1.2.3")]
        _answers(process_dicom_to_video=lambda self, dicom: np.zeros((1, 1, 1, 3)))
    _answers(_select_diagnostic_runs=lambda self, dicoms: runs)
    return {}


def _dinov3(example, candidate):
    import logic
    if candidate:
        return None
    service, answer, metadata = logic.CustomPredictionService, None, {}
    if example is not None:
        heads, stored, source = service()._stored_inputs(example["predictions"])
        service.probes = logic.discover_heads(with_weights=False)
        probes = {probe.key: probe for probe in service.probes}
        outputs = {}
        for head in dict.fromkeys(spec.head for spec in heads):
            outputs[head] = (Tensor([stored.get(output, 0.0) for output in probes[head].outputs]) if head in probes
                             else Tensor([_logit(stored[head])]))
        answer, metadata = (outputs, source), {"heads": [spec.id for spec in heads]}
    _answers(_decode_dicoms=lambda self, request: [], _run_inference=lambda self, dicoms, heads: answer)
    return metadata


def _jepa(example, candidate):
    """The whole _run_inference runs; the network answers `res`."""
    import logic
    variants = 1 if example is None else 3
    if candidate >= variants:
        return None
    service = logic.CustomPredictionService
    service.model_config = json.loads(Path("models/config.json").read_text(encoding="utf-8"))
    predictions = {"n_videos": 0, "encoder_passes": 0, "segments": {}} if example is None else example["predictions"]
    segments = predictions["segments"]
    res = {"encoder_passes": predictions["encoder_passes"],
           "severity": Tensor([v["stenosis_pct"] for v in segments.values()]),
           "binary_probability": Tensor([v["prob_significant"] for v in segments.values()])}
    values = {f"{g}_prob_significant": v["prob_threshold"] for g, v in segments.items()}
    thresholds = {"values": values}

    def per_segment(key):
        return Tensor([v[key] for v in segments.values()])

    if physiology := predictions.get("lad_physiology"):
        res["physiology"] = {k: Tensor([physiology[k]]) for k in ("ffr", "ifr")}
        for k in ("ffr", "ifr"):
            res["physiology"][f"{k}_logit"] = Tensor([_logit(physiology[f"{k}_abnormal_prob"])])
            values[f"{k}_abnormal_prob"] = physiology[f"{k}_abnormal_threshold"]
        thresholds["pressure_operating_point"] = physiology["operating_point"]
    if lesions := predictions.get("lesion_thresholds"):
        thresholds["lesion_operating_point"] = lesions["operating_point"]
        for name in sorted(lesions.keys() - {"operating_point"}):
            res[f"lesion_{name}_probability"] = per_segment(f"{name}_prob")
            values[f"{name}_prob"] = lesions[name]
    for name, p in (predictions.get("study_lesions") or {}).items():
        res[f"lesion_{name[len('study_'):-len('_prob')]}_study_logit"] = Tensor([_logit(p)])
    if dominance := predictions.get("model_dominance"):
        res["dominance_probability"] = Tensor([dominance["dominance_left_prob"]])
        values["dominance_left_prob"] = dominance["dominance_left_threshold"]
    if occluded := predictions.get("occluded_threshold"):
        res["occluded_probability"] = per_segment("occluded_prob")
        thresholds["occluded"] = occluded
    if stent := predictions.get("stent_annotation"):
        res["stent_probability"] = per_segment("stent_prob")
        thresholds["stent_annotation"] = stent["threshold"]

    service.structure = {"model_version": predictions.get("model_version", "v13")}
    service.thresholds, service.unsupported = thresholds, tuple(predictions.get("unsupported_segments") or ())
    service.models["deepcoro_jepa"] = types.SimpleNamespace(
        groups=list(segments), parameters=lambda: iter([types.SimpleNamespace(device=types.SimpleNamespace(type="cpu"))]))
    sys.modules["integrated_data"] = types.SimpleNamespace(load_video_clip=lambda path, sampling: path)
    sys.modules["integrated_study"] = types.SimpleNamespace(measured_forward=lambda model, clips, args, **options: res)
    logic.capture_pooling = lambda model: contextlib.nullcontext({})
    logic.explain_segments = lambda *args, **kwargs: []
    videos = [types.SimpleNamespace(SOPInstanceUID=f"1.2.3.{i}", StudyInstanceUID="1.2.3")
              for i in range(predictions["n_videos"])]
    _answers(_decode_dicoms=lambda self, request: videos, dicom_to_avi=staticmethod(lambda dicom, path: path))
    if candidate == 0:
        return {}
    # What study-service sends: the view of each run and the dominance, with both sides or the left side only.
    labels = ["Left Coronary", "Right Coronary" if candidate == 1 else "Left Coronary"]
    return {
        "coronaryViews": [{"sopInstanceUID": v.SOPInstanceUID, "viewLabel": labels[i % 2]} for i, v in enumerate(videos)],
        "coronaryDominance": {"call": "right", "method": "majority", "leftVotes": 0, "rightVotes": len(videos),
                              "videoCount": len(videos), "meanLeftProbability": 0.1, "source": "example"},
    }


def _ventricai(example, candidate):
    if candidate:
        return None
    if example is None:
        return {}  # required form values are missing: "not scored"
    import logic
    for entry in example["predictions"]["outcomes"]:
        row = np.array([[1.0 - entry["probability"], entry["probability"]]])
        logic.CustomPredictionService.models[entry["id"]] = types.SimpleNamespace(predict_proba=lambda _x, row=row: row)
    return dict(example["predictions"]["inputs"])


def _echoalign(example, candidate):
    """The whole _run_inference runs; each linear probe gets the coefficients that give the example's output.

    The embedding of a set of clips is a one-hot row: position 0 for the study, k + 1 for clip k alone."""
    import logic
    if candidate:
        return None
    predictions = example["predictions"] if example else {"allHeads": {}, "perClip": [], "seconds": 0.0}
    clips, heads = predictions["perClip"], predictions["allHeads"]
    per_clip = {
        "aortic_stenosis_classification": "aorticStenosisProbability",
        "transaortic_peak_velocity": "avPeakVelocity",
        "ejection_fraction": "ejectionFraction",
    }
    meta, weights, grades = {}, {}, {}
    for name, head in heads.items():
        meta[name] = {"mode": head["type"]}
        if head["type"] == "ordinal":
            names, k = list(head["probabilities"]), head["gradeIndex"]
            meta[name].update(n_classes=len(names), cuts=[-1.0] * k + [99.0] * (len(names) - 1 - k))
            grades[logic.GRADE_KEY[name]] = {"grades": names}
            rows = [list(head["probabilities"].values())]
            for clip in clips:
                severe = clip["aorticStenosisSevereProbability"]
                rows.append([1.0 - severe] + [0.0] * (len(names) - 2) + [severe]
                            if name == "aortic_stenosis_grade" else rows[0])
            coef = np.log(np.maximum(np.array(rows), 1e-12)).T
        else:
            column = [head["probability" if head["type"] == "classification" else "value"]]
            column += [clip[per_clip[name]] if name in per_clip else column[0] for clip in clips]
            if head["type"] == "classification":
                meta[name]["threshold"] = head["threshold"]
                column = [_logit(p) for p in column]
            coef = np.array(column)
        weights.update({f"{name}/mean": 0.0, f"{name}/scale": 1.0, f"{name}/coef": coef, f"{name}/intercept": 0.0})

    service = logic.CustomPredictionService
    service.meta, service.heads, service.grades = meta, weights, grades
    service.zero_shot_text = {name: (np.array([[score]]), np.array([[0.0]]), None)
                              for name, score in predictions.get("zeroShotScores", {}).items()}
    service.batch_size, service.default_selection = 4, "multiframe"
    size = len(clips) + 1

    def encode(batch):
        rows = [np.eye(size)[k + 1] for k in batch]
        return rows, rows

    service.models[logic.MODEL_KEY] = types.SimpleNamespace(
        pooler=None, encode_clips=encode,
        pca_embedding=lambda study, _level: study.row)

    class Study(list):
        """study[0] is the unit vector the zero-shot scores project on; row is the PCA embedding."""

    def pool(_pooler, g, _c, group_index):
        study = Study([np.array([1.0])])
        study.row = g[0] if len(g) < len(clips) else np.eye(size)[0]
        return [study]

    datasets = iter([types.SimpleNamespace(Modality="US", Rows=1, NumberOfFrames=clip["frames"],
                                           SeriesNumber=clip["seriesNumber"], InstanceNumber=clip["instanceNumber"])
                     for clip in clips])
    decoded = iter(range(len(clips)))
    clock = iter([0.0, predictions["seconds"]])
    logic.pool_studies = pool
    logic.is_sr_dataset = lambda ds: False
    logic.read_dicom = lambda data, stop_before_pixels: next(datasets)
    logic.load_echo = lambda path: next(decoded)
    logic.time = types.SimpleNamespace(time=lambda: next(clock))
    _answers(_iter_instances=staticmethod(
        lambda request: iter([(clip["series"], clip["instance"], b"") for clip in clips])))
    return {}


REPLAYS = {
    "CathEF-CLIP": _clip,
    "DeepCORO-CTO": _clip,
    "DeepCORO-JEPA": _jepa,
    "DeepCORO-MACE": _clip,
    "DeepCORO-SCAD": _clip,
    "DeepCORO-SYNTAX": _clip,
    "DeepCoro_CLIP/generic": _clip_generic,
    "DeepECG-CLIP-DINOv3": _dinov3,
    "DeepRV-CLIP": _clip,
    "EchoAlign": _echoalign,
    "PanEcho": _panecho,
    "VentricAI/angiogram": _ventricai,
    "VentricAI/clinical": _ventricai,
}


# -- requests --------------------------------------------------------------------------------------------------


def _same(left, right) -> bool:
    """Equal JSON, but a probability may lose its last bits on the way through logit and sigmoid: the models that do
    not round their numbers store those bits."""
    if isinstance(left, float) and isinstance(right, float):
        return math.isclose(left, right, rel_tol=1e-9)
    if isinstance(left, dict) and isinstance(right, dict):
        return left.keys() == right.keys() and all(_same(value, right[key]) for key, value in left.items())
    if isinstance(left, list) and isinstance(right, list):
        return len(left) == len(right) and all(map(_same, left, right))
    return left == right


def _request(app, method: str, path: str, payload=None, query: str = "") -> tuple[int, dict]:
    body = b"" if payload is None else json.dumps(payload).encode("utf-8")
    sent: list[dict] = []
    incoming = [{"type": "http.request", "body": body, "more_body": False}]

    async def receive():
        return incoming.pop(0) if incoming else {"type": "http.disconnect"}

    async def send(message):
        sent.append(message)

    scope = {
        "type": "http", "asgi": {"version": "3.0"}, "http_version": "1.1", "method": method, "scheme": "http",
        "path": path, "raw_path": path.encode(), "query_string": query.encode(), "root_path": "",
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
    sys.meta_path.insert(0, _PlaceholderFinder(REPLACED))
    sys.meta_path.append(_PlaceholderFinder(PLACEHOLDERS))  # last: an installed library is used as it is
    import main
    from logic import CustomPredictionService

    CustomPredictionService.is_initialized = True
    CustomPredictionService.load_model = lambda self, config: None

    status, info = _request(main.app, "GET", "/inference/model-info")
    outcome["modelName"] = info["data"]["modelName"]
    outcome["renderReport"] = (info["data"].get("capabilities") or {}).get("renderReport") is True
    outcome["takesLanguage"] = report_chain.takes_language(directory)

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

    def render(result, language=None):
        status, answer = _request(main.app, "POST", report_chain.REPORT_ENDPOINT, {"result": result},
                                  report_chain.language_query(language))
        html = (answer.get("data") or {}).get("htmlBase64") if status == 200 else None
        return {"status": status, "message": answer.get("message"), "html": html}

    samples = {"report example": example, "predict example": report_chain.documented_prediction(directory),
               "no usable input": None}
    for name, sample in samples.items():
        if sample is None and name == "predict example":
            continue
        # Several raw outputs round to the same stored numbers, and one of them wrote the sample. Each distinct
        # answer is one the platform can store, so the report must accept all of them.
        distinct = []
        for result in predict(sample):
            if result not in distinct:
                distinct.append(result)
        for index, result in enumerate(distinct):
            stored = report_chain.as_stored(result, outcome["modelName"])
            outcome["samples"][f"{name} {index + 1}"] = {
                "isWhatPredictWrites": _same(result, sample),
                "keys": sorted(result),
                "bare": render(result),
                "chain": render(report_chain.sent_to_model(stored)),
                "languages": {language: {"bare": render(result, language),
                                         "chain": render(report_chain.sent_to_model(stored), language)}
                              for language in report_chain.REPORT_LANGUAGES},
            }
            if os.environ.get("REPORT_CHAIN_DUMP"):  # to update a documented example
                outcome["samples"][f"{name} {index + 1}"]["result"] = result
    return outcome


if __name__ == "__main__":
    real_stdout, sys.stdout = sys.stdout, sys.stderr  # the models print
    try:
        answer = run(Path(sys.argv[1]).resolve())
    except Exception as error:  # reported by the test with the model's name
        traceback.print_exc()
        answer = {"error": f"{type(error).__name__}: {error}"}
    print(json.dumps(answer), file=real_stdout)
