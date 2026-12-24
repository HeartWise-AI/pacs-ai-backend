"""The part of the sameOutputsAs check that runs inside a model image; scripts/same_outputs.py starts it.

    python same_outputs_worker.py contents                   what must be identical: model files, code, packages
    python same_outputs_worker.py requests MODALITY COUNT VIEWS   synthetic predict requests
    python same_outputs_worker.py predict REQUESTS.json      answers of the model served in this container
    python same_outputs_worker.py replay EXAMPLES.json       answers of the image's own code to given network outputs

Prints one JSON object. The studies are drawn from fixed random numbers; there is no patient data in them.
"""

from __future__ import annotations

import ast
import base64
import hashlib
import importlib.metadata
import io
import json
import os
import platform
import re
import sys
import time
import traceback
import urllib.error
import urllib.request
from pathlib import Path

APP = Path("/app")
MODELS = APP / "models"
CACHES = frozenset({".cache", "__pycache__"})
SERVICE = "http://127.0.0.1:8000"  # uvicorn: nginx would give up on a slow CPU prediction
START_TIMEOUT_SECONDS = 300
PREDICT_TIMEOUT_SECONDS = 1800
SWEEPS = 200

# -- what must be identical -------------------------------------------------------------------------------------

# Libraries that can run on a GPU: code that uses them may take another path there than on this CPU.
GPU_LIBRARIES = frozenset({
    "accelerate", "cupy", "jax", "keras", "lightning", "monai", "onnxruntime", "safetensors", "tensorflow", "timm",
    "torch", "torchaudio", "torchvision", "transformers", "triton", "xformers",
})
# The second line is for code that names no such library but gets its tensors: they may still be on the GPU, in bfloat16.
GPU_ATTRIBUTES = frozenset({"autocast", "bfloat16", "cuda", "device", "float16", "half", "is_cuda", "to",
                            "cpu", "detach", "float", "sigmoid", "softmax"})
GPU_TEXT = re.compile(r"cuda|gpu|float16|bf16|fp16|autocast", re.IGNORECASE)
# They install software, serve HTTP or fetch files. Every other package counts as one that can change a number.
OTHER_PACKAGES = frozenset({
    "annotated-types", "anyio", "certifi", "charset-normalizer", "click", "fastapi", "filelock", "h11", "hf-xet",
    "httpcore", "httpx", "huggingface-hub", "idna", "jinja2", "markupsafe", "pip", "pydantic", "pydantic-core",
    "requests", "setuptools", "sniffio", "starlette", "supervisor", "typing-extensions", "typing-inspection",
    "urllib3", "uv", "uvicorn", "wheel",
})


def _sha256(path: Path) -> str:
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def _imported(tree: ast.AST) -> set:
    roots = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            roots |= {alias.name.partition(".")[0] for alias in node.names}
        elif isinstance(node, ast.ImportFrom) and node.module and not node.level:
            roots.add(node.module.partition(".")[0])
    return roots


def _without_docstrings(tree: ast.AST) -> ast.AST:
    for node in ast.walk(tree):
        if isinstance(node, (ast.Module, ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)) and node.body:
            first = node.body[0]
            if isinstance(first, ast.Expr) and isinstance(first.value, ast.Constant) and isinstance(
                    first.value.value, str):
                node.body = node.body[1:] or [ast.Pass()]
    return tree


def gpu_code(source: str, packaged: frozenset = frozenset()) -> dict:
    """The parts of a module that can behave differently on a GPU: every function, method or other statement that
    uses a GPU library, a module packaged with the weights, or a device. {name: its code without comments}"""
    tree = _without_docstrings(ast.parse(source))
    names = set()
    for node in ast.walk(tree):
        if isinstance(node, (ast.Import, ast.ImportFrom)):
            module = getattr(node, "module", None)
            for alias in node.names:
                root = (module or alias.name).partition(".")[0]
                if root in GPU_LIBRARIES or root in packaged:
                    names.add((alias.asname or alias.name).partition(".")[0])

    def on_gpu(statement):
        for node in ast.walk(statement):
            if (isinstance(node, ast.Name) and node.id in names
                    or isinstance(node, ast.Attribute) and node.attr in GPU_ATTRIBUTES
                    or isinstance(node, ast.keyword) and node.arg in GPU_ATTRIBUTES
                    or isinstance(node, ast.Constant) and isinstance(node.value, str) and GPU_TEXT.search(node.value)
                    or isinstance(node, ast.alias) and (node.asname or node.name).partition(".")[0] in names):
                return True
        return False

    found, counts = {}, {}

    def visit(statements, prefix):
        for statement in statements:
            if isinstance(statement, ast.ClassDef):
                visit(statement.body, f"{prefix}{statement.name}.")
                bases = [*statement.bases, *statement.keywords, *statement.decorator_list]
                if any(map(on_gpu, bases)):
                    found[f"{prefix}{statement.name}"] = "; ".join(map(ast.dump, bases))
            elif on_gpu(statement):
                name = prefix + getattr(statement, "name", "statement")
                counts[name] = counts.get(name, 0) + 1
                found[name if counts[name] == 1 else f"{name} {counts[name]}"] = ast.dump(statement)

    visit(tree.body, "")
    return found


