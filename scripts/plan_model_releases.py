#!/usr/bin/env python3
"""Plan which publishable PACS-AI models are affected by a reviewed merge.

Credential-free. Compares an exact before/after revision range, classifies
changed inputs, and emits a deterministic review plan. Automatic publication
stays disabled until B2–B4; this planner never edits versions or selects a
caller-chosen registry.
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

# Shared inputs that change the packaged runtime or release packaging for every
# mapped model. Mapping-only edits are not treated as a global rebuild signal.
SHARED_RELEASE_IMPACT_PREFIXES = (TEMPLATE_PREFIX,)
SHARED_RELEASE_IMPACT_EXACT = frozenset(
    {
        # Packaging/label contracts apply to every official image rebuild.
        "scripts/release-model.py",
    }
)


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


def parse_name_status_line(line: str) -> ChangedPath:
    parts = line.split("\t")
    if len(parts) < 2:
        raise PlanError(f"Unrecognized git name-status line: {line}")
    status_token = parts[0]
    status = status_token[0]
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
            "--find-renames",
            "--diff-filter=ACMRD",
            f"{base_revision}...{head_revision}",
        ),
        repository_root=repository_root,
    )
    lines = [line for line in result.stdout.splitlines() if line.strip()]
    return [parse_name_status_line(line) for line in lines]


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

    # Fall back to a nested family directory when present, else one level under
    # inference-models/.
    if len(parts) >= 3:
        return PurePosixPath(*parts[:3]).as_posix()
    return PurePosixPath(*parts[:2]).as_posix()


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
    if not isinstance(weights_path, str) or not weights_path or "\\" in weights_path:
        problems.append("provenance.weightsPath must be a normalized relative POSIX path")
    elif PurePosixPath(weights_path).as_posix() != weights_path or weights_path.startswith("/"):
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

    if auto_publish_enabled:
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


def build_release_plan(
    changed_paths: Sequence[ChangedPath],
    *,
    base_revision: str,
    head_revision: str,
    mapping: Mapping[str, str],
    read_base: FileReader,
    read_head: FileReader,
    auto_publish_enabled: bool = False,
) -> dict[str, Any]:
    if ZERO_REVISION.fullmatch(base_revision) or not base_revision:
        raise PlanError(
            "Base revision is absent; release impact cannot be determined"
        )
    if not head_revision:
        raise PlanError("Head revision is required")

    non_doc_paths = [
        change
        for change in changed_paths
        if not (
            is_documentation_path(change.path)
            and (change.previous_path is None or is_documentation_path(change.previous_path))
        )
    ]
    if not non_doc_paths:
        return {
            "schemaVersion": SCHEMA_VERSION,
            "baseRevision": base_revision,
            "headRevision": head_revision,
            "autoPublishEnabled": auto_publish_enabled,
            "outcome": "noop",
            "summary": "Documentation-only change; nothing to publish",
            "sharedImpact": False,
            "models": [],
            "publishMatrix": [],
            "reviewRequired": [],
            "blocked": [],
        }

    mapped_keys = set(mapping)
    shared_impact = False
    shared_inputs: list[str] = []
    per_model_inputs: dict[str, set[str]] = {}
    per_model_reasons: dict[str, set[str]] = {}
    removed_models: set[str] = set()
    renamed_from: dict[str, str] = {}

    def resolve_key(path: str | None) -> str | None:
        if path is None:
            return None
        return model_key_for_path(
            path,
            mapped_keys,
            read_base=read_base,
            read_head=read_head,
        )

    for change in non_doc_paths:
        if is_shared_release_impact_path(change.path) or (
            change.previous_path is not None
            and is_shared_release_impact_path(change.previous_path)
        ):
            shared_impact = True
            shared_inputs.append(change.path)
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
            if (
                change.status == "R"
                and previous_key
                and path_key
                and previous_key != path_key
                and candidate == path_key
            ):
                removed_models.add(previous_key)
                renamed_from[path_key] = previous_key
                per_model_reasons.setdefault(path_key, set()).add("renamed")
                per_model_reasons.setdefault(previous_key, set()).add("renamed_away")
            else:
                per_model_reasons.setdefault(candidate, set()).add("model_inputs_changed")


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
        if model["decision"] in {"review_ready", "needs_version_bump", "needs_immutable_inputs"}
    ]
    blocked = [
        model
        for model in models
        if model["decision"]
        in {
            "blocked",
            "needs_version_bump",
            "needs_immutable_inputs",
            "invalid_manifest",
            "removed",
        }
        or (
            model["decision"] == "excluded_unmapped"
            and "model_inputs_changed" in model["reasons"]
        )
    ]

    if any(
        model["decision"] in {"needs_version_bump", "needs_immutable_inputs", "blocked", "invalid_manifest"}
        for model in models
    ):
        outcome = "blocked"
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
        "outcome": outcome,
        "summary": summary,
        "sharedImpact": shared_impact,
        "sharedInputs": sorted(set(shared_inputs)),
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
        "--allow-auto-publish",
        action="store_true",
        help=(
            "Permit publishMatrix entries when models are otherwise eligible. "
            "Default is off until B2–B4 are integrated."
        ),
    )
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        plan = plan_from_git(
            args.base,
            args.head,
            repository_root=Path(args.repository_root),
            mapping_path=Path(args.mapping),
            auto_publish_enabled=args.allow_auto_publish,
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
