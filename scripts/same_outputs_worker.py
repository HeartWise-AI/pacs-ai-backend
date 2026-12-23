"""The part of the sameOutputsAs check that runs inside a model image; scripts/same_outputs.py starts it.

    python same_outputs_worker.py files                      SHA-256 of every packaged file under /app/models
    python same_outputs_worker.py requests MODALITY COUNT    synthetic predict requests
    python same_outputs_worker.py predict REQUESTS.json      answers of the model served in this container
    python same_outputs_worker.py replay EXAMPLES.json       answers of the image's own code to given network outputs

Prints one JSON object. The studies are drawn from fixed random numbers; there is no patient data in them.
"""

from __future__ import annotations

import base64
import hashlib
import io
import json
import os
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


def files() -> dict:
    found = {}
    for path in sorted(MODELS.rglob("*")):
        relative = path.relative_to(MODELS)
        if not path.is_file() or path.suffix in {".py", ".pyc"} or CACHES & set(relative.parts):
            continue
        with path.open("rb") as stream:
            found[relative.as_posix()] = hashlib.file_digest(stream, "sha256").hexdigest()
    return found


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


def requests(modality: str, count: int) -> list:
    """One request with a single run, and one with `count` runs."""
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
                      "additionalMetadata": {}})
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
            drawn[f"{name}, drawn outputs {seed}"] = answer
    return {"documented": documented, "drawn": drawn}


COMMANDS = {"files": files, "requests": lambda modality, count: requests(modality, int(count)),
            "predict": predict, "replay": replay}


if __name__ == "__main__":
    real_stdout, sys.stdout = sys.stdout, sys.stderr  # the models print
    try:
        outcome = {"result": COMMANDS[sys.argv[1]](*sys.argv[2:])}
    except Exception as error:  # the caller refuses the block and names the image
        traceback.print_exc()
        outcome = {"error": f"{type(error).__name__}: {error}"}
    print(json.dumps(outcome), file=real_stdout)
