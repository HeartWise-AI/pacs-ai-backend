#!/usr/bin/env python3
"""Verify PACS-AI model source contracts, immutable Docker images and running containers."""

from __future__ import annotations

import argparse
import importlib.util
import json
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from collections.abc import Callable, Iterable, Sequence
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

try:
    from scripts import report_chain
    from scripts.model_image_repository import (
        DEFAULT_MAPPING_PATH,
        ModelImageRepositoryError,
        load_repository_mapping,
        model_directory_key,
        resolve_image_repository,
    )
except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent, to sys.path.
    import report_chain
    from model_image_repository import (
        DEFAULT_MAPPING_PATH,
        ModelImageRepositoryError,
        load_repository_mapping,
        model_directory_key,
        resolve_image_repository,
    )


REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
MODEL_ROOT = REPOSITORY_ROOT / "inference-models"
TEMPLATE_ROOT = REPOSITORY_ROOT / "inference-model-template"
RELEASE_SCRIPT = REPOSITORY_ROOT / "scripts" / "release-model.py"
IMMUTABLE_IMAGE_PATTERN = re.compile(
    r"^(?P<repository>[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+)"
    r"@(?P<digest>sha256:[0-9a-f]{64})$"
)
REQUIRED_OPENAPI_PATHS = frozenset(
    {
        "/inference/predict",
        "/inference/model-info",
        "/inference/model-facts",
        "/inference/model/runtime",
        "/inference/model/load",
        "/inference/model/unload",
    }
)
SHARED_CONTRACT_PATHS = frozenset(
    {
        ".claude/skills/pacs-ai-model-verification/SKILL.md",
        ".github/model-image-repositories.json",
        ".github/workflows/model-verification.yml",
        "AGENTS.md",
        "scripts/model_image_repository.py",
        "inference-models/tests/report_chain/platform_result_keys.json",
        "scripts/release-model.py",
        "scripts/report_chain.py",
        "scripts/same_outputs.py",
        "scripts/same_outputs_worker.py",
        "scripts/tests/test_verify_model.py",
        "scripts/verify-model.py",
    }
)
ALLOWED_OUTPUT_MODES = frozenset({"HTML", "JSON", "OHIF_ANNOTATIONS", "PDF", "WEB_APP"})
LOCAL_RELEASE_CHANNEL = "local"


class VerificationError(RuntimeError):
    """A model verification contract was violated."""


class SkipCheck(RuntimeError):
    """A verification check does not apply or lacks an optional prerequisite."""


