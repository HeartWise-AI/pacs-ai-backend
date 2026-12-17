#!/usr/bin/env python3
"""Plan which publishable PACS-AI models are affected by a reviewed merge.

Credential-free. Compares an exact before/after revision range, classifies
changed inputs, and emits a deterministic review plan. Automatic publication
stays disabled until trusted behavior + B3 signing exist. B2 eligibility
evidence may be recorded per model/version but cannot unlock
``--allow-auto-publish``. Caller ``--unit-tests-verified`` is ignored. This
planner never edits versions or selects a caller-chosen registry.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from collections.abc import Callable, Iterable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path, PurePosixPath
from typing import Any

try:
    from scripts.model_image_repository import (
        DEFAULT_MAPPING_PATH,
        ModelImageRepositoryError,
        load_repository_mapping,
    )
except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent, to sys.path.
    from model_image_repository import (
        DEFAULT_MAPPING_PATH,
        ModelImageRepositoryError,
        load_repository_mapping,
    )

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
MODEL_ROOT_NAME = "inference-models"
TEMPLATE_PREFIX = "inference-model-template/"
MAPPING_PATH_RELATIVE = ".github/model-image-repositories.json"
LOCAL_RELEASE_CHANNEL = "local"
SCHEMA_VERSION = 1
ZERO_REVISION = re.compile(r"^0+$")
GIT_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
SHA256_PATTERN = re.compile(r"^[0-9a-f]{64}$")
SEMVER_CORE_PATTERN = re.compile(r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
REPOSITORY_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$")
PROVENANCE_FIELDS = frozenset(
    {
        "sourceRepository",
        "sourceRevision",
        "modelRepository",
        "modelRevision",
        "weightsPath",
        "weightsSha256",
    }
)

# Repo paths that never affect a published image by themselves.
DOCUMENTATION_PATH_PREFIXES = (
    "docs/",
    ".claude/",
    ".cursor/",
    "HANDOFF",
)
DOCUMENTATION_EXACT_PATHS = frozenset(
    {
        "AGENTS.md",
        "CLAUDE.md",
        "README.md",
        "LICENSE",
        "LICENSE.md",
        ".gitignore",
        ".gitattributes",
    }
)
DOCUMENTATION_MODEL_BASENAMES = frozenset({"README.md", "CHANGELOG.md", "NOTES.md"})

# Shared inputs that change packaged runtime, base image contracts, dependency
# resolution, or the protected publication path for every mapped model.
SHARED_RELEASE_IMPACT_PREFIXES = (TEMPLATE_PREFIX,)
SHARED_RELEASE_IMPACT_EXACT = frozenset(
    {
        "scripts/release-model.py",
        "scripts/model_image_repository.py",
        "scripts/ensure-release-disk-space.py",
        "scripts/register-model-release.py",
        "scripts/validate_catalog_recovery.py",
        MAPPING_PATH_RELATIVE,
        ".github/workflows/publish-model-image.yml",
    }
)

# Trees that cannot change a published inference image by themselves. Any path
# outside documentation, these roots, shared release inputs, and
# inference-models/ is an undetermined impact and must block the plan.
NO_IMPACT_PREFIXES = (
    "api-pacs/",
    "elasticsearch/",
    "nginx/",
    "ollama/",
    "orchestrator/",
    "orthanc/",
    "orthanc-pacs/",
    "postgresql/",
    "redis/",
    "tools/",
    "scripts/tests/",
    "scripts/ops/",
    ".github/ISSUE_TEMPLATE/",
    ".vscode/",
    f"{MODEL_ROOT_NAME}/tests/",
)
NO_IMPACT_EXACT = frozenset(
    {
        "Makefile",
        "pyproject.toml",
        "docker-compose.yml",
        "docker-compose-dev.yml",
        ".github/CODEOWNERS",
        ".github/dependabot.yml",
        ".github/actionlint.yaml",
        ".env.example",
        ".pre-commit-config.yaml",
        "scripts/deploy-model.sh",
        "scripts/verify-model.py",
        "scripts/benchmark-model-resources.py",
        "scripts/benchmark_concurrent_inference.py",
        "scripts/check-gpu-admission.py",
        "scripts/demo_xa_reingest.py",
        "scripts/docker-loopback-guard.sh",
        "scripts/validate_demo_dicom.py",
        "scripts/concurrent-inference.example.json",
        "scripts/requirements_concurrent_inference.txt",
        "scripts/requirements_demo_data_validation.txt",
        "scripts/requirements_demo_xa_reingest.txt",
        "scripts/plan_model_releases.py",
        "scripts/evaluate_release_eligibility.py",
        "scripts/.env.demo-xa.example",
        "scripts/.env.deploy.example",
        f"{MODEL_ROOT_NAME}/tests",
    }
)
DIFF_STATUSES_ALLOWED = frozenset({"A", "C", "D", "M", "R", "T"})
DIFF_STATUSES_FORBIDDEN = frozenset({"U", "X", "B"})
# Workflows under .github/workflows/ are no-impact except the protected publish
# path, which is listed in SHARED_RELEASE_IMPACT_EXACT above.


class PlanError(RuntimeError):
    """The release plan cannot be determined safely."""


@dataclass(frozen=True)
class ChangedPath:
    path: str
    status: str  # A, C, M, D, R, T, or "?"
    previous_path: str | None = None


@dataclass(frozen=True)
class ManifestSnapshot:
    version: str | None
    release_channel: str | None
    provenance: Mapping[str, Any] | None
    present: bool


FileReader = Callable[[str], str | None]


def run_git(
    arguments: Sequence[str],
    *,
    repository_root: Path = REPOSITORY_ROOT,
    check: bool = True,
) -> subprocess.CompletedProcess[str]:
    command = ("git", "-C", str(repository_root), *arguments)
    try:
        result = subprocess.run(
            command,
            check=False,
            capture_output=True,
            text=True,
        )
    except OSError as exc:
        raise PlanError(f"Unable to run git: {exc}") from exc
    if check and result.returncode != 0:
        detail = (result.stderr or result.stdout).strip()
        raise PlanError(f"{' '.join(command)} failed: {detail}")
    return result


def normalize_repo_path(path: str) -> str:
    normalized = PurePosixPath(path).as_posix()
    if (
        not normalized
        or normalized.startswith("/")
        or ".." in PurePosixPath(normalized).parts
    ):
        raise PlanError(f"Invalid repository path in diff: {path}")
    return normalized


def is_documentation_path(path: str) -> bool:
    if path in DOCUMENTATION_EXACT_PATHS:
        return True
    if any(path.startswith(prefix) for prefix in DOCUMENTATION_PATH_PREFIXES):
        return True
    if path.startswith(f"{MODEL_ROOT_NAME}/"):
        basename = PurePosixPath(path).name
        if basename in DOCUMENTATION_MODEL_BASENAMES:
            return True
    return False


def is_shared_release_impact_path(path: str) -> bool:
    if path in SHARED_RELEASE_IMPACT_EXACT:
        return True
    return any(path.startswith(prefix) for prefix in SHARED_RELEASE_IMPACT_PREFIXES)


def is_no_impact_path(path: str) -> bool:
    if path in NO_IMPACT_EXACT:
        return True
    if path in SHARED_RELEASE_IMPACT_EXACT or is_shared_release_impact_path(path):
        return False
    if path.startswith(".github/workflows/"):
        # Only the protected publish workflow is shared impact; other workflows
        # (unit tests, planner, verification) do not change published images.
        return True
    return any(path.startswith(prefix) for prefix in NO_IMPACT_PREFIXES)


def classify_changed_path(path: str) -> str:
    """Return documentation | no_impact | shared | model | unknown."""
    if is_documentation_path(path):
        return "documentation"
    if is_shared_release_impact_path(path):
        return "shared"
    if is_no_impact_path(path):
        return "no_impact"
    if path.startswith(f"{MODEL_ROOT_NAME}/"):
        parts = PurePosixPath(path).parts
        # A file directly under inference-models/ is not a model directory.
        if len(parts) == 2:
            return "unknown"
        return "model"
    return "unknown"


def parse_name_status_line(line: str) -> ChangedPath:
    parts = line.split("\t")
    if len(parts) < 2:
        raise PlanError(f"Unrecognized git name-status line: {line}")
    status_token = parts[0]
    status = status_token[0]
    if status in DIFF_STATUSES_FORBIDDEN:
        raise PlanError(f"Unsupported git change status {status}: {line}")
    if status not in DIFF_STATUSES_ALLOWED:
        raise PlanError(f"Unrecognized git change status {status}: {line}")
    if status == "R" or status == "C":
        if len(parts) != 3:
            raise PlanError(f"Rename/copy line must have two paths: {line}")
        return ChangedPath(
            path=normalize_repo_path(parts[2]),
            status=status,
            previous_path=normalize_repo_path(parts[1]),
        )
    if len(parts) != 2:
        raise PlanError(f"Unexpected git name-status line: {line}")
    return ChangedPath(path=normalize_repo_path(parts[1]), status=status)


def parse_name_status_z(payload: str) -> list[ChangedPath]:
    if not payload:
        return []
    parts = payload.split("\0")
    if parts and parts[-1] == "":
        parts = parts[:-1]
    changes: list[ChangedPath] = []
    index = 0
    while index < len(parts):
        status_token = parts[index]
        if not status_token:
            raise PlanError("Empty status token in git name-status -z output")
        status = status_token[0]
        if status in DIFF_STATUSES_FORBIDDEN:
            raise PlanError(f"Unsupported git change status {status}")
        if status not in DIFF_STATUSES_ALLOWED:
            raise PlanError(f"Unrecognized git change status {status}")
        if status in {"R", "C"}:
            if index + 2 >= len(parts):
                raise PlanError("Rename/copy -z record must have two paths")
            changes.append(
                ChangedPath(
                    path=normalize_repo_path(parts[index + 2]),
                    status=status,
                    previous_path=normalize_repo_path(parts[index + 1]),
                )
            )
            index += 3
            continue
        if index + 1 >= len(parts):
            raise PlanError(f"Incomplete git name-status -z record for status {status}")
        changes.append(
            ChangedPath(path=normalize_repo_path(parts[index + 1]), status=status)
        )
        index += 2
    return changes


def list_changed_paths(
    base_revision: str,
    head_revision: str,
    *,
    repository_root: Path = REPOSITORY_ROOT,
) -> list[ChangedPath]:
    result = run_git(
        (
            "diff",
            "--name-status",
            "-z",
            "--find-renames",
            "--diff-filter=ACDMRT",
            f"{base_revision}...{head_revision}",
        ),
        repository_root=repository_root,
    )
    return parse_name_status_z(result.stdout)


def git_show_text(
    revision: str,
    path: str,
    *,
    repository_root: Path = REPOSITORY_ROOT,
) -> str | None:
    result = run_git(
        ("show", f"{revision}:{path}"),
        repository_root=repository_root,
        check=False,
    )
    if result.returncode != 0:
        return None
    return result.stdout


def resolve_revision(
    revision: str,
    *,
    repository_root: Path = REPOSITORY_ROOT,
) -> str:
    if ZERO_REVISION.fullmatch(revision):
        raise PlanError(
            "Base revision is absent (all-zero SHA); release impact cannot be determined"
        )
    result = run_git(("rev-parse", "--verify", f"{revision}^{{commit}}"), repository_root=repository_root)
    resolved = result.stdout.strip()
    if not GIT_REVISION_PATTERN.fullmatch(resolved):
        raise PlanError(f"Revision did not resolve to a full commit SHA: {revision}")
    return resolved


def model_key_for_path(
    path: str,
    mapped_keys: Iterable[str],
    *,
    read_base: FileReader | None = None,
    read_head: FileReader | None = None,
) -> str | None:
    if not path.startswith(f"{MODEL_ROOT_NAME}/"):
        return None
    ranked = sorted(mapped_keys, key=len, reverse=True)
    for key in ranked:
        if path == key or path.startswith(key + "/"):
            return key

    parts = PurePosixPath(path).parts
    if len(parts) < 2:
        return None

    # Walk from the changed file up to inference-models/ and prefer the nearest
    # directory that still has a manifest in either revision.
    for length in range(len(parts), 1, -1):
        candidate = PurePosixPath(*parts[:length]).as_posix()
        if candidate == MODEL_ROOT_NAME:
            continue
        manifest = f"{candidate}/data/model_info.json"
        if read_head is not None and read_head(manifest) is not None:
            return candidate
        if read_base is not None and read_base(manifest) is not None:
            return candidate

    # Fall back only to inference-models/<X>, never a file basename or tests/.
    if len(parts) >= 2:
        return PurePosixPath(*parts[:2]).as_posix()
    return None


def load_manifest_snapshot(text: str | None) -> ManifestSnapshot:
    if text is None:
        return ManifestSnapshot(
            version=None, release_channel=None, provenance=None, present=False
        )
    try:
        payload = json.loads(text)
    except json.JSONDecodeError as exc:
        raise PlanError(f"Invalid model manifest JSON: {exc}") from exc
    if not isinstance(payload, Mapping):
        raise PlanError("Model manifest must be a JSON object")
    version = payload.get("version")
    channel = payload.get("releaseChannel")
    provenance = payload.get("provenance")
    if version is not None and not isinstance(version, str):
        raise PlanError("manifest.version must be a string when present")
    if channel is not None and not isinstance(channel, str):
        raise PlanError("manifest.releaseChannel must be a string when present")
    if provenance is not None and not isinstance(provenance, Mapping):
        raise PlanError("manifest.provenance must be an object when present")
    return ManifestSnapshot(
        version=version,
        release_channel=channel,
        provenance=dict(provenance) if provenance is not None else None,
        present=True,
    )


def parse_semver_core(version: str) -> tuple[int, int, int]:
    match = SEMVER_CORE_PATTERN.fullmatch(version)
    if match is None:
        raise PlanError(f"version must be a stable semantic version such as 1.2.3: {version}")
    return int(match.group(1)), int(match.group(2)), int(match.group(3))


def version_increased(before: str | None, after: str | None) -> bool:
    if after is None:
        return False
    after_core = parse_semver_core(after)
    if before is None:
        return True
    before_core = parse_semver_core(before)
    return after_core > before_core


def valid_weights_path(value: str) -> bool:
    # Same rules as scripts/release-model.py valid_weights_path.
    parts = value.split("/")
    return not (
        not value
        or "\\" in value
        or value.startswith("/")
        or PurePosixPath(value).as_posix() != value
        or any(part in {"", ".", ".."} for part in parts)
    )


def validate_immutable_provenance(provenance: Mapping[str, Any] | None) -> list[str]:
    if provenance is None:
        return ["missing provenance"]
    problems: list[str] = []
    fields = set(provenance)
    missing = sorted(PROVENANCE_FIELDS - fields)
    unknown = sorted(fields - PROVENANCE_FIELDS)
    if missing:
        problems.append("missing provenance fields: " + ", ".join(missing))
    if unknown:
        problems.append("unsupported provenance fields: " + ", ".join(unknown))
    if problems:
        return problems

    source_repository = provenance.get("sourceRepository")
    model_repository = provenance.get("modelRepository")
    model_revision = provenance.get("modelRevision")
    weights_path = provenance.get("weightsPath")
    weights_sha256 = provenance.get("weightsSha256")
    source_revision = provenance.get("sourceRevision")

    if not isinstance(source_repository, str) or not REPOSITORY_PATTERN.fullmatch(source_repository):
        problems.append("provenance.sourceRepository must be owner/repository")
    if not isinstance(model_repository, str) or not REPOSITORY_PATTERN.fullmatch(model_repository):
        problems.append("provenance.modelRepository must be owner/repository")
    if not isinstance(model_revision, str) or not GIT_REVISION_PATTERN.fullmatch(model_revision):
        problems.append("provenance.modelRevision must be a 40-character lowercase Git SHA")
    if not isinstance(weights_path, str) or not valid_weights_path(weights_path):
        problems.append("provenance.weightsPath must be a normalized relative POSIX path")
    if not isinstance(weights_sha256, str) or not SHA256_PATTERN.fullmatch(weights_sha256):
        problems.append("provenance.weightsSha256 must be a 64-character lowercase SHA-256")
    if source_revision is not None and (
        not isinstance(source_revision, str) or not GIT_REVISION_PATTERN.fullmatch(source_revision)
    ):
        problems.append("provenance.sourceRevision must be null or a full lowercase Git SHA")
    return problems


def classify_model_decision(
    *,
    model_directory: str,
    image_repository: str | None,
    mapped: bool,
    removed: bool,
    head: ManifestSnapshot,
    base: ManifestSnapshot,
    reasons: Sequence[str],
    changed_inputs: Sequence[str],
    auto_publish_enabled: bool,
    unit_tests_verified: bool,
) -> dict[str, Any]:
    entry: dict[str, Any] = {
        "modelDirectory": model_directory,
        "imageRepository": image_repository,
        "reasons": sorted(set(reasons)),
        "changedInputs": sorted(set(changed_inputs)),
        "baseVersion": base.version,
        "headVersion": head.version,
        "publish": False,
    }

    if removed:
        entry["decision"] = "removed"
        entry["blockingIssues"] = ["model directory was deleted or renamed away"]
        return entry

    if head.release_channel == LOCAL_RELEASE_CHANNEL:
        entry["decision"] = "excluded_local"
        entry["blockingIssues"] = ['releaseChannel is "local"']
        return entry

    if not mapped or image_repository is None:
        entry["decision"] = "excluded_unmapped"
        entry["blockingIssues"] = ["model directory is not in the approved repository map"]
        return entry

    if not head.present:
        entry["decision"] = "invalid_manifest"
        entry["blockingIssues"] = ["head model_info.json is missing"]
        return entry

    blocking: list[str] = []
    if head.release_channel is not None:
        blocking.append('releaseChannel must be "local" when set')

    try:
        bumped = version_increased(base.version, head.version)
    except PlanError as exc:
        bumped = False
        blocking.append(str(exc))

    if not bumped:
        blocking.append("reviewed semantic version bump is required")

    provenance_problems = validate_immutable_provenance(head.provenance)
    blocking.extend(provenance_problems)

    if blocking:
        if any("version bump" in item for item in blocking) and not provenance_problems:
            entry["decision"] = "needs_version_bump"
        elif provenance_problems and bumped:
            entry["decision"] = "needs_immutable_inputs"
        else:
            entry["decision"] = "blocked"
        entry["blockingIssues"] = blocking
        return entry

    if auto_publish_enabled and not unit_tests_verified:
        entry["decision"] = "needs_test_evidence"
        entry["blockingIssues"] = [
            "unit test evidence for this revision is missing or skipped; "
            "publication cannot proceed silently"
        ]
        return entry

    if auto_publish_enabled and unit_tests_verified:
        entry["decision"] = "publish_eligible"
        entry["publish"] = True
        entry["blockingIssues"] = []
        return entry

    entry["decision"] = "review_ready"
    entry["blockingIssues"] = [
        "automatic publication is disabled until B2–B4 are integrated; "
        "use the protected manual Publish inference model image workflow"
    ]
    return entry


def empty_plan(
    *,
    base_revision: str,
    head_revision: str,
    auto_publish_enabled: bool,
    unit_tests_verified: bool,
    outcome: str,
    summary: str,
    unknown_paths: Sequence[str] | None = None,
) -> dict[str, Any]:
    return {
        "schemaVersion": SCHEMA_VERSION,
        "baseRevision": base_revision,
        "headRevision": head_revision,
        "autoPublishEnabled": auto_publish_enabled,
        "unitTestsVerified": unit_tests_verified,
        "outcome": outcome,
        "summary": summary,
        "sharedImpact": False,
        "sharedInputs": [],
        "unknownPaths": sorted(set(unknown_paths or ())),
        "models": [],
        "publishMatrix": [],
        "reviewRequired": [],
        "blocked": [],
    }


def build_release_plan(
    changed_paths: Sequence[ChangedPath],
    *,
    base_revision: str,
    head_revision: str,
    mapping: Mapping[str, str],
    read_base: FileReader,
    read_head: FileReader,
    auto_publish_enabled: bool = False,
    unit_tests_verified: bool = False,
) -> dict[str, Any]:
    if ZERO_REVISION.fullmatch(base_revision) or not base_revision:
        raise PlanError(
            "Base revision is absent; release impact cannot be determined"
        )
    if not head_revision:
        raise PlanError("Head revision is required")

    mapped_keys = set(mapping)
    shared_impact = False
    shared_inputs: list[str] = []
    unknown_paths: list[str] = []
    per_model_inputs: dict[str, set[str]] = {}
    per_model_reasons: dict[str, set[str]] = {}
    removed_models: set[str] = set()
    pending_cross_model_moves: dict[str, str] = {}
    renamed_from: dict[str, str] = {}
    saw_impactful_path = False

    def resolve_key(path: str | None) -> str | None:
        if path is None:
            return None
        return model_key_for_path(
            path,
            mapped_keys,
            read_base=read_base,
            read_head=read_head,
        )

    def path_classes(change: ChangedPath) -> set[str]:
        classes = {classify_changed_path(change.path)}
        if change.previous_path is not None:
            classes.add(classify_changed_path(change.previous_path))
        return classes

    for change in changed_paths:
        classes = path_classes(change)
        if classes <= {"documentation", "no_impact"}:
            continue

        saw_impactful_path = True

        if "unknown" in classes:
            unknown_paths.append(change.path)
            if change.previous_path is not None:
                unknown_paths.append(change.previous_path)
            continue

        if "shared" in classes:
            shared_impact = True
            shared_inputs.append(change.path)
            continue

        if "model" not in classes:
            # documentation/no_impact already filtered; shared/unknown handled.
            unknown_paths.append(change.path)
            continue

        path_key = resolve_key(change.path)
        previous_key = resolve_key(change.previous_path)
        candidates = [key for key in (path_key, previous_key) if key is not None]
        if change.path.startswith(f"{MODEL_ROOT_NAME}/") and not candidates:
            raise PlanError(
                f"Unable to attribute changed path to a model directory: {change.path}"
            )

        for candidate in candidates:
            per_model_inputs.setdefault(candidate, set()).add(change.path)
            per_model_reasons.setdefault(candidate, set()).add("model_inputs_changed")

        if (
            change.status == "R"
            and previous_key
            and path_key
            and previous_key != path_key
        ):
            # Defer whole-model rename classification until source contract files
            # are confirmed gone; a helper move must not mark the source removed.
            pending_cross_model_moves[path_key] = previous_key

    if unknown_paths:
        unique_unknown = sorted(set(unknown_paths))
        return empty_plan(
            base_revision=base_revision,
            head_revision=head_revision,
            auto_publish_enabled=auto_publish_enabled,
            unit_tests_verified=unit_tests_verified,
            outcome="blocked",
            summary=(
                "Release impact cannot be determined for one or more changed paths; "
                "publication must not proceed"
            ),
            unknown_paths=unique_unknown,
        )

    if not saw_impactful_path:
        return empty_plan(
            base_revision=base_revision,
            head_revision=head_revision,
            auto_publish_enabled=auto_publish_enabled,
            unit_tests_verified=unit_tests_verified,
            outcome="noop",
            summary="No publishable model inputs changed; nothing to publish",
        )

    affected_keys = set(per_model_inputs)
    if shared_impact:
        affected_keys.update(mapped_keys)

    # Detect whole-directory deletions for models whose contract files vanished.
    for key in list(affected_keys):
        head_manifest = read_head(f"{key}/data/model_info.json")
        head_dockerfile = read_head(f"{key}/Dockerfile")
        head_local_dockerfile = read_head(f"{key}/Dockerfile.local")
        if (
            head_manifest is None
            and head_dockerfile is None
            and head_local_dockerfile is None
        ):
            removed_models.add(key)

    for destination, source in pending_cross_model_moves.items():
        if source in removed_models:
            renamed_from[destination] = source
            per_model_reasons.setdefault(destination, set()).add("renamed")
            per_model_reasons.setdefault(source, set()).add("renamed_away")

    models: list[dict[str, Any]] = []
    for key in sorted(affected_keys | removed_models):
        reasons = set(per_model_reasons.get(key, set()))
        inputs = set(per_model_inputs.get(key, set()))
        if shared_impact:
            reasons.add("shared_runtime_or_release_inputs")
            inputs.update(shared_inputs)
        if key in renamed_from:
            reasons.add("renamed")
        mapped = key in mapping
        image_repository = mapping.get(key)
        head = load_manifest_snapshot(read_head(f"{key}/data/model_info.json"))
        base = load_manifest_snapshot(read_base(f"{key}/data/model_info.json"))
        if key in renamed_from and not base.present:
            base = load_manifest_snapshot(
                read_base(f"{renamed_from[key]}/data/model_info.json")
            )
        models.append(
            classify_model_decision(
                model_directory=key,
                image_repository=image_repository,
                mapped=mapped,
                removed=key in removed_models,
                head=head,
                base=base,
                reasons=sorted(reasons) or ["model_inputs_changed"],
                changed_inputs=sorted(inputs),
                auto_publish_enabled=auto_publish_enabled,
                unit_tests_verified=unit_tests_verified,
            )
        )

    publish_matrix = [
        {
            "modelDirectory": model["modelDirectory"],
            "imageRepository": model["imageRepository"],
            "version": model["headVersion"],
            "sourceRevision": head_revision,
        }
        for model in models
        if model.get("publish")
    ]
    review_required = [
        model
        for model in models
        if model["decision"]
        in {
            "review_ready",
            "needs_version_bump",
            "needs_immutable_inputs",
            "needs_test_evidence",
        }
    ]
    blocked = [
        model
        for model in models
        if model["decision"]
        in {
            "blocked",
            "needs_version_bump",
            "needs_immutable_inputs",
            "needs_test_evidence",
            "invalid_manifest",
            "removed",
        }
        or (
            model["decision"] == "excluded_unmapped"
            and "model_inputs_changed" in model["reasons"]
        )
    ]

    if any(
        model["decision"]
        in {
            "needs_version_bump",
            "needs_immutable_inputs",
            "needs_test_evidence",
            "blocked",
            "invalid_manifest",
        }
        for model in models
    ):
        outcome = "blocked"
        if any(model["decision"] == "needs_test_evidence" for model in models):
            summary = (
                "Unit test evidence is missing or skipped for affected models; "
                "publication must not proceed silently"
            )
        else:
            summary = (
                "Affected models are missing a reviewed version bump and/or immutable "
                "source inputs; publication must not proceed"
            )
    elif publish_matrix:
        outcome = "publish"
        summary = f"{len(publish_matrix)} model(s) are eligible for protected publication"
    elif any(model["decision"] == "review_ready" for model in models):
        outcome = "review"
        summary = (
            f"{sum(1 for model in models if model['decision'] == 'review_ready')} "
            "model(s) are ready for reviewed manual publication "
            "(automatic publication remains disabled)"
        )
    elif models:
        outcome = "review"
        summary = "Changes touched models that are excluded from publication"
    else:
        outcome = "noop"
        summary = "No publishable models were affected"

    return {
        "schemaVersion": SCHEMA_VERSION,
        "baseRevision": base_revision,
        "headRevision": head_revision,
        "autoPublishEnabled": auto_publish_enabled,
        "unitTestsVerified": unit_tests_verified,
        "outcome": outcome,
        "summary": summary,
        "sharedImpact": shared_impact,
        "sharedInputs": sorted(set(shared_inputs)),
        "unknownPaths": [],
        "models": models,
        "publishMatrix": publish_matrix,
        "reviewRequired": [
            {
                "modelDirectory": model["modelDirectory"],
                "decision": model["decision"],
                "version": model["headVersion"],
                "imageRepository": model["imageRepository"],
                "blockingIssues": model.get("blockingIssues", []),
            }
            for model in review_required
        ],
        "blocked": [
            {
                "modelDirectory": model["modelDirectory"],
                "decision": model["decision"],
                "blockingIssues": model.get("blockingIssues", []),
            }
            for model in blocked
            if model["decision"]
            in {
                "blocked",
                "needs_version_bump",
                "needs_immutable_inputs",
                "needs_test_evidence",
                "invalid_manifest",
            }
        ],
    }


def plan_from_git(
    base_revision: str,
    head_revision: str,
    *,
    repository_root: Path = REPOSITORY_ROOT,
    mapping_path: Path = DEFAULT_MAPPING_PATH,
    auto_publish_enabled: bool = False,
    unit_tests_verified: bool = False,
) -> dict[str, Any]:
    base_sha = resolve_revision(base_revision, repository_root=repository_root)
    head_sha = resolve_revision(head_revision, repository_root=repository_root)
    ancestry = run_git(
        ("merge-base", "--is-ancestor", base_sha, head_sha),
        repository_root=repository_root,
        check=False,
    )
    if ancestry.returncode != 0:
        raise PlanError(
            f"Base revision {base_sha} is not an ancestor of head {head_sha}; "
            "refusing to plan from an obsolete or unrelated commit range"
        )
    mapping = load_repository_mapping(mapping_path)
    changed = list_changed_paths(base_sha, head_sha, repository_root=repository_root)

    def read_base(path: str) -> str | None:
        return git_show_text(base_sha, path, repository_root=repository_root)

    def read_head(path: str) -> str | None:
        return git_show_text(head_sha, path, repository_root=repository_root)

    return build_release_plan(
        changed,
        base_revision=base_sha,
        head_revision=head_sha,
        mapping=mapping,
        read_base=read_base,
        read_head=read_head,
        auto_publish_enabled=auto_publish_enabled,
        unit_tests_verified=unit_tests_verified,
    )


def render_summary(plan: Mapping[str, Any]) -> str:
    lines = [
        "## Model release plan",
        "",
        f"- Outcome: `{plan['outcome']}`",
        f"- Base: `{plan['baseRevision']}`",
        f"- Head: `{plan['headRevision']}`",
        f"- Automatic publication enabled: `{plan['autoPublishEnabled']}`",
        f"- Shared impact: `{plan['sharedImpact']}`",
        f"- Summary: {plan['summary']}",
        "",
    ]
    producer = plan.get("eligibilityProducer")
    if producer:
        lines.append(
            f"- Eligibility producer: event=`{producer.get('eventName')}` "
            f"run=`{producer.get('runId')}` attempt=`{producer.get('runAttempt')}` "
            f"workflow=`{producer.get('workflowFile') or producer.get('workflowPath')}`"
        )
        lines.append("")
    unknown_paths = plan.get("unknownPaths") or []
    if unknown_paths:
        lines.append("### Undetermined impact paths")
        lines.append("")
        for path in unknown_paths:
            lines.append(f"- `{path}`")
        lines.append("")
    models = plan.get("models") or []
    if not models:
        lines.append("No models were selected.")
        return "\n".join(lines) + "\n"

    lines.append("| Model | Decision | Version | Repository | Reasons |")
    lines.append("| --- | --- | --- | --- | --- |")
    for model in models:
        reasons = ", ".join(model.get("reasons") or [])
        lines.append(
            "| `{directory}` | `{decision}` | `{version}` | `{repository}` | {reasons} |".format(
                directory=model["modelDirectory"],
                decision=model["decision"],
                version=model.get("headVersion") or "",
                repository=model.get("imageRepository") or "",
                reasons=reasons or "—",
            )
        )
    blocked = plan.get("blocked") or []
    if blocked:
        lines.extend(["", "### Blocking issues", ""])
        for item in blocked:
            issues = "; ".join(item.get("blockingIssues") or [])
            lines.append(f"- `{item['modelDirectory']}` ({item['decision']}): {issues}")
    review = plan.get("reviewRequired") or []
    if review:
        lines.extend(["", "### Review list", ""])
        for item in review:
            lines.append(
                f"- `{item['modelDirectory']}` → `{item['decision']}` "
                f"(version {item.get('version') or 'n/a'})"
            )
    return "\n".join(lines) + "\n"


def write_json(path: Path, payload: Mapping[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def _load_eligibility_module():
    try:
        from scripts.evaluate_release_eligibility import (
            eligibility_accepts_for_planner,
            eligibility_proves_publish,
            load_json,
        )
    except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent.
        from evaluate_release_eligibility import (
            eligibility_accepts_for_planner,
            eligibility_proves_publish,
            load_json,
        )
    return eligibility_accepts_for_planner, eligibility_proves_publish, load_json


def load_eligibility_evidence(path: Path) -> dict[str, Any]:
    _, _, load_json = _load_eligibility_module()
    try:
        return load_json(path)
    except Exception as exc:
        raise PlanError(f"Unable to load eligibility evidence: {exc}") from exc


def resolve_eligibility_for_plan(
    *,
    head_revision: str,
    eligibility_evidence_path: Path | None,
    allow_auto_publish: bool,
    models: Sequence[Mapping[str, Any]] | None = None,
) -> tuple[dict[str, Any] | None, dict[str, bool]]:
    """Load B2 evidence and score each model/version.

    ``--allow-auto-publish`` cannot unlock publication until a trusted behavior
    job exists and B3 signs the evidence. Caller-asserted Unit-tests flags are
    ignored: plans never report unitTestsVerified=true from CLI flags.
    """
    if allow_auto_publish:
        raise PlanError(
            "automatic publication cannot be unlocked yet: B2 verdict stays below "
            "eligible until a trusted behavior job exists and B3 signs the "
            "eligibility evidence; the planner's producer check is advisory "
            "(self-declared fields) until B3 signing, and auto-publish stays locked"
        )
    if eligibility_evidence_path is None:
        return None, {}

    accepts, proves_publish, _ = _load_eligibility_module()
    evidence = load_eligibility_evidence(eligibility_evidence_path)
    head = head_revision.lower()
    if not GIT_REVISION_PATTERN.fullmatch(head):
        head = head_revision

    # Publish unlock is impossible in B2.
    if proves_publish(evidence, head_revision=head):
        raise PlanError("internal error: B2 eligibility must not prove publish")

    per_model: dict[str, bool] = {}
    for model in models or ():
        key = str(model.get("modelDirectory") or "")
        model_id = None
        version = model.get("headVersion")
        # model id is not always on the plan entry; match by version when present.
        accepted = accepts(
            evidence,
            head_revision=head,
            model_id=model_id,
            version=version if isinstance(version, str) else None,
        )
        if key:
            per_model[key] = accepted
    # Also record a head-level acceptance for CI-only evidence.
    per_model["*"] = accepts(evidence, head_revision=head)
    return evidence, per_model


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True, help="Exclusive base Git revision")
    parser.add_argument("--head", default="HEAD", help="Inclusive head Git revision")
    parser.add_argument(
        "--mapping",
        default=str(DEFAULT_MAPPING_PATH),
        help="Approved model-directory to image-repository map",
    )
    parser.add_argument(
        "--repository-root",
        default=str(REPOSITORY_ROOT),
        help="Git repository root",
    )
    parser.add_argument(
        "--json",
        dest="json_path",
        help="Write the release plan JSON to this path",
    )
    parser.add_argument(
        "--summary",
        dest="summary_path",
        help="Write a Markdown summary to this path",
    )
    parser.add_argument(
        "--eligibility-evidence",
        dest="eligibility_evidence",
        help=(
            "B2 model-release-eligibility JSON produced by a master push of "
            "evaluate-release-eligibility.yml (or later B3-signed). Recorded per "
            "model/version; cannot unlock --allow-auto-publish in B2."
        ),
    )
    parser.add_argument(
        "--allow-auto-publish",
        action="store_true",
        help=(
            "Rejected until trusted behavior + B3 signing exist. Kept for CLI "
            "compatibility; currently always errors."
        ),
    )
    parser.add_argument(
        "--unit-tests-verified",
        action="store_true",
        help=argparse.SUPPRESS,  # Ignored; never printed as verified.
    )
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        # Caller-asserted Unit-tests flags are ignored; never unlock auto-publish.
        plan = plan_from_git(
            args.base,
            args.head,
            repository_root=Path(args.repository_root),
            mapping_path=Path(args.mapping),
            auto_publish_enabled=False,
            unit_tests_verified=False,
        )
        head_sha = plan["headRevision"]
        evidence, per_model = resolve_eligibility_for_plan(
            head_revision=head_sha,
            eligibility_evidence_path=(
                Path(args.eligibility_evidence) if args.eligibility_evidence else None
            ),
            allow_auto_publish=args.allow_auto_publish,
            models=plan.get("models") or [],
        )
        plan["unitTestsVerified"] = False
        plan["autoPublishEnabled"] = False
        if evidence is not None:
            plan["eligibilityProducer"] = evidence.get("producer")
            plan["eligibilityVerdict"] = evidence.get("verdict")
            plan["eligibilityCiVerified"] = bool(evidence.get("ciVerified"))
            for model in plan.get("models") or []:
                key = model.get("modelDirectory")
                model["eligibilityCiVerified"] = bool(
                    per_model.get(key, per_model.get("*"))
                )
    except (PlanError, ModelImageRepositoryError) as exc:
        print(f"[plan-model-releases] ERROR: {exc}", file=sys.stderr)
        return 2

    serialized = json.dumps(plan, indent=2, sort_keys=True) + "\n"
    if args.json_path:
        write_json(Path(args.json_path), plan)
        print(f"[plan-model-releases] Wrote plan: {args.json_path}")
    else:
        print(serialized, end="")

    summary = render_summary(plan)
    if args.summary_path:
        summary_path = Path(args.summary_path)
        summary_path.parent.mkdir(parents=True, exist_ok=True)
        summary_path.write_text(summary, encoding="utf-8")
        print(f"[plan-model-releases] Wrote summary: {args.summary_path}")
    else:
        print(summary, file=sys.stderr)

    if plan["outcome"] == "blocked":
        print(
            "[plan-model-releases] ERROR: release plan is blocked; "
            "missing bumps or immutable inputs cannot publish silently",
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
