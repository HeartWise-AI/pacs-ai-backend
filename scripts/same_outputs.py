"""The check behind `provenance.sameOutputsAs` in data/model_info.json.

    "sameOutputsAs": {"version": "2.2.6", "checkedFor": "2.2.9"}

says that release 2.2.9 returns the JSON results of release 2.2.6 exactly, so that a change to the report alone does
not need a new review of the numbers. release-model.py and `verify-model.py image` run `verify` when a model declares
the block, and refuse it unless both images give the same results. Equal means equal: no tolerance. Both images run on
this machine's CPU with the same number of threads, where a repeated calculation gives the same bits, so a difference
is a change in the model, its libraries or its code. See inference-models/README.md. Standard library only.
"""

from __future__ import annotations

import json
import re
import tempfile
import uuid
from collections.abc import Callable, Mapping, Sequence
from pathlib import Path
from typing import Any

try:
    from scripts import report_chain
except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent, to sys.path.
    import report_chain

SCRIPTS = Path(__file__).resolve().parent
STABLE_VERSION = re.compile(r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
FIELDS = {"version", "checkedFor"}
REQUEST_EXAMPLE = Path("docs") / "examples" / "predict_request_json.json"
SYNTHETIC_MODALITIES = ("XA", "US", "ECG", "DX", "CR")
SYNTHETIC_RUNS = 3
MOUNT = "/same-outputs"
CPUS = "4"
# A live GPU is never used. The libraries get the same threads and Python the same order of sets in both containers.
CONTAINER_OPTIONS = (
    "--network", "none", "--cpus", CPUS, "--env", "NVIDIA_VISIBLE_DEVICES=void", "--env", "CUDA_VISIBLE_DEVICES=",
    "--env", "PYTHONHASHSEED=0", "--env", f"OMP_NUM_THREADS={CPUS}", "--env", f"MKL_NUM_THREADS={CPUS}",
    "--env", f"OPENBLAS_NUM_THREADS={CPUS}",
)
# What may differ: the identity of the release and the time of the run. A version key is skipped only when it holds
# the release's own version, so the version of a calibration or of a checkpoint is still compared.
VERSION_KEYS = frozenset({"version", "modelVersion", "model_version"})
SKIPPED_KEYS = frozenset({"provenance", "timestamp", "createdAt", "generatedAt", "seconds"})

Run = Callable[..., Any]  # (command, check=True) -> CompletedProcess, raises when check fails


class SameOutputsError(RuntimeError):
    """The release may not declare sameOutputsAs."""


def require(condition: bool, message: str) -> None:
    if not condition:
        raise SameOutputsError(f"provenance.sameOutputsAs: {message}")


def declared(block: Any, version: str) -> dict[str, str]:
    """The block of a release `version`, or an error when it cannot be about this release."""
    require(isinstance(block, dict) and set(block) == FIELDS and all(
        isinstance(value, str) and STABLE_VERSION.fullmatch(value) for value in block.values()),
        'must be {"version": "X.Y.Z", "checkedFor": "X.Y.Z"}, or be left out')
    require(block["checkedFor"] == version,
            f"checkedFor is {block['checkedFor']}, but this release is {version}; "
            "remove the block, or check this release and update it")
    require(block["version"] != version, "version must name an earlier release, not this one")
    require(_numbers(block["version"]) < _numbers(version), f"{block['version']} is not earlier than {version}")
    return dict(block)


def _numbers(version: str) -> tuple[int, ...]:
    return tuple(int(part) for part in version.split("-", 1)[0].split("."))


# -- comparison ---------------------------------------------------------------------------------------------------


def difference(old: Any, new: Any, versions: tuple[str, str], path: str = "") -> str | None:
    """Where two JSON values first differ, or None. Types count: 1, 1.0 and true are three values."""
    if type(old) is not type(new):
        return f"{path or 'the answer'}: {_short(old)} became {_short(new)}"
    if isinstance(old, dict):
        for key in [*old, *(key for key in new if key not in old)]:
            where = f"{path}.{key}" if path else str(key)
            if key in SKIPPED_KEYS or key in VERSION_KEYS and (old.get(key), new.get(key)) == versions:
                continue
            if key not in new or key not in old:
                return f"{where} was {'removed' if key in old else 'added'}"
            if found := difference(old[key], new[key], versions, where):
                return found
        return None
    if isinstance(old, list):
        if len(old) != len(new):
            return f"{path} has {len(new)} items instead of {len(old)}"
        return next((found for index, pair in enumerate(zip(old, new))
                     if (found := difference(*pair, versions, f"{path}[{index}]"))), None)
    # repr tells 0.0 from -0.0 and calls NaN equal to itself.
    return None if repr(old) == repr(new) else f"{path or 'the answer'}: {_short(old)} became {_short(new)}"


def _short(value: Any) -> str:
    text = json.dumps(value)
    return text if len(text) <= 80 else text[:77] + "..."


def _succeeded(answer: Mapping[str, Any]) -> bool:
    body = answer["answer"]
    return answer["status"] == 200 and isinstance(body, dict) and body.get("success") is True


def _compare_answers(old: Mapping[str, Any], new: Mapping[str, Any], versions: tuple[str, str], what: str) -> None:
    require(list(old) == list(new), f"{what}: the two images answered different inputs")
    for name in old:
        found = difference(old[name], new[name], versions)
        require(found is None, f"{what} differ for {name}: {str(found).replace('answer.data.', '')}")


# -- the two images -----------------------------------------------------------------------------------------------


def _report(output: str, image: str, step: str) -> Any:
    try:
        answer = json.loads(output)
    except ValueError as exc:
        raise SameOutputsError(f"provenance.sameOutputsAs: {step} gave no result in {image}") from exc
    require("result" in answer, f"{step} failed in {image}: {answer.get('error')}")
    return answer["result"]


def _once(run: Run, image: str, folder: Path, *arguments: str) -> Any:
    name = f"pacs-ai-same-outputs-{uuid.uuid4().hex[:12]}"
    try:
        # The output is large, so it goes to this process only and not to a log on the host.
        result = run(("docker", "run", "--rm", "--log-driver", "none", "--name", name, *CONTAINER_OPTIONS,
                      "--volume", f"{SCRIPTS}:{MOUNT}/scripts:ro", "--volume", f"{folder}:{MOUNT}/input:ro",
                      "--entrypoint", "python", image, f"{MOUNT}/scripts/same_outputs_worker.py", *arguments))
    finally:
        run(("docker", "rm", "--force", name), check=False)
    return _report(result.stdout, image, arguments[0])


def _served(run: Run, image: str, folder: Path) -> Any:
    """The answers of the image's normal service to requests.json."""
    name = f"pacs-ai-same-outputs-{uuid.uuid4().hex[:12]}"
    try:
        run(("docker", "run", "--detach", "--name", name, *CONTAINER_OPTIONS,
             "--volume", f"{SCRIPTS}:{MOUNT}/scripts:ro", "--volume", f"{folder}:{MOUNT}/input:ro", image))
        result = run(("docker", "exec", name, "python", f"{MOUNT}/scripts/same_outputs_worker.py", "predict",
                      f"{MOUNT}/input/requests.json"))
    finally:
        run(("docker", "rm", "--force", name), check=False)
    return _report(result.stdout, image, "predict")


def compare_images(directory: Path, old_image: str, new_image: str, block: Mapping[str, str], new_version: str,
                   weights_sha256: str, run: Run) -> str:
    """Require the same packaged files, the same predictions of the same studies and the same results for the same
    network outputs. `new_version` is what the new image calls itself (a candidate adds -rc...)."""
    manifest = json.loads((directory / "data" / "model_info.json").read_text(encoding="utf-8"))
    key = directory.resolve().relative_to(report_chain.MODEL_ROOT).as_posix()
    versions = (block["version"], new_version)
    images = (old_image, new_image)
    require("JSON" in manifest.get("supportedOutputModes", []), "the model has no JSON results to compare")
    examples = _examples(directory, key)

    with tempfile.TemporaryDirectory(prefix="pacs-ai-same-outputs-") as temporary:
        folder = Path(temporary)
        folder.chmod(0o755)  # an image may run as another user

        old_files, new_files = (_once(run, image, folder, "files") for image in images)
        for name, packaged in zip(images, (old_files, new_files)):
            require(weights_sha256 in packaged.values(), f"{name} does not hold the weights {weights_sha256}")
        changed = sorted(path for path in {*old_files, *new_files} if old_files.get(path) != new_files.get(path))
        require(not changed, "packaged model files differ (weights, thresholds, class mapping or configuration): "
                             + ", ".join(changed))

        (folder / "requests.json").write_text(
            json.dumps(_requests(directory, manifest, new_image, folder, run)), encoding="utf-8")
        old, new = (_served(run, image, folder) for image in images)
        for info, version in ((old["modelInfo"], versions[0]), (new["modelInfo"], versions[1])):
            require((info.get("modelId"), info.get("version")) == (manifest["modelId"], version),
                    f"expected {manifest['modelId']} {version}, the image serves "
                    f"{info.get('modelId')} {info.get('version')}")
            served = (info.get("provenance") or {}).get("weightsSha256")
            require(served == weights_sha256, f"release {version} declares the weights {served}, not {weights_sha256}")
        old, new = ({f"study {index + 1}": answer for index, answer in enumerate(side["answers"])}
                    for side in (old, new))
        _compare_answers(old, new, versions, "predictions")
        studies = len(new)
        for name, answer in new.items():
            require(_succeeded(answer) and bool((answer["answer"].get("data") or {}).get("predictions")),
                    f"the model gave no prediction for synthetic {name} (HTTP {answer['status']}: "
                    f"{(answer['answer'] or {}).get('message')}); commit a request it can answer as {REQUEST_EXAMPLE}")

        (folder / "examples.json").write_text(json.dumps({"model": key, "examples": examples}), encoding="utf-8")
        old, new = (_once(run, image, folder, "replay", f"{MOUNT}/input/examples.json") for image in images)
        _compare_answers(old["documented"], new["documented"], versions, "results of the report-chain examples")
        for name, answer in new["documented"].items():
            require(_succeeded(answer), f"the model rejects the report-chain input {name}")
        _compare_answers(old["drawn"], new["drawn"], versions, "results for drawn network outputs")
        accepted = sum(map(_succeeded, new["drawn"].values()))
        require(2 * accepted >= len(new["drawn"]) > 0, "the model rejects most of the drawn network outputs")
        require(len({json.dumps(answer["answer"]) for answer in new["drawn"].values()}) > 1,
                "the drawn network outputs do not change the results: its replay must build them with Tensor or _logit")

    return (f"JSON results of {versions[1]} equal those of {versions[0]} exactly: {len(new_files)} packaged files, "
            f"{studies} synthetic studies, {len(new['documented'])} report-chain examples, "
            f"{accepted} drawn network outputs")


def _examples(directory: Path, key: str) -> dict[str, Any]:
    replays = (SCRIPTS / "tests" / "report_chain_worker.py").read_text(encoding="utf-8")
    require(f'"{key}": _' in replays,
            "the model has no report-chain replay (REPLAYS in scripts/tests/report_chain_worker.py), so its code "
            "after the network cannot be compared")
    examples = {"report example": report_chain.example_result(directory),
                "predict example": report_chain.documented_prediction(directory)}
    return {**{name: value for name, value in examples.items() if value is not None}, "no usable input": None}


def _requests(directory: Path, manifest: Mapping[str, Any], image: str, folder: Path, run: Run) -> list[Any]:
    documented = directory / REQUEST_EXAMPLE
    if documented.is_file():
        request = json.loads(documented.read_text(encoding="utf-8"))
        require(isinstance(request, dict) and request.get("outputMode") == "JSON",
                f"{REQUEST_EXAMPLE} must be a predict request with outputMode JSON")
        return [request]
    modality = next((name for name in SYNTHETIC_MODALITIES if name in manifest["supportedDicomModalities"]), None)
    require(modality is not None, f"no synthetic study for {manifest['supportedDicomModalities']}; commit a request "
                                  f"without patient data as {REQUEST_EXAMPLE}")
    runs = min(max(SYNTHETIC_RUNS, manifest["dicomUploadMin"]), manifest["dicomUploadMax"])
    return _once(run, image, folder, "requests", str(modality), str(runs))


def verify(directory: Path, new_image: str, image_repository: str, block: Mapping[str, str], new_version: str,
           weights_sha256: str, run: Run, inspect: Callable[[str], tuple[str, dict[str, str], Sequence[str]]]) -> str:
    """Pull the older release from the registry and compare the new image with it."""
    old_image = f"{image_repository}:{block['version']}"
    present = run(("docker", "image", "inspect", old_image), check=False).returncode == 0
    pulled = run(("docker", "pull", old_image), check=False)
    require(pulled.returncode == 0,
            f"{old_image} is not available to compare with: {(pulled.stderr or pulled.stdout or '').strip()}")
    try:
        _, labels, _ = inspect(old_image)
        require(labels.get("org.opencontainers.image.version") == block["version"],
                f"{old_image} is labelled as version {labels.get('org.opencontainers.image.version')}")
        packaged = labels.get("ai.heartwise.model.weights.sha256")
        require(packaged == weights_sha256, f"release {block['version']} has other weights ({packaged})")
        return compare_images(directory, old_image, new_image, block, new_version, weights_sha256, run)
    finally:
        if not present:
            run(("docker", "image", "rm", old_image), check=False)