def contents() -> dict:
    """Model files and model code byte for byte; other code that can use a GPU; packages; environment."""
    files, code = {}, {}
    for path in sorted(MODELS.rglob("*")):
        relative = path.relative_to(MODELS)
        if path.is_file() and path.suffix != ".pyc" and not CACHES & set(relative.parts):
            files[f"models/{relative.as_posix()}"] = _sha256(path)
    # A name that is also in /app (utils) is imported from there.
    packaged = {path.stem for path in MODELS.rglob("*.py")} | {path.name for path in MODELS.rglob("*") if path.is_dir()}
    packaged = frozenset({"models"} | packaged - {path.stem for path in APP.iterdir()})
    if (APP / "config.json").is_file():
        files["config.json"] = _sha256(APP / "config.json")
    for path in sorted(APP.rglob("*.py")):
        relative = path.relative_to(APP)
        if relative.parts[0] in {"models", "docs", "tests"} or CACHES & set(relative.parts) or (
                relative.name == "download_model.py"):
            continue
        source = path.read_text(encoding="utf-8")
        if relative.as_posix() == "logic.py":  # it also holds the report code, which may change
            for name, part in gpu_code(source, packaged).items():
                code[f"logic.py: {name}"] = hashlib.sha256(part.encode("utf-8")).hexdigest()
        elif _imported(ast.parse(source)) & GPU_LIBRARIES:
            code[relative.as_posix()] = _sha256(path)
    packages = {re.sub(r"[-_.]+", "-", item.metadata["Name"]).lower(): item.version
                for item in importlib.metadata.distributions() if item.metadata["Name"]}
    environment = {name: hashlib.sha256(value.encode("utf-8")).hexdigest() for name, value in os.environ.items()
                   if name != "HOSTNAME" and not name.startswith("PACS_AI_")}
    return {"files": files, "code": code, "environment": environment, "packages": {
        "python": platform.python_version(),
        **{name: version for name, version in sorted(packages.items()) if name not in OTHER_PACKAGES}}}


# -- synthetic studies ------------------------------------------------------------------------------------------


def _dataset(modality: str, sop_class: str, number: int):
    from pydicom.dataset import FileDataset, FileMetaDataset
    from pydicom.uid import ExplicitVRLittleEndian

    meta = FileMetaDataset()
    meta.MediaStorageSOPClassUID = sop_class
    meta.MediaStorageSOPInstanceUID = f"1.2.826.0.1.3680043.10.999.{number}.1"
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    dataset = FileDataset(None, {}, file_meta=meta, preamble=b"\0" * 128)
    dataset.SOPClassUID, dataset.SOPInstanceUID = sop_class, meta.MediaStorageSOPInstanceUID
    dataset.StudyInstanceUID = "1.2.826.0.1.3680043.10.999"
    dataset.SeriesInstanceUID = f"1.2.826.0.1.3680043.10.999.{number}"
    dataset.Modality, dataset.SeriesNumber, dataset.InstanceNumber = modality, number, 1
    dataset.PatientID = dataset.PatientName = "SYNTHETIC"
    dataset.StudyDate = dataset.SeriesDate = "20200101"
    dataset.StudyTime = dataset.SeriesTime = f"1200{number:02d}"
    return dataset


def _frames(random, count: int, size: int):
    """Bright noise with dark curves that move from frame to frame."""
    import numpy as np

    y, x = np.mgrid[0:size, 0:size] / size
    base = 150 + 40 * np.sin(6 * x + random.uniform(0, 6)) + random.normal(0, 6, (size, size))
    curves = [random.uniform(0.1, 0.9, 4) for _ in range(6)]
    frames = []
    for index in range(count):
        frame, phase = base.copy(), 2 * np.pi * index / count
        for offset, slope, bend, width in curves:
            center = offset + 0.4 * (slope - 0.5) * x + 0.1 * np.sin(8 * bend * x + phase)
            frame -= 90 * np.exp(-(((y - center) / (0.006 + 0.02 * width)) ** 2))
        frames.append(frame)
    return np.clip(np.stack(frames), 0, 255).astype(np.uint8)