def load_release_module():
    module_name = "pacs_ai_release_model"
    spec = importlib.util.spec_from_file_location(module_name, RELEASE_SCRIPT)
    if spec is None or spec.loader is None:
        raise VerificationError(f"Unable to load {RELEASE_SCRIPT}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[module_name] = module
    scripts_path = str(RELEASE_SCRIPT.parent)
    inserted = scripts_path not in sys.path
    if inserted:
        sys.path.insert(0, scripts_path)
    try:
        spec.loader.exec_module(module)
    finally:
        if inserted:
            sys.path.remove(scripts_path)
    return module


RELEASE = load_release_module()


def utc_now() -> str:
    return datetime.now(tz=timezone.utc).isoformat().replace("+00:00", "Z")


def run_command(
    command: Sequence[str], *, check: bool = True
) -> subprocess.CompletedProcess[str]:
    try:
        result = subprocess.run(
            command,
            cwd=REPOSITORY_ROOT,
            check=False,
            capture_output=True,
            text=True,
        )
    except OSError as exc:
        raise VerificationError(f"Unable to run {command[0]}: {exc}") from exc
    if check and result.returncode != 0:
        detail = (result.stderr or result.stdout).strip()
        raise VerificationError(f"{' '.join(command)} failed: {detail}")
    return result


def git_revision() -> str:
    return run_command(("git", "rev-parse", "HEAD")).stdout.strip()


def require(condition: bool, message: str) -> None:
    if not condition:
        raise VerificationError(message)


def load_json_object(path: Path) -> dict[str, Any]:
    try:
        payload = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise VerificationError(f"Required file is missing: {path}") from exc
    except json.JSONDecodeError as exc:
        raise VerificationError(f"Invalid JSON in {path}: {exc}") from exc
    if not isinstance(payload, dict):
        raise VerificationError(f"Expected a JSON object in {path}")
    return payload


def model_directory(path: str | Path) -> Path:
    candidate = Path(path)
    if not candidate.is_absolute():
        candidate = REPOSITORY_ROOT / candidate
    candidate = candidate.resolve()
    try:
        candidate.relative_to(MODEL_ROOT)
    except ValueError as exc:
        raise VerificationError("Model directory must be under inference-models/") from exc
    require(candidate.is_dir(), f"Model directory does not exist: {candidate}")
    return candidate


def has_model_dockerfile(directory: Path) -> bool:
    return (directory / "Dockerfile").is_file() or (directory / "Dockerfile.local").is_file()


def model_directory_for_changed_path(path: str, root: Path = REPOSITORY_ROOT) -> Path | None:
    candidate = (root / path).resolve()
    model_root = (root / "inference-models").resolve()
    try:
        candidate.relative_to(model_root)
    except ValueError:
        return None
    current = candidate if candidate.is_dir() else candidate.parent
    # Prefer the nearest directory that still has the full contract. When a
    # change deletes Dockerfile, Dockerfile.local, or data/model_info.json
    # themselves, fall back to the nearest existing directory that keeps either
    # file so that the deletion is still verified (required-files then reports
    # what is missing).
    partial: Path | None = None
    while current != model_root:
        has_dockerfile = has_model_dockerfile(current)
        has_manifest = (current / "data" / "model_info.json").is_file()
        if has_dockerfile and has_manifest:
            return current
        if partial is None and (has_dockerfile or has_manifest):
            partial = current
        current = current.parent
    return partial


def is_local_only_model(directory: Path) -> bool:
    manifest_path = directory / "data" / "model_info.json"
    if not manifest_path.is_file():
        return False
    return load_json_object(manifest_path).get("releaseChannel") == LOCAL_RELEASE_CHANNEL


def changed_model_directories(base_revision: str) -> list[Path]:
    result = run_command(
        ("git", "diff", "--name-only", "--diff-filter=ACMRD", f"{base_revision}...HEAD")
    )
    changed_paths = [line for line in result.stdout.splitlines() if line]
    shared_changed = any(
        path in SHARED_CONTRACT_PATHS or path.startswith("inference-model-template/")
        for path in changed_paths
    )
    if shared_changed:
        mapping = load_repository_mapping(DEFAULT_MAPPING_PATH)
        return sorted((REPOSITORY_ROOT / path).resolve() for path in mapping)
    directories = {
        directory
        for path in changed_paths
        if (directory := model_directory_for_changed_path(path)) is not None
    }
    return sorted(directories)


def check_result(name: str, operation: Callable[[], str | None]) -> dict[str, str]:
    try:
        detail = operation() or "Contract satisfied"
        return {"name": name, "status": "PASS", "detail": detail}
    except SkipCheck as exc:
        return {"name": name, "status": "SKIP", "detail": str(exc)}
    except (
        VerificationError,
        ModelImageRepositoryError,
        RELEASE.ReleaseError,
        report_chain.ReportChainError,
    ) as exc:
        return {"name": name, "status": "FAIL", "detail": str(exc)}
    except Exception as exc:  # Keep evidence when an unexpected verifier error occurs.
        return {"name": name, "status": "FAIL", "detail": f"Unexpected error: {exc}"}


def validate_required_files(directory: Path) -> str:
    dockerfile = "Dockerfile.local" if is_local_only_model(directory) else "Dockerfile"
    required = (
        dockerfile,
        "logic.py",
        "main.py",
        "requirements.txt",
        "nginx.conf",
        "supervisord.conf",
        "data/model_info.json",
        "data/model_facts.json",
        "docs/openapi.json",
        "utils/model_lifecycle.py",
        "utils/resource_config.py",
    )
    missing = [relative for relative in required if not (directory / relative).is_file()]
    require(not missing, "Missing required files: " + ", ".join(missing))
    return f"Found {len(required)} required model files ({dockerfile})"


def validate_manifest(directory: Path) -> str:
    manifest = load_json_object(directory / "data" / "model_info.json")
    for field in ("modelId", "modelName", "version", "dicomTargetLevel"):
        require(
            isinstance(manifest.get(field), str) and bool(manifest[field]),
            f"{field} must be a non-empty string",
        )

    channel = manifest.get("releaseChannel")
    if channel is not None:
        require(
            channel == LOCAL_RELEASE_CHANNEL,
            'releaseChannel must be "local" when set',
        )
        require(
            "provenance" not in manifest,
            'Local-only model (releaseChannel="local") must not declare provenance',
        )

    resources = manifest.get("resources")
    require(isinstance(resources, dict), "resources must be an object")
    required_resources = {
        "gpuRequired",
        "residentMemoryMiB",
        "peakMemoryMiB",
        "maxConcurrentInferences",
        "idleTimeoutSeconds",
    }
    require(set(resources) == required_resources, "resources must contain exactly the V1 fields")
    require(type(resources["gpuRequired"]) is bool, "resources.gpuRequired must be a boolean")
    for field in required_resources - {"gpuRequired"}:
        require(type(resources[field]) is int, f"resources.{field} must be an integer")
    require(
        resources["maxConcurrentInferences"] == 1,
        "resources.maxConcurrentInferences must equal 1",
    )
    require(resources["idleTimeoutSeconds"] > 0, "resources.idleTimeoutSeconds must be positive")
    if resources["gpuRequired"]:
        require(resources["residentMemoryMiB"] > 0, "GPU resident memory must be positive")
        require(
            resources["peakMemoryMiB"] >= resources["residentMemoryMiB"],
            "GPU peak memory must be at least resident memory",
        )
    else:
        require(
            resources["residentMemoryMiB"] == resources["peakMemoryMiB"] == 0,
            "CPU models must declare zero GPU memory",
        )

    minimum = manifest.get("dicomUploadMin")
    maximum = manifest.get("dicomUploadMax")
    require(type(minimum) is int and minimum > 0, "dicomUploadMin must be a positive integer")
    require(
        type(maximum) is int and maximum >= minimum,
        "dicomUploadMax must be an integer no smaller than dicomUploadMin",
    )
    modalities = manifest.get("supportedDicomModalities")
    require(
        isinstance(modalities, list)
        and bool(modalities)
        and all(isinstance(item, str) and item for item in modalities),
        "supportedDicomModalities must be a non-empty string list",
    )
    output_modes = manifest.get("supportedOutputModes")
    require(
        isinstance(output_modes, list) and bool(output_modes),
        "supportedOutputModes must be a non-empty list",
    )
    unknown_modes = sorted(set(output_modes) - ALLOWED_OUTPUT_MODES)
    require(not unknown_modes, "Unsupported output modes: " + ", ".join(unknown_modes))
    require(
        isinstance(manifest.get("supportedAdditionalMetadata"), list),
        "supportedAdditionalMetadata must be a list",
    )
    deprecated = validate_deprecation(manifest, directory)
    return f"Validated {manifest['modelId']} {manifest['version']}" + (f"; {deprecated}" if deprecated else "")


DEPRECATED_FIELD = RELEASE.DEPRECATED_FIELD


def model_names(root: Path) -> dict[str, dict | None]:
    """modelName (the name the platform registers and shows) of every model under ``root``, with its ``deprecated``
    entry (None for a current model; whatever the key holds otherwise). Two models with one name are an error: which
    one is deprecated would depend on the order of the folders."""
    found: dict[str, dict | None] = {}
    for path in sorted(root.glob("**/data/model_info.json")):
        try:
            other = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            continue
        if isinstance(other, dict) and isinstance(other.get("modelName"), str):
            name = other["modelName"]
            require(name not in found, f"Two models are named {name!r}: {path.parent.parent.name} is the second")
            found[name] = {"entry": other[DEPRECATED_FIELD]} if DEPRECATED_FIELD in other else None
    return found


def _models_root_of(directory: Path) -> Path | None:
    """The inference-models folder when ``directory`` is one of its models, else None (a model checked elsewhere)."""
    root = (REPOSITORY_ROOT / "inference-models").resolve()
    try:
        directory.resolve().relative_to(root)
    except ValueError:
        return None
    return root


def validate_deprecation(manifest: dict, directory: Path | None = None, known: dict | None = None) -> str:
    """``deprecated`` in data/model_info.json: {since: YYYY-MM-DD, replacedBy: modelName of another model, reason}.
    Absent: the model is current. ``replacedBy`` is a current model of the repository, and no model may name a
    deprecated one as its replacement (checked from both ends, so deprecating a model that replaces another fails).
    Returns the words for the report, or "" when the model is not deprecated."""
    try:
        entry = RELEASE.deprecation_entry(manifest)
    except RELEASE.ReleaseError as exc:
        raise VerificationError(str(exc)) from exc
    if known is None and directory is not None:
        root = _models_root_of(directory)
        known = model_names(root) if root is not None else None
    if entry is None:
        return ""
    replaced_by = entry["replacedBy"]
    if known is not None:
        require(
            replaced_by in known,
            f"{DEPRECATED_FIELD}.replacedBy {replaced_by!r} is not the modelName of a model of this repository",
        )
        require(known[replaced_by] is None, f"{DEPRECATED_FIELD}.replacedBy {replaced_by!r} is itself deprecated")
        pointing = sorted(
            name for name, other in known.items()
            if other is not None and isinstance(other["entry"], dict) and other["entry"].get("replacedBy") == manifest.get("modelName")
        )
        require(
            not pointing,
            f"{manifest.get('modelName')} is deprecated but replaces {', '.join(pointing)}: name another replacement there first",
        )
    return f"DEPRECATED since {entry['since']}, replaced by {replaced_by}: not for new deployments"


def validate_repository_mapping(directory: Path) -> str:
    if is_local_only_model(directory):
        key = model_directory_key(directory, repository_root=REPOSITORY_ROOT)
        mapping = load_repository_mapping(DEFAULT_MAPPING_PATH)
        require(
            key not in mapping,
            "Local-only model must not appear in the image publication mapping: " + key,
        )
        raise SkipCheck(
            'Local-only model (releaseChannel="local") is not eligible for image publication'
        )
    repository = resolve_image_repository(directory)
    return f"Approved image repository: {repository}"


def validate_release_contract(directory: Path, source_revision: str) -> str:
    manifest = load_json_object(directory / "data" / "model_info.json")
    if is_local_only_model(directory):
        require(
            "provenance" not in manifest,
            'Local-only model (releaseChannel="local") must not declare provenance',
        )
        raise SkipCheck(
            'Local-only model (releaseChannel="local") skips the official release '
            "Dockerfile contract"
        )
    if "provenance" not in manifest:
        raise SkipCheck("Legacy model has no provenance contract")
    metadata = RELEASE.load_release_metadata(directory, source_revision)
    _, uses_hf_secret = RELEASE.validate_dockerfile_contract(directory)
    return (
        f"Validated provenance for {metadata.model_repository}@{metadata.model_revision}; "
        f"hf_token secret required={str(uses_hf_secret).lower()}"
    )


def validate_shared_helpers(directory: Path) -> str:
    for relative in ("utils/model_lifecycle.py", "utils/resource_config.py"):
        expected = (TEMPLATE_ROOT / relative).read_bytes()
        actual = (directory / relative).read_bytes()
        require(actual == expected, f"{relative} differs from the canonical model template")
    guard = directory / "utils/private_log.py"  # in the models that have it
    require(not guard.exists() or guard.read_bytes() == (TEMPLATE_ROOT / "utils/private_log.py").read_bytes(),
            "utils/private_log.py differs from the canonical model template")
    return "Lifecycle and resource helpers match the model template"


AUTOMATIC_RUN_LABELS_FACT = "automaticRunLabels"
RUN_LABEL_MAX_LENGTH = 40
INPUT_REQUIREMENTS_FACT = "input_requirements"
PARTIAL_EXAM_FACT = "partial_exam"
PARTIAL_EXAM_KEYS = ("minimum_series", "eligible_views", "timeout_seconds", "minimum_series_after_timeout")
MINIMUM_SERIES_RANGE = (1, 50)
PARTIAL_EXAM_TIMEOUT_RANGE = (60, 3600)
# The view labels are those of the two view classifiers, read from their class mappings: a label that no classifier
# gives would never match a series.
VIEW_LABEL_SOURCES = {
    "angiogram": ("DeepCoro_CLIP/procedure_view_classifier/models/class_mapping.json", "main_structure", "keys"),
    "echocardiogram": ("ECHO-PRIME/view_classifier/models/class_mapping.json", None, "values"),
}


def view_labels() -> dict[str, tuple[str, ...]]:
    """The labels of each view classifier, by modality, in the order of its class mapping."""
    labels = {}
    for modality, (relative, key, side) in VIEW_LABEL_SOURCES.items():
        mapping = load_json_object(MODEL_ROOT / relative)
        mapping = mapping[key] if key else mapping
        labels[modality] = tuple(mapping if side == "keys" else mapping.values())
    return labels


def _whole_number(value: Any, low: int, high: int) -> bool:
    # bool is an int in Python, and 2.0 is not a whole number in JSON terms: both are refused.
    return type(value) is int and low <= value <= high


# Which view classifier labels the series of a DICOM modality.
VIEW_CLASSIFIER_OF_MODALITY = {"XA": "angiogram", "US": "echocardiogram"}
# The top-level keys of data/model_facts.json: the card in each language (a two-letter code) and the facts the platform
# reads. Any other key is refused: a misspelled input_requirements would mean "the whole exam" and nobody would notice.
MODEL_FACTS_KEYS = (AUTOMATIC_RUN_LABELS_FACT, "qc", INPUT_REQUIREMENTS_FACT)


def _unknown_facts_keys(facts: dict) -> list[str]:
    return sorted(
        str(key) for key in facts
        if key not in MODEL_FACTS_KEYS and not (isinstance(key, str) and re.fullmatch(r"[a-z]{2}", key))
    )


def validate_partial_exam(facts: dict, manifest: dict | None = None) -> str:
    """``input_requirements.partial_exam``: when the model may start on an exam that is still arriving.

    - ``minimum_series`` (required): the smallest number of fully stored eligible series with which api-pacs may
      start the model before the whole exam has arrived. A whole number from 1 to 50.
    - ``eligible_views``: the view labels a series must have to count, taken from one view classifier. Absent: any
      series of the model's input modality counts.
    - ``timeout_seconds`` (60 to 3600) and ``minimum_series_after_timeout`` (1 to ``minimum_series`` - 1): given
      together or not at all. After that wait, the smaller number is enough.

    A model without ``partial_exam`` waits for the whole exam.

    ``manifest`` (``data/model_info.json``), when given, is compared with the block: the views are those of the
    classifier of the model's modality and among ``qc.requiredViews`` when the model has them, and the minimum is
    not above the number of series the model reads (``dicomUploadMax``, ``qc.maxSeries``) and neither number is
    below the fewest it accepts (``dicomUploadMin``).
    """
    unknown = _unknown_facts_keys(facts)
    require(
        not unknown,
        f"{', '.join(unknown)}: not a facts key. The top-level keys are a language code (en, fr), "
        f"{', '.join(MODEL_FACTS_KEYS)}; the start rule is {INPUT_REQUIREMENTS_FACT}.{PARTIAL_EXAM_FACT}, spelled exactly so",
    )
    if INPUT_REQUIREMENTS_FACT not in facts:
        return "it waits for the whole exam"
    name = f"{INPUT_REQUIREMENTS_FACT}.{PARTIAL_EXAM_FACT}"
    requirements = facts[INPUT_REQUIREMENTS_FACT]
    require(
        isinstance(requirements, dict),
        f"{INPUT_REQUIREMENTS_FACT} must be an object; leave it out (not null) for a model that needs the whole exam",
    )
    unknown = sorted(str(key) for key in set(requirements) - {PARTIAL_EXAM_FACT})
    require(not unknown, f"{INPUT_REQUIREMENTS_FACT} has unknown keys: {', '.join(unknown)}")
    require(
        PARTIAL_EXAM_FACT in requirements,
        f"{INPUT_REQUIREMENTS_FACT} must give {PARTIAL_EXAM_FACT}; "
        f"leave {INPUT_REQUIREMENTS_FACT} out for a model that needs the whole exam",
    )
    rule = requirements[PARTIAL_EXAM_FACT]
    require(isinstance(rule, dict), f"{name} must be an object")
    unknown = sorted(str(key) for key in set(rule) - set(PARTIAL_EXAM_KEYS))
    require(not unknown, f"{name} has unknown keys: {', '.join(unknown)}")
    require("minimum_series" in rule, f"{name} must give minimum_series")
    low, high = MINIMUM_SERIES_RANGE
    minimum = rule["minimum_series"]
    require(
        _whole_number(minimum, low, high),
        f"{name}.minimum_series must be a whole number from {low} to {high}, got {minimum!r}",
    )
    said = [f"it may start once {minimum} series of the exam are stored"]
    classifier = None
    if "eligible_views" in rule:
        views = rule["eligible_views"]
        require(
            isinstance(views, list) and views and all(isinstance(view, str) for view in views),
            f"{name}.eligible_views must be a list of view labels with at least one; leave it out to count any series",
        )
        require(len(set(views)) == len(views), f"{name}.eligible_views repeats a label")
        known = view_labels()
        classifier = next((modality for modality, labels in known.items() if set(views) <= set(labels)), None)
        require(
            classifier is not None,
            f"{name}.eligible_views {views!r} are not the labels of one view classifier: "
            + "; ".join(f"{modality}: {', '.join(labels)}" for modality, labels in known.items()),
        )
        said.append(f"counting the views {', '.join(views)}")
    timed = [key for key in ("timeout_seconds", "minimum_series_after_timeout") if key in rule]
    require(
        len(timed) != 1,
        f"{name}: timeout_seconds and minimum_series_after_timeout go together; {timed and timed[0]} is alone",
    )
    if timed:
        short, long = PARTIAL_EXAM_TIMEOUT_RANGE
        timeout, after = rule["timeout_seconds"], rule["minimum_series_after_timeout"]
        require(
            _whole_number(timeout, short, long),
            f"{name}.timeout_seconds must be a whole number from {short} to {long}, got {timeout!r}",
        )
        require(
            _whole_number(after, low, minimum - 1),
            f"{name}.minimum_series_after_timeout must be a whole number from {low} to less than minimum_series "
            f"({minimum}), got {after!r}",
        )
        said.append(f"or {after} after {timeout} seconds")
    if manifest is not None:
        _check_partial_exam_against_the_model(name, rule, classifier, manifest, facts.get("qc"))
    return ", ".join(said)


def _check_partial_exam_against_the_model(
    name: str, rule: dict, classifier: str | None, manifest: dict, qc: Any
) -> None:
    """The block agrees with what the model reads (``data/model_info.json`` and the ``qc`` policy of its facts)."""
    views = rule.get("eligible_views")
    modalities = manifest.get("supportedDicomModalities")
    modalities = modalities if isinstance(modalities, list) else []
    if views is not None:
        expected = {VIEW_CLASSIFIER_OF_MODALITY[m] for m in modalities if m in VIEW_CLASSIFIER_OF_MODALITY}
        require(
            classifier in expected,
            f"{name}.eligible_views are {classifier} view labels, but the model reads {', '.join(map(str, modalities)) or 'no modality'}: "
            "no series of the model would ever count",
        )
    qc = qc if isinstance(qc, dict) else {}
    required = qc.get("requiredViews")
    if isinstance(required, list) and required:
        require(
            views is not None and set(views) <= set(required),
            f"{name}.eligible_views must be given and be among qc.requiredViews ({', '.join(map(str, required))}): "
            "a series the input QC refuses must not count towards the start",
        )
    least = manifest.get("dicomUploadMin")
    if type(least) is int:
        for key in ("minimum_series", "minimum_series_after_timeout"):
            require(
                key not in rule or rule[key] >= least,
                f"{name}.{key} ({rule.get(key)}) is below dicomUploadMin ({least}), the fewest series the model accepts",
            )
    limits = {"dicomUploadMax": manifest.get("dicomUploadMax"), "qc.maxSeries": qc.get("maxSeries")}
    for label, limit in limits.items():
        if type(limit) is int:
            require(
                rule["minimum_series"] <= limit,
                f"{name}.minimum_series ({rule['minimum_series']}) is above {label} ({limit}), the most series the model reads",
            )


def validate_model_facts(directory: Path) -> str:
    """Optional top-level facts read by the platform.

    ``automaticRunLabels`` (PACS-447, read by study-service) names the labels put on every automatic
    (ingestion) run of the model, for example ["DIAGNOSTIC"]; [] means none. A
    model without the field gets DIAGNOSTIC when it reads angiograms and no
    label otherwise.

    ``input_requirements.partial_exam`` (read by api-pacs): see :func:`validate_partial_exam`.
    """
    facts = load_json_object(directory / "data" / "model_facts.json")
    manifest_path = directory / "data" / "model_info.json"
    start = validate_partial_exam(facts, load_json_object(manifest_path) if manifest_path.exists() else None)
    if AUTOMATIC_RUN_LABELS_FACT not in facts:
        if INPUT_REQUIREMENTS_FACT in facts:
            return f"No {AUTOMATIC_RUN_LABELS_FACT}: study-service applies its modality default; {start}"
        raise SkipCheck(f"No {AUTOMATIC_RUN_LABELS_FACT}: study-service applies its modality default; {start}")
    labels = facts[AUTOMATIC_RUN_LABELS_FACT]
    require(isinstance(labels, list), f"{AUTOMATIC_RUN_LABELS_FACT} must be a list of labels")
    keys = set()
    for label in labels:
        require(isinstance(label, str), f"{AUTOMATIC_RUN_LABELS_FACT} entries must be text")
        normalized = " ".join(label.split())
        require(
            0 < len(normalized) <= RUN_LABEL_MAX_LENGTH and normalized == label,
            f"{AUTOMATIC_RUN_LABELS_FACT} entry {label!r} must be 1-{RUN_LABEL_MAX_LENGTH} "
            "characters without surrounding or repeated whitespace",
        )
        require(label.casefold() not in keys, f"{AUTOMATIC_RUN_LABELS_FACT} repeats {label!r}")
        keys.add(label.casefold())
    return f"Automatic runs are labelled {labels or 'with nothing'}; {start}"


def validate_openapi(directory: Path) -> str:
    openapi = load_json_object(directory / "docs" / "openapi.json")
    paths = openapi.get("paths")
    require(isinstance(paths, dict), "OpenAPI paths must be an object")
    missing = sorted(REQUIRED_OPENAPI_PATHS - set(paths))
    require(not missing, "OpenAPI is missing endpoints: " + ", ".join(missing))
    return f"OpenAPI declares all {len(REQUIRED_OPENAPI_PATHS)} required endpoints"


NO_REPORT = "The model declares no report and serves none"


def validate_report_contract(directory: Path) -> str:
    """Static half of the report check; scripts/tests/test_report_chain.py runs the model's own code."""
    manifest = load_json_object(directory / "data" / "model_info.json")
    if not report_chain.require_endpoint_and_declaration_agree(directory, manifest, "data/model_info.json"):
        raise SkipCheck(NO_REPORT)
    result = report_chain.example_result(directory)
    return f"{report_chain.REPORT_ENDPOINT} documents an example with keys {', '.join(sorted(result))}"


def validate_model_artifacts(directory: Path) -> str:
    forbidden_credentials = [
        path.relative_to(directory).as_posix()
        for path in directory.rglob("*")
        if path.is_file() and path.name in {".env", "hf_token.txt"}
    ]
    require(
        not forbidden_credentials,
        "Credential-like files are present: " + ", ".join(forbidden_credentials),
    )
    manifest = load_json_object(directory / "data" / "model_info.json")
    if "provenance" in manifest:
        packaged_weights = [
            path.relative_to(directory).as_posix() for path in directory.rglob("*.pt")
        ]
        require(
            not packaged_weights,
            "Provenance-aware source must not commit checkpoints: " + ", ".join(packaged_weights),
        )
    return "No credential files or prohibited packaged checkpoints found"


def validate_model_tests(directory: Path, run_tests: bool) -> str:
    tests = sorted((directory / "tests").glob("test_*.py"))
    manifest = load_json_object(directory / "data" / "model_info.json")
    if not tests:
        if "provenance" in manifest:
            raise VerificationError("Provenance-aware model has no model-specific tests")
        raise SkipCheck("Legacy model has no model-specific tests")
    if not run_tests:
        raise SkipCheck(f"Found {len(tests)} model tests; execution requires --run-model-tests")
    if shutil.which("pytest") is None:
        raise VerificationError("pytest is required to execute model-specific tests")
    result = run_command((sys.executable, "-m", "pytest", str(directory / "tests"), "-q"))
    summary = (result.stdout or result.stderr).strip().splitlines()
    return summary[-1] if summary else f"Executed {len(tests)} model tests"


def source_model_result(directory: Path, source_revision: str, run_tests: bool) -> dict[str, Any]:
    manifest_path = directory / "data" / "model_info.json"
    manifest = load_json_object(manifest_path) if manifest_path.is_file() else {}
    checks = [
        check_result("required-files", lambda: validate_required_files(directory)),
        check_result("manifest", lambda: validate_manifest(directory)),
        check_result("image-repository", lambda: validate_repository_mapping(directory)),
        check_result(
            "release-contract", lambda: validate_release_contract(directory, source_revision)
        ),
        check_result("shared-helpers", lambda: validate_shared_helpers(directory)),
        check_result("model-facts", lambda: validate_model_facts(directory)),
        check_result("openapi", lambda: validate_openapi(directory)),
        check_result("report-contract", lambda: validate_report_contract(directory)),
        check_result("source-artifacts", lambda: validate_model_artifacts(directory)),
        check_result("model-tests", lambda: validate_model_tests(directory, run_tests)),
    ]
    return {
        "modelDirectory": directory.relative_to(REPOSITORY_ROOT).as_posix(),
        "modelId": manifest.get("modelId"),
        "modelName": manifest.get("modelName"),
        "version": manifest.get("version"),
        "overall": overall_status(checks),
        "checks": checks,
    }


def validate_image_reference(image: str) -> tuple[str, str]:
    match = IMMUTABLE_IMAGE_PATTERN.fullmatch(image)
    if match is None:
        raise VerificationError(
            "Image must use an immutable repository@sha256:"
            "<64 lowercase hex characters> reference"
        )
    return match.group("repository"), match.group("digest")


def overall_status(checks: Iterable[dict[str, str]]) -> str:
    statuses = {check["status"] for check in checks}
    if "FAIL" in statuses:
        return "FAIL"
    if "SKIP" in statuses:
        return "PASS_WITH_SKIPS"
    return "PASS"


def source_at_revision(directory: Path, revision: str, target: Path) -> Path:
    """The model directory as it was at `revision`, extracted into `target`. The image may be older than this
    checkout, and older than the rename of model-examples/ to inference-models/."""
    require(
        run_command(("git", "cat-file", "-e", f"{revision}^{{commit}}"), check=False).returncode == 0,
        f"This clone does not have the source revision {revision}: git fetch origin {revision}",
    )
    model = directory.relative_to(MODEL_ROOT).as_posix()
    for root in ("inference-models", "model-examples"):
        path = f"{root}/{model}"
        if run_command(("git", "cat-file", "-e", f"{revision}:{path}"), check=False).returncode:
            continue
        archive = target / "source.tar"
        run_command(("git", "archive", "--format=tar", f"--output={archive}", revision, path))
        with tarfile.open(archive) as source:
            source.extractall(target, filter="data")
        return target / path
    raise VerificationError(f"The source revision {revision} has no model {model}")


def expected_identity(
    directory: Path, catalog_entry: dict[str, Any] | None = None, source_revision: str | None = None
) -> dict[str, Any]:
    """What /inference/model-info must say: the manifest of the model's source, with the version and provenance of
    the catalog entry, or with the source revision the image was built from."""
    manifest = load_json_object(directory / "data" / "model_info.json")
    expected = {name: manifest.get(name) for name in ("modelId", "modelName", "version", "provenance")}
    if catalog_entry is not None:
        provenance = catalog_entry.get("provenance")
        require(isinstance(provenance, dict), "The catalog entry has no provenance")
        for name, value in (manifest.get("provenance") or {}).items():
            require(
                name == "sourceRevision" or provenance.get(name) == value,
                f"The catalog entry and the model's source differ in provenance.{name}",
            )
        base_version = catalog_entry.get("baseVersion") or catalog_entry.get("version")
        require(
            base_version == manifest.get("version"),
            f"The catalog entry is version {base_version}, the model's source is {manifest.get('version')}",
        )
        expected.update(version=catalog_entry.get("version"), provenance=provenance)
    elif expected["provenance"] is not None:
        require(
            source_revision is not None,
            "The expected source revision is unknown: give --catalog-entry or --source-revision",
        )
        expected["provenance"] = {**expected["provenance"], "sourceRevision": source_revision}
    else:
        require(
            is_local_only_model(directory),
            "data/model_info.json declares no provenance, so the build cannot be verified; only a model with "
            'releaseChannel="local" may omit it',
        )
        require(source_revision is None, "A local-only model declares no provenance to compare with --source-revision")
    return expected


def served_model_checks(
    directory: Path, base_url: str | None, expected: Callable[[], dict[str, Any]], older_source: bool = False
) -> list[dict[str, str]]:
    """Read-only checks of a running container. They load no weights and do not count as model activity.
    `older_source`: `directory` is not this checkout, so it may predate the documented report example."""
    state: dict[str, Any] = {}

    def info() -> dict[str, Any]:
        require(base_url is not None, "The container did not start or did not serve model-info")
        if "info" not in state:
            state["info"] = report_chain.served_model_info(base_url)
        return state["info"]

    def verify_provenance() -> str:
        if expected().get("provenance") is None:
            info()
            raise SkipCheck(
                'Local-only model (releaseChannel="local"): it declares no provenance, so only its name and version '
                "were compared. Check the image ID of the container by hand"
            )
        return f"Weights {info()['provenance']['weightsSha256'][:12]} and source revision are the expected ones"

    def verify_identity() -> str:
        return report_chain.check_identity(info(), expected())

    def verify_resources() -> str:
        return report_chain.check_resources(
            info(), load_json_object(directory / "data" / "model_info.json")
        )

    def verify_report() -> str:
        if older_source and report_chain.has_report_endpoint(directory):
            try:
                report_chain.example_result(directory)
            except report_chain.ReportChainError as exc:
                raise SkipCheck(
                    f"NOT CHECKED, open a report in the viewer: the source of this image predates the example ({exc})"
                ) from exc
        detail = report_chain.check_report(base_url, info(), directory)
        if detail is None:
            raise SkipCheck(NO_REPORT)
        return detail

    def verify_input_requirements() -> str:
        require(base_url is not None, "The container did not start or did not serve model-facts")
        source = load_json_object(directory / "data" / "model_facts.json")
        validate_partial_exam(source, load_json_object(directory / "data" / "model_info.json"))
        return report_chain.check_input_requirements(report_chain.served_model_facts(base_url), source)

    identity = check_result("runtime-identity", verify_identity)
    provenance = (
        check_result("runtime-provenance", verify_provenance)
        if identity["status"] == "PASS"
        else {"name": "runtime-provenance", "status": "FAIL", "detail": "runtime-identity failed"}
    )
    return [
        identity,
        provenance,
        check_result("runtime-resources", verify_resources),
        check_result("runtime-input-requirements", verify_input_requirements),
        check_result("report-chain", verify_report),
    ]


def container_evidence(
    directory: Path, base_url: str, catalog_entry: dict[str, Any] | None = None, source_revision: str | None = None
) -> dict[str, Any]:
    """Checks the container against the source it was built from, which may be another version than this checkout."""
    revision = source_revision
    if catalog_entry is not None:
        revision = (catalog_entry.get("provenance") or {}).get("sourceRevision")
    with tempfile.TemporaryDirectory() as target:
        source = directory
        if isinstance(revision, str) and RELEASE.GIT_REVISION_PATTERN.fullmatch(revision):
            if not is_local_only_model(directory):
                source = source_at_revision(directory, revision, Path(target))
        checks = served_model_checks(
            source,
            base_url.rstrip("/"),
            lambda: expected_identity(source, catalog_entry, source_revision),
            older_source=source != directory,
        )
        manifest = load_json_object(source / "data" / "model_info.json")
    if "sameOutputsAs" in (manifest.get("provenance") or {}):
        checks.append({"name": "same-outputs", "status": "SKIP", "detail":
                       "A running container is not compared with the earlier release: see sameOutputsCheck in its "
                       "release evidence, or use image mode"})
    return {
        "schemaVersion": 1,
        "mode": "container",
        "generatedAt": utc_now(),
        "repositoryRevision": git_revision(),
        "modelDirectory": directory.relative_to(REPOSITORY_ROOT).as_posix(),
        "modelId": manifest.get("modelId"),
        "modelName": manifest.get("modelName"),
        "version": (catalog_entry or manifest).get("version"),
        "overall": overall_status(checks),
        "checks": checks,
    }


def image_evidence(directory: Path, image: str, timeout_seconds: int) -> dict[str, Any]:
    state: dict[str, Any] = {}

    def check_reference() -> str:
        repository, digest = validate_image_reference(image)
        expected_repository = resolve_image_repository(directory)
        require(
            repository == expected_repository,
            f"Image repository {repository} does not match approved {expected_repository}",
        )
        state["digest"] = digest
        return f"Immutable image reference uses approved repository and {digest}"

    def pull_image() -> str:
        require("digest" in state, "Immutable image validation must pass before Docker pull")
        require(shutil.which("docker") is not None, "docker is required for image verification")
        run_command(("docker", "pull", image))
        state["pulled"] = True
        return "Image pulled successfully"

    def inspect_labels() -> str:
        require(state.get("pulled") is True, "Docker pull must pass before label verification")
        _, labels, _ = RELEASE.inspect_image(image)
        source_revision = labels.get("org.opencontainers.image.revision")
        require(
            isinstance(source_revision, str)
            and RELEASE.GIT_REVISION_PATTERN.fullmatch(source_revision) is not None,
            "Image has no valid org.opencontainers.image.revision label",
        )
        metadata = RELEASE.load_release_metadata(directory, source_revision)
        RELEASE.verify_image_labels(labels, metadata)
        ancestry = run_command(
            ("git", "merge-base", "--is-ancestor", source_revision, "origin/master"),
            check=False,
        )
        require(
            ancestry.returncode == 0,
            "Image source revision is not reachable from origin/master",
        )
        state["metadata"] = metadata
        state["labels"] = labels
        return f"OCI labels match source revision {source_revision}"

    def verify_weights() -> str:
        metadata = state.get("metadata")
        require(metadata is not None, "Image labels must verify before checkpoint verification")
        RELEASE.verify_packaged_weights(image, metadata)
        return f"Packaged checkpoint matches {metadata.weights_sha256}"

    def expected() -> dict[str, Any]:
        metadata = state["metadata"]
        return {"modelId": metadata.model_id, "modelName": metadata.model_name, "version": metadata.version,
                "provenance": metadata.provenance}

    def verify_runtime() -> str:
        metadata = state.get("metadata")
        require(metadata is not None, "Image labels must verify before runtime verification")

        def probe(base_url: str) -> None:
            state["served"] = served_model_checks(directory, base_url, expected)

        RELEASE.verify_runtime_image(image, metadata, timeout_seconds, probe)
        return "Runtime model-info matches the source manifest and provenance"

    def verify_same_outputs() -> str:
        metadata = state.get("metadata")
        require(metadata is not None, "Image labels must verify before the comparison with the earlier release")
        return RELEASE.verify_same_outputs(directory, image, resolve_image_repository(directory), metadata)

    checks = [
        check_result("immutable-image", check_reference),
        check_result("docker-pull", pull_image),
        check_result("oci-labels", inspect_labels),
        check_result("checkpoint-sha256", verify_weights),
        check_result("runtime-model-info", verify_runtime),
    ]
    checks += state.get("served") or served_model_checks(directory, None, expected)
    manifest = load_json_object(directory / "data" / "model_info.json")
    if "sameOutputsAs" in (manifest.get("provenance") or {}):
        checks.append(check_result("same-outputs", verify_same_outputs))
    return {
        "schemaVersion": 1,
        "mode": "image",
        "generatedAt": utc_now(),
        "repositoryRevision": git_revision(),
        "image": image,
        "imageDigest": state.get("digest"),
        "modelDirectory": directory.relative_to(REPOSITORY_ROOT).as_posix(),
        "modelId": manifest.get("modelId"),
        "modelName": manifest.get("modelName"),
        "version": manifest.get("version"),
        "overall": overall_status(checks),
        "checks": checks,
    }


def write_evidence(evidence: dict[str, Any], path: str | None) -> None:
    serialized = json.dumps(evidence, indent=2, sort_keys=True) + "\n"
    if path is None:
        print(serialized, end="")
        return
    output = Path(path)
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(serialized, encoding="utf-8")
    print(f"[verify-model] Evidence: {output}")


def source_evidence(
    directories: Sequence[Path], base_revision: str | None, run_tests: bool
) -> dict[str, Any]:
    source_revision = git_revision()
    models = [
        source_model_result(directory, source_revision, run_tests)
        for directory in directories
    ]
    overall = "PASS"
    if any(model["overall"] == "FAIL" for model in models):
        overall = "FAIL"
    elif any(model["overall"] == "PASS_WITH_SKIPS" for model in models):
        overall = "PASS_WITH_SKIPS"
    return {
        "schemaVersion": 1,
        "mode": "source",
        "generatedAt": utc_now(),
        "repositoryRevision": source_revision,
        "baseRevision": base_revision,
        "overall": overall,
        "models": models,
    }


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="mode", required=True)

    source = subparsers.add_parser("source", help="Verify model source contracts")
    source.add_argument("model_directories", nargs="*", help="Model directories to verify")
    source.add_argument("--changed-since", help="Verify models changed since this Git revision")
    source.add_argument(
        "--run-model-tests",
        action="store_true",
        help="Execute each selected model's pytest suite",
    )
    source.add_argument("--json", dest="evidence_path", help="Write JSON evidence to this path")

    image = subparsers.add_parser("image", help="Verify an immutable Docker image")
    image.add_argument("model_directory", help="Model directory matching the image")
    image.add_argument(
        "--image", required=True, help="Immutable repository@sha256 image reference"
    )
    image.add_argument(
        "--runtime-timeout-seconds",
        type=int,
        default=120,
        help="Temporary container startup timeout",
    )
    image.add_argument("--json", dest="evidence_path", help="Write JSON evidence to this path")

    container = subparsers.add_parser(
        "container", help="Check a running model container (site overlay images, post-deployment)"
    )
    container.add_argument("model_directory", help="Model directory matching the container")
    container.add_argument(
        "--url", required=True, help="Base URL, e.g. http://<container address>/api"
    )
    build = container.add_mutually_exclusive_group()
    build.add_argument(
        "--catalog-entry", type=Path,
        help="JSON file with the catalog version that was deployed (an entry of GET .../model/<id>/versions)",
    )
    build.add_argument(
        "--source-revision", help="Commit the image was built from, for an image that is not in the catalog"
    )
    container.add_argument("--json", dest="evidence_path", help="Write JSON evidence to this path")
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        if args.mode == "source":
            if not args.model_directories and not args.changed_since:
                raise VerificationError(
                    "Provide at least one model directory or use --changed-since"
                )
            directories = {model_directory(path) for path in args.model_directories}
            if args.changed_since:
                directories.update(changed_model_directories(args.changed_since))
            # Explicit model directories must exist (checked above). A
            # --changed-since selection may legitimately be empty, e.g. a
            # documentation-only change under inference-models/: that is a
            # successful no-op, recorded as such in the evidence.
            require(
                bool(directories) or not args.model_directories,
                "No model directories were selected for verification",
            )
            if not directories:
                print(
                    "[verify-model] No changed model directories since "
                    f"{args.changed_since}; nothing to verify",
                    file=sys.stderr,
                )
            evidence = source_evidence(
                sorted(directories), args.changed_since, args.run_model_tests
            )
        elif args.mode == "container":
            evidence = container_evidence(
                model_directory(args.model_directory),
                args.url,
                load_json_object(args.catalog_entry) if args.catalog_entry else None,
                args.source_revision,
            )
        else:
            require(
                args.runtime_timeout_seconds > 0,
                "--runtime-timeout-seconds must be positive",
            )
            evidence = image_evidence(
                model_directory(args.model_directory),
                args.image,
                args.runtime_timeout_seconds,
            )
    except (VerificationError, ModelImageRepositoryError, RELEASE.ReleaseError) as exc:
        print(f"[verify-model] ERROR: {exc}", file=sys.stderr)
        return 2

    write_evidence(evidence, args.evidence_path)
    return 1 if evidence["overall"] == "FAIL" else 0


if __name__ == "__main__":
    raise SystemExit(main())