def _image(modality: str, random, number: int):
    import numpy as np

    sop_class = {"XA": "1.2.840.10008.5.1.4.1.1.12.1", "US": "1.2.840.10008.5.1.4.1.1.3.1",
                 "DX": "1.2.840.10008.5.1.4.1.1.1.1", "CR": "1.2.840.10008.5.1.4.1.1.1"}[modality]
    dataset, moving = _dataset(modality, sop_class, number), modality in {"XA", "US"}
    pixels = _frames(random, 40 if moving else 1, 512 if modality != "US" else 480)
    dataset.SamplesPerPixel, dataset.PhotometricInterpretation = 1, "MONOCHROME2"
    if modality == "US":
        pixels = np.repeat(pixels[..., None], 3, axis=-1)
        dataset.SamplesPerPixel, dataset.PhotometricInterpretation, dataset.PlanarConfiguration = 3, "RGB", 0
    if moving:
        dataset.NumberOfFrames, dataset.CineRate, dataset.RecommendedDisplayFrameRate = len(pixels), 15, 15
        dataset.FrameTime = "66.667"
    if modality == "XA":
        dataset.PositionerPrimaryAngle, dataset.PositionerSecondaryAngle = str(-30 + 25 * number), str(20 - 8 * number)
    dataset.Rows, dataset.Columns = pixels.shape[1:3]
    dataset.BitsAllocated = dataset.BitsStored = 8
    dataset.HighBit, dataset.PixelRepresentation = 7, 0
    dataset.PixelData = pixels.tobytes()
    return dataset


def _ecg(random, number: int):
    """Ten seconds of a 12-lead ECG at 500 Hz; the limb leads agree with each other."""
    import numpy as np
    from pydicom.dataset import Dataset

    t = np.arange(5000) / 500
    beat = (t + random.uniform(0, 0.8)) % 0.8

    def lead():
        wave = random.uniform(400, 1200) * np.exp(-(((beat - 0.30) / 0.012) ** 2))
        wave += random.uniform(50, 150) * np.exp(-(((beat - 0.12) / 0.03) ** 2))
        wave += random.uniform(-200, 300) * np.exp(-(((beat - 0.55) / 0.05) ** 2))
        return wave + random.normal(0, 5, t.size)

    one, two = lead(), lead()
    leads = {"I": one, "II": two, "III": two - one, "aVR": -(one + two) / 2, "aVL": one - two / 2,
             "aVF": two - one / 2, **{f"V{k}": lead() for k in range(1, 7)}}
    group = Dataset()
    group.MultiplexGroupLabel, group.WaveformOriginality = "RHYTHM", "ORIGINAL"
    group.NumberOfWaveformChannels, group.NumberOfWaveformSamples, group.SamplingFrequency = 12, t.size, "500"
    group.WaveformBitsAllocated, group.WaveformSampleInterpretation = 16, "SS"
    channels = []
    for index, name in enumerate(leads):
        source, unit, channel = Dataset(), Dataset(), Dataset()
        source.CodeValue, source.CodingSchemeDesignator = f"synthetic-{index + 1}", "99SYNTHETIC"
        source.CodeMeaning = f"Lead {name}"
        unit.CodeValue, unit.CodingSchemeDesignator, unit.CodeMeaning = "uV", "UCUM", "microvolt"
        channel.ChannelSourceSequence, channel.ChannelSensitivityUnitsSequence = [source], [unit]
        channel.ChannelLabel = name
        channel.ChannelSensitivity, channel.ChannelSensitivityCorrectionFactor, channel.ChannelBaseline = "1", "1", "0"
        channel.WaveformBitsStored = 16
        channels.append(channel)
    group.ChannelDefinitionSequence = channels
    group.WaveformData = np.stack(list(leads.values()), axis=1).round().astype("<i2").tobytes()
    dataset = _dataset("ECG", "1.2.840.10008.5.1.4.1.1.9.1.1", number)
    dataset.WaveformSequence = [group]
    return dataset


def _coronary_metadata(images: dict) -> dict:
    """What study-service sends to DeepCORO-JEPA (jepa_metadata in its diagnostic_coronary.py): the view of every run,
    with runs of both sides, and the dominance."""
    uids = [f"1.2.826.0.1.3680043.10.999.{number}.1" for number in images]
    labels = ["Left Coronary", "Right Coronary"]
    return {
        "coronaryViews": [{"sopInstanceUID": uid, "viewLabel": labels[index % 2]} for index, uid in enumerate(uids)],
        "coronaryDominance": {"call": "right", "method": "majority", "leftVotes": 0, "rightVotes": len(uids),
                              "videoCount": len(uids), "meanLeftProbability": 0.1},
    }


def requests(modality: str, count: int, views: bool) -> list:
    """One request with a single run and no metadata, and one with `count` runs, with their coronary views if the model
    reads them."""
    import numpy as np

    built = []
    for seed, runs in enumerate(sorted({1, count})):
        images = {}
        for number in range(1, runs + 1):
            random = np.random.default_rng([seed, number])
            dataset = _ecg(random, number) if modality == "ECG" else _image(modality, random, number)
            buffer = io.BytesIO()
            dataset.save_as(buffer, enforce_file_format=True)
            images[str(number)] = {"1": base64.b64encode(buffer.getvalue()).decode("ascii")}
        built.append({"outputMode": "JSON", "seriesInstanceImages": images, "seriesInstanceMetadata": {},
                      "additionalMetadata": _coronary_metadata(images) if views and runs > 1 else {}})
    return built


# -- the served model -------------------------------------------------------------------------------------------


def _call(path: str, payload=None, timeout: float = 10):
    body = None if payload is None else json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(SERVICE + path, data=body, headers={"Content-Type": "application/json"})
    try:
        with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(request, timeout=timeout) as response:
            return {"status": response.status, "answer": json.load(response)}
    except urllib.error.HTTPError as error:
        return {"status": error.code, "answer": json.loads(error.read() or b"null")}


def predict(path: str) -> dict:
    deadline = time.monotonic() + START_TIMEOUT_SECONDS
    while True:
        try:
            info = _call("/inference/model-info")
            break
        except OSError:
            if time.monotonic() > deadline:
                raise
            time.sleep(1)
    answers = [_call("/inference/predict", payload, PREDICT_TIMEOUT_SECONDS)
               for payload in json.loads(Path(path).read_text(encoding="utf-8"))]
    return {"modelInfo": info["answer"]["data"], "answers": answers}


# -- the code after the network ---------------------------------------------------------------------------------


class _Drawn(float):
    """A logit that was already drawn."""


def _drawing(replays, random):
    """Tensor and _logit for a replay that must give drawn network outputs instead of those of the example."""
    import numpy as np

    tensor = replays.Tensor

    def draw(values):
        if isinstance(values, (list, tuple)) and values and all(isinstance(value, _Drawn) for value in values):
            return tensor(values)
        values = np.asarray(values, dtype="float64")
        if values.size == 0:
            return tensor(values)
        if values.min() < 0:  # logits and logarithms
            return tensor(random.uniform(-6, 6, values.shape))
        return tensor(random.uniform(0, 1 if values.max() <= 1 else 100, values.shape))

    return draw, lambda _probability: _Drawn(random.uniform(-6, 6))


def replay(path: str) -> dict:
    """The answers of this image's code to the network outputs behind the documented examples, then to drawn ones."""
    import numpy as np

    sys.path.insert(0, str(Path(__file__).resolve().parent / "tests"))
    import report_chain_worker as replays

    given = json.loads(Path(path).read_text(encoding="utf-8"))
    reproduce = replays.REPLAYS[given["model"]]
    os.chdir(APP)
    sys.path.insert(0, str(APP))
    sys.meta_path.insert(0, replays._PlaceholderFinder(replays.REPLACED))
    sys.meta_path.append(replays._PlaceholderFinder(replays.PLACEHOLDERS))
    import main
    from logic import CustomPredictionService

    CustomPredictionService.is_initialized = True
    CustomPredictionService.load_model = lambda self, config: None
    originals = replays.Tensor, replays._logit

    def ask(sample, candidate, random=None):
        if random is not None:
            replays.Tensor, replays._logit = _drawing(replays, random)
        try:
            metadata = reproduce(sample, candidate)
        finally:
            replays.Tensor, replays._logit = originals
        if metadata is None:
            return None
        status, answer = replays._request(main.app, "POST", "/inference/predict", {
            "outputMode": "JSON", "seriesInstanceImages": {}, "seriesInstanceMetadata": {},
            "additionalMetadata": metadata})
        return {"status": status, "answer": answer}

    documented, drawn = {}, {}
    for name, sample in given["examples"].items():
        candidate = 0
        while candidate < 64 and (answer := ask(sample, candidate)) is not None:
            documented[f"{name}, candidate {candidate}"] = answer
            candidate += 1
        for seed in range(SWEEPS if sample is not None else 0):
            answer = ask(sample, seed % candidate, np.random.default_rng(seed))
            drawn[f"{name}, candidate {seed % candidate}, drawn outputs {seed}"] = answer
    return {"documented": documented, "drawn": drawn}


COMMANDS = {"contents": contents,
            "requests": lambda modality, count, views: requests(modality, int(count), views == "views"),
            "predict": predict, "replay": replay}


if __name__ == "__main__":
    real_stdout, sys.stdout = sys.stdout, sys.stderr  # the models print
    try:
        outcome = {"result": COMMANDS[sys.argv[1]](*sys.argv[2:])}
    except Exception as error:  # the caller refuses the block and names the image
        traceback.print_exc()
        outcome = {"error": f"{type(error).__name__}: {error}"}
    print(json.dumps(outcome), file=real_stdout)
