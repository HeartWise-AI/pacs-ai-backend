#!/usr/bin/env python3
"""Build and publish a provenance-aware PACS-AI release or candidate image."""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
import uuid
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, replace
from datetime import datetime, timezone
from pathlib import Path, PurePosixPath
from typing import Any

try:
    from scripts import report_chain, same_outputs
    from scripts.model_image_repository import (
        DEFAULT_MAPPING_PATH,
        ModelImageRepositoryError,
        resolve_image_repository,
    )
except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent, to sys.path.
    import report_chain
    import same_outputs
    from model_image_repository import (
        DEFAULT_MAPPING_PATH,
        ModelImageRepositoryError,
        resolve_image_repository,
    )

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
ALLOWED_EXECUTABLES = frozenset({"docker", "git"})
GIT_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
REPOSITORY_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$")
SHA256_PATTERN = re.compile(r"^[0-9a-f]{64}$")
SEMVER_PATTERN = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?"
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
)
DOCKER_TAG_PATTERN = re.compile(r"^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$")
IMAGE_REPOSITORY_PATTERN = re.compile(
    r"^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+$"
)
DIGEST_PATTERN = re.compile(r"sha256:[0-9a-f]{64}")
SOURCE_BRANCH_PATTERN = re.compile(
    r"^[A-Za-z0-9](?:[A-Za-z0-9._/-]{0,253}[A-Za-z0-9._-])?$"
)

RELEASE_CHANNEL = "release"
CANDIDATE_CHANNEL = "candidate"
LOCAL_CHANNEL = "local"

PROVENANCE_FIELDS = {
    "sourceRepository",
    "sourceRevision",
    "modelRepository",
    "modelRevision",
    "weightsPath",
    "weightsSha256",
}
PROVENANCE_BUILD_ARGS = {
    "PACS_AI_SOURCE_REPOSITORY",
    "PACS_AI_SOURCE_REVISION",
    "PACS_AI_MODEL_VERSION",
    "PACS_AI_MODEL_REPOSITORY",
    "PACS_AI_MODEL_REVISION",
    "PACS_AI_WEIGHTS_PATH",
    "PACS_AI_WEIGHTS_SHA256",
}
DOWNLOADER_ARGUMENTS = {
    "--repository": "PACS_AI_MODEL_REPOSITORY",
    "--revision": "PACS_AI_MODEL_REVISION",
    "--weights-path": "PACS_AI_WEIGHTS_PATH",
    "--weights-sha256": "PACS_AI_WEIGHTS_SHA256",
}


class ReleaseError(RuntimeError):
    """A release preflight, build, or verification failure."""


@dataclass(frozen=True)
class ReleaseMetadata:
    model_id: str
    model_name: str
    version: str
    source_repository: str
    source_revision: str
    model_repository: str
    model_revision: str
    weights_path: str
    weights_sha256: str
    same_outputs_as: dict[str, str] | None = None
    channel: str = RELEASE_CHANNEL
    base_version: str | None = None
    source_branch: str | None = None
    pull_request: int | None = None
    workflow_run: str | None = None

    @property
    def provenance(self) -> dict[str, Any]:
        provenance: dict[str, Any] = {
            "sourceRepository": self.source_repository,
            "sourceRevision": self.source_revision,
            "modelRepository": self.model_repository,
            "modelRevision": self.model_revision,
            "weightsPath": self.weights_path,
            "weightsSha256": self.weights_sha256,
        }
        if self.same_outputs_as is not None:
            provenance["sameOutputsAs"] = self.same_outputs_as
        return provenance

    @property
    def labels(self) -> dict[str, str]:
        labels = {
            "org.opencontainers.image.title": self.model_name,
            "org.opencontainers.image.version": self.version,
            "org.opencontainers.image.revision": self.source_revision,
            "org.opencontainers.image.source": (f"https://github.com/{self.source_repository}"),
            "ai.heartwise.model.repository": self.model_repository,
            "ai.heartwise.model.revision": self.model_revision,
            "ai.heartwise.model.weights.path": self.weights_path,
            "ai.heartwise.model.weights.sha256": self.weights_sha256,
            "ai.heartwise.release.channel": self.channel,
            "ai.heartwise.release.base-version": self.base_version or self.version,
        }
        if self.source_branch is not None:
            labels["ai.heartwise.source.branch"] = self.source_branch
        if self.pull_request is not None:
            labels["ai.heartwise.source.pull-request"] = str(self.pull_request)
        return labels

    @property
    def build_args(self) -> dict[str, str]:
        return {
            "PACS_AI_SOURCE_REPOSITORY": self.source_repository,
            "PACS_AI_SOURCE_REVISION": self.source_revision,
            "PACS_AI_MODEL_VERSION": self.version,
            "PACS_AI_MODEL_REPOSITORY": self.model_repository,
            "PACS_AI_MODEL_REVISION": self.model_revision,
            "PACS_AI_WEIGHTS_PATH": self.weights_path,
            "PACS_AI_WEIGHTS_SHA256": self.weights_sha256,
        }


def log(message: str) -> None:
    print(f"[release] {message}", flush=True)


def run_command(
    command: Sequence[str],
    *,
    check: bool = True,
    cwd: Path = REPOSITORY_ROOT,
    capture_output: bool = True,
) -> subprocess.CompletedProcess[str]:
    if not command or command[0] not in ALLOWED_EXECUTABLES:
        executable = command[0] if command else "<empty>"
        raise ReleaseError(f"Release commands cannot execute {executable!r}")

    try:
        # The executable is allowlisted above and arguments never pass through a shell.
        result = subprocess.run(  # nosec B603
            list(command),
            cwd=cwd,
            text=True,
            capture_output=capture_output,
            check=False,
            shell=False,
        )
    except OSError as exc:
        raise ReleaseError(f"Could not execute {command[0]}: {exc}") from exc
    if check and result.returncode != 0:
        detail = (result.stderr or result.stdout or "").strip()
        raise ReleaseError(detail or f"Command failed with exit code {result.returncode}")
    return result


def git_output(*arguments: str) -> str:
    return run_command(("git", *arguments)).stdout.strip()


def require_clean_worktree() -> None:
    dirty = git_output("status", "--porcelain", "--untracked-files=all")
    if dirty:
        raise ReleaseError(
            "Cannot stamp source provenance from a dirty Git worktree; "
            "commit or stash tracked and untracked changes first"
        )


def resolve_source_revision() -> str:
    revision = git_output("rev-parse", "HEAD")
    if not GIT_REVISION_PATTERN.fullmatch(revision):
        raise ReleaseError("Git HEAD did not resolve to a full lowercase commit SHA")
    return revision


def resolve_source_repository() -> str:
    remote = git_output("remote", "get-url", "origin")
    patterns = (
        r"^https://github\.com/(?P<repository>[^/]+/[^/]+?)(?:\.git)?$",
        r"^ssh://git@github\.com/(?P<repository>[^/]+/[^/]+?)(?:\.git)?$",
        r"^git@github\.com:(?P<repository>[^/]+/[^/]+?)(?:\.git)?$",
    )
    for pattern in patterns:
        match = re.fullmatch(pattern, remote)
        if match:
            return match.group("repository")
    raise ReleaseError("Git origin must identify a GitHub owner/repository")


def require_merged_source(revision: str) -> None:
    result = run_command(
        ("git", "merge-base", "--is-ancestor", revision, "origin/master"),
        check=False,
    )
    if result.returncode != 0:
        raise ReleaseError(
            "Published images must be built from a commit reachable from origin/master"
        )


def require_string(value: Any, field: str) -> str:
    if not isinstance(value, str) or not value:
        raise ReleaseError(f"{field} must be a non-empty string")
    return value


def valid_weights_path(value: str) -> bool:
    parts = value.split("/")
    return not (
        not value
        or "\\" in value
        or value.startswith("/")
        or PurePosixPath(value).as_posix() != value
        or any(part in {"", ".", ".."} for part in parts)
    )


def refuse_local_only_manifest(manifest: Mapping[str, Any]) -> None:
    channel = manifest.get("releaseChannel")
    if channel == LOCAL_CHANNEL:
        raise ReleaseError(
            'Local-only model (releaseChannel="local") cannot be built or published '
            "with release-model.py"
        )
    if channel is not None:
        raise ReleaseError('releaseChannel must be "local" when set')


DEPRECATED_FIELD = "deprecated"
DEPRECATED_KEYS = ("since", "replacedBy", "reason")
_DEPRECATED_SINCE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")


def misspelled_deprecation_keys(manifest: Mapping[str, Any]) -> list[str]:
    """Top-level manifest keys that look like ``deprecated`` and are not it: read as "current" otherwise."""
    return sorted(
        str(key) for key in manifest
        if key != DEPRECATED_FIELD and isinstance(key, str) and "deprecat" in key.lower()
    )


def deprecation_entry(manifest: Mapping[str, Any]) -> dict[str, str] | None:
    """The ``deprecated`` entry of a manifest, checked: {since: YYYY-MM-DD, replacedBy, reason}. None when the key is
    absent (a current model). A key that is present is never "current": null, true or a malformed entry is an error."""
    misspelled = misspelled_deprecation_keys(manifest)
    if misspelled:
        raise ReleaseError(f"{', '.join(misspelled)}: not a manifest key; the key is {DEPRECATED_FIELD}")
    if DEPRECATED_FIELD not in manifest:
        return None
    entry = manifest[DEPRECATED_FIELD]
    if not isinstance(entry, dict):
        raise ReleaseError(
            f"{DEPRECATED_FIELD} must be an object with {', '.join(DEPRECATED_KEYS)}; leave it out (not null) for a current model"
        )
    unknown = sorted(str(key) for key in set(entry) - set(DEPRECATED_KEYS))
    if unknown:
        raise ReleaseError(f"{DEPRECATED_FIELD} has unknown keys: {', '.join(unknown)}")
    for key in DEPRECATED_KEYS:
        value = entry.get(key)
        if not isinstance(value, str) or not value or value.strip() != value:
            raise ReleaseError(f"{DEPRECATED_FIELD}.{key} must be a non-empty text")
    since = entry["since"]
    try:
        valid = bool(_DEPRECATED_SINCE.fullmatch(since)) and bool(datetime.strptime(since, "%Y-%m-%d"))
    except ValueError:
        valid = False
    if not valid:
        raise ReleaseError(f"{DEPRECATED_FIELD}.since must be a date written YYYY-MM-DD, got {since!r}")
    if entry["replacedBy"] in (manifest.get("modelName"), manifest.get("modelId")):
        raise ReleaseError(f"{DEPRECATED_FIELD}.replacedBy names the model itself")
    return dict(entry)


def refuse_deprecated_model(model_dir: Path, allow_deprecated: bool = False) -> str | None:
    """A model with ``deprecated`` in its manifest is not built or published, unless forced (a security rebuild of a
    model a site still runs). The entry is validated either way: forcing does not publish a malformed one. Returns the
    notice to log when forced, None for a current model."""
    try:
        manifest = json.loads((model_dir / "data" / "model_info.json").read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return None  # load_release_metadata reports an unreadable manifest
    if not isinstance(manifest, dict):
        return None
    entry = deprecation_entry(manifest)
    if entry is None:
        return None
    words = f"{manifest.get('modelId')} is deprecated since {entry['since']}, replaced by {entry['replacedBy']}"
    if not allow_deprecated:
        raise ReleaseError(f"{words}: release-model.py does not build or publish it. Give --allow-deprecated to force it")
    return f"{words}: released anyway (--allow-deprecated)"


def load_release_metadata(model_dir: Path, source_revision: str) -> ReleaseMetadata:
    manifest_path = model_dir / "data" / "model_info.json"
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise ReleaseError(f"Model manifest not found: {manifest_path}") from exc
    except json.JSONDecodeError as exc:
        raise ReleaseError(f"Invalid JSON in {manifest_path}: {exc}") from exc

    if not isinstance(manifest, dict):
        raise ReleaseError(f"Expected a JSON object in {manifest_path}")
    refuse_local_only_manifest(manifest)

    model_id = require_string(manifest.get("modelId"), "modelId")
    model_name = require_string(manifest.get("modelName"), "modelName")
    version = require_string(manifest.get("version"), "version")
    if not SEMVER_PATTERN.fullmatch(version):
        raise ReleaseError("version must be a semantic version such as 1.0.0")
    if not DOCKER_TAG_PATTERN.fullmatch(version):
        raise ReleaseError(
            "version must also be a valid Docker tag; SemVer build metadata (+...) "
            "is not supported"
        )

    provenance = manifest.get("provenance")
    if not isinstance(provenance, dict):
        raise ReleaseError(
            "Official releases require a complete provenance object in model_info.json"
        )
    fields = set(provenance)
    missing = sorted(PROVENANCE_FIELDS - fields)
    unknown = sorted(fields - PROVENANCE_FIELDS - {"sameOutputsAs"})
    if missing:
        raise ReleaseError(f"Missing provenance fields: {', '.join(missing)}")
    if unknown:
        raise ReleaseError(f"Unsupported provenance fields: {', '.join(unknown)}")

    source_repository = require_string(
        provenance["sourceRepository"], "provenance.sourceRepository"
    )
    model_repository = require_string(provenance["modelRepository"], "provenance.modelRepository")
    if not REPOSITORY_PATTERN.fullmatch(source_repository):
        raise ReleaseError("provenance.sourceRepository must use owner/repository")
    if not REPOSITORY_PATTERN.fullmatch(model_repository):
        raise ReleaseError("provenance.modelRepository must use owner/repository")

    declared_source_revision = provenance["sourceRevision"]
    if declared_source_revision is not None:
        if not isinstance(declared_source_revision, str) or not GIT_REVISION_PATTERN.fullmatch(
            declared_source_revision
        ):
            raise ReleaseError(
                "provenance.sourceRevision must be null or a full lowercase Git SHA"
            )
        if declared_source_revision != source_revision:
            raise ReleaseError(
                "provenance.sourceRevision does not match the checked-out Git commit"
            )

    model_revision = require_string(provenance["modelRevision"], "provenance.modelRevision")
    if not GIT_REVISION_PATTERN.fullmatch(model_revision):
        raise ReleaseError("provenance.modelRevision must be a 40-character lowercase Git SHA")

    weights_path = require_string(provenance["weightsPath"], "provenance.weightsPath")
    if not valid_weights_path(weights_path):
        raise ReleaseError(
            "provenance.weightsPath must be a normalized repository-relative POSIX path"
        )

    weights_sha256 = require_string(provenance["weightsSha256"], "provenance.weightsSha256")
    if not SHA256_PATTERN.fullmatch(weights_sha256):
        raise ReleaseError("provenance.weightsSha256 must be a 64-character lowercase SHA-256")

    same_outputs_as = None
    if "sameOutputsAs" in provenance:
        try:
            same_outputs_as = same_outputs.declared(provenance["sameOutputsAs"], version)
        except same_outputs.SameOutputsError as exc:
            raise ReleaseError(str(exc)) from exc

    return ReleaseMetadata(
        model_id=model_id,
        model_name=model_name,
        version=version,
        source_repository=source_repository,
        source_revision=source_revision,
        model_repository=model_repository,
        model_revision=model_revision,
        weights_path=weights_path,
        weights_sha256=weights_sha256,
        same_outputs_as=same_outputs_as,
    )


def prepare_release_metadata(
    metadata: ReleaseMetadata,
    *,
    channel: str,
    source_branch: str | None,
    pull_request: int | None,
    workflow_run: str | None,
) -> ReleaseMetadata:
    """Apply channel-specific identity without modifying the source manifest."""

    if channel == RELEASE_CHANNEL:
        if "-" in metadata.version:
            raise ReleaseError("Official releases require a stable semantic version")
        if source_branch is not None or pull_request is not None:
            raise ReleaseError("Release channel does not accept branch or pull-request metadata")
        return replace(
            metadata,
            channel=RELEASE_CHANNEL,
            base_version=metadata.version,
            workflow_run=workflow_run,
        )

    if channel != CANDIDATE_CHANNEL:
        raise ReleaseError(f"Unsupported release channel: {channel}")
    if "-" in metadata.version:
        raise ReleaseError(
            "Candidate source manifests must contain the intended stable version"
        )
    if (
        source_branch is None
        or not SOURCE_BRANCH_PATTERN.fullmatch(source_branch)
        or ".." in source_branch
        or "//" in source_branch
    ):
        raise ReleaseError("Candidate releases require a valid source branch")
    if pull_request is None or pull_request <= 0:
        raise ReleaseError("Candidate releases require a positive pull-request number")
    if workflow_run is None or not workflow_run.isdigit() or int(workflow_run) <= 0:
        raise ReleaseError("Candidate releases require a positive GitHub workflow run ID")

    candidate_version = (
        f"{metadata.version}-rc.{pull_request}.{metadata.source_revision[:12]}"
    )
    if not SEMVER_PATTERN.fullmatch(candidate_version) or not DOCKER_TAG_PATTERN.fullmatch(
        candidate_version
    ):
        raise ReleaseError("Derived candidate version is not a Docker-safe semantic version")
    return replace(
        metadata,
        version=candidate_version,
        channel=CANDIDATE_CHANNEL,
        base_version=metadata.version,
        source_branch=source_branch,
        pull_request=pull_request,
        workflow_run=workflow_run,
    )


def validate_image_repository(image_repository: str, allowed_namespace: str) -> None:
    if not IMAGE_REPOSITORY_PATTERN.fullmatch(image_repository):
        raise ReleaseError(
            "Image repository must be a lowercase namespace/repository without a tag or digest"
        )
    if image_repository.split("/", maxsplit=1)[0] != allowed_namespace:
        raise ReleaseError(
            f"Image repository must use the approved {allowed_namespace}/ namespace"
        )


def validate_dockerfile_contract(model_dir: Path) -> tuple[Path, bool]:
    dockerfile = model_dir / "Dockerfile"
    if not dockerfile.is_file():
        raise ReleaseError(f"Official Dockerfile not found: {dockerfile}")
    contents = dockerfile.read_text(encoding="utf-8")

    declared_args = set(re.findall(r"(?m)^\s*ARG\s+([A-Za-z_][A-Za-z0-9_]*)(?:=.*)?$", contents))
    missing_args = sorted(PROVENANCE_BUILD_ARGS - declared_args)
    if missing_args:
        raise ReleaseError(
            "Official Dockerfile is missing provenance build arguments: "
            + ", ".join(missing_args)
        )
    if re.search(r"(?mi)^\s*(?:ARG|ENV)\s+(?:HF_TOKEN|HUGGINGFACE_TOKEN)\b", contents):
        raise ReleaseError("Hugging Face credentials must use a BuildKit secret, not ARG or ENV")
    if not re.search(
        r"(?m)^\s*ENV\s+PACS_AI_SOURCE_REVISION=[\"']?\$\{PACS_AI_SOURCE_REVISION\}",
        contents,
    ):
        raise ReleaseError(
            "Official Dockerfile must expose PACS_AI_SOURCE_REVISION to the inference runtime"
        )
    if not re.search(
        r"(?m)^\s*ENV\s+PACS_AI_MODEL_VERSION=[\"']?\$\{PACS_AI_MODEL_VERSION\}",
        contents,
    ):
        raise ReleaseError(
            "Official Dockerfile must expose PACS_AI_MODEL_VERSION to the inference runtime"
        )
    missing_downloader_arguments = [
        option
        for option, build_argument in DOWNLOADER_ARGUMENTS.items()
        if not re.search(
            rf"{re.escape(option)}\s+[\"']?\$\{{{build_argument}\}}[\"']?",
            contents,
        )
    ]
    if missing_downloader_arguments:
        raise ReleaseError(
            "Official Dockerfile must pass release metadata to the model downloader: "
            + ", ".join(missing_downloader_arguments)
        )
    if not re.search(r"(?m)^\s*COPY\s+download_model\.py\s+\.?/?\s*$", contents):
        raise ReleaseError(
            "Official Dockerfile must retain download_model.py for packaged-weight verification"
        )

    uses_hf_secret = "mount=type=secret,id=hf_token" in contents
    if uses_hf_secret:
        dockerignore = model_dir / ".dockerignore"
        if not dockerignore.is_file() or "hf_token" not in dockerignore.read_text(
            encoding="utf-8"
        ):
            raise ReleaseError(
                "Models using the hf_token secret must exclude token files in .dockerignore"
            )
    return dockerfile, uses_hf_secret


def remote_version_exists(image: str) -> bool:
    result = run_command(("docker", "manifest", "inspect", image), check=False)
    if result.returncode == 0:
        return True
    detail = f"{result.stdout}\n{result.stderr}".lower()
    if any(
        marker in detail
        for marker in ("manifest unknown", "no such manifest", "not found", "404")
    ):
        return False
    raise ReleaseError(
        "Could not verify whether the versioned image already exists in the registry: "
        + (result.stderr or result.stdout).strip()
    )


def build_image(
    model_dir: Path,
    dockerfile: Path,
    image: str,
    metadata: ReleaseMetadata,
    hf_token_file: Path | None,
) -> None:
    command = ["docker", "build", "--file", str(dockerfile), "--tag", image]
    for name, value in sorted(metadata.build_args.items()):
        command.extend(("--build-arg", f"{name}={value}"))
    for name, value in sorted(metadata.labels.items()):
        command.extend(("--label", f"{name}={value}"))
    if hf_token_file is not None:
        command.extend(("--secret", f"id=hf_token,src={hf_token_file}"))
    command.append(str(model_dir))

    try:
        dockerfile_label = dockerfile.relative_to(REPOSITORY_ROOT)
    except ValueError:
        dockerfile_label = dockerfile
    log(f"Building {image} from {dockerfile_label}")
    try:
        run_command(command, capture_output=False)
    except ReleaseError:
        # A self-hosted runner's BuildKit cache can lose a parent snapshot
        # ("failed to prepare ... parent snapshot ... does not exist"); every
        # later build that reuses that layer then fails the same way. Clear the
        # build cache (never images, containers or volumes) and retry once
        # without cache. A genuine build error fails again and is reported.
        log("Build failed; clearing the BuildKit cache and retrying once without cache")
        run_command(("docker", "builder", "prune", "--all", "--force"), check=False)
        retry = list(command)
        retry.insert(retry.index("build") + 1, "--no-cache")
        run_command(retry, capture_output=False)


def inspect_image(image: str) -> tuple[str, dict[str, str], list[str]]:
    result = run_command(("docker", "image", "inspect", image))
    try:
        inspections = json.loads(result.stdout)
        inspection = inspections[0]
        image_id = inspection["Id"]
        labels = inspection.get("Config", {}).get("Labels") or {}
        repo_digests = inspection.get("RepoDigests") or []
    except (json.JSONDecodeError, IndexError, KeyError, TypeError) as exc:
        raise ReleaseError(f"Unexpected docker image inspect response for {image}") from exc
    if not isinstance(image_id, str) or not DIGEST_PATTERN.fullmatch(image_id):
        raise ReleaseError(f"Docker returned an invalid local image ID for {image}")
    if not isinstance(labels, dict) or not all(
        isinstance(key, str) and isinstance(value, str) for key, value in labels.items()
    ):
        raise ReleaseError(f"Docker returned invalid image labels for {image}")
    return image_id, labels, repo_digests


def verify_image_labels(actual: dict[str, str], metadata: ReleaseMetadata) -> None:
    mismatches = [
        f"{name}: expected {expected!r}, received {actual.get(name)!r}"
        for name, expected in metadata.labels.items()
        if actual.get(name) != expected
    ]
    if mismatches:
        raise ReleaseError("Image label verification failed: " + "; ".join(mismatches))


def verify_packaged_weights(image: str, metadata: ReleaseMetadata) -> None:
    log("Verifying the checkpoint packaged inside the image")
    run_command(
        (
            "docker",
            "run",
            "--rm",
            "--entrypoint",
            "python",
            image,
            "/app/download_model.py",
            "--verify-only",
            "--repository",
            metadata.model_repository,
            "--revision",
            metadata.model_revision,
            "--weights-path",
            metadata.weights_path,
            "--weights-sha256",
            metadata.weights_sha256,
            "--output-dir",
            "/app/models",
        )
    )


def fetch_runtime_model_info(port: int) -> dict[str, Any]:
    url = f"http://127.0.0.1:{port}/api/inference/model-info"
    try:
        with urllib.request.urlopen(url, timeout=5) as response:
            payload = json.load(response)
    except (json.JSONDecodeError, UnicodeDecodeError) as exc:
        raise ReleaseError("/inference/model-info did not return valid JSON") from exc
    if not isinstance(payload, dict) or not isinstance(payload.get("data"), dict):
        raise ReleaseError("/inference/model-info returned an unexpected response")
    return payload["data"]


def verify_runtime_payload(payload: dict[str, Any], metadata: ReleaseMetadata) -> None:
    if payload.get("modelId") != metadata.model_id:
        raise ReleaseError("Runtime modelId does not match model_info.json")
    if payload.get("modelName") != metadata.model_name:
        raise ReleaseError("Runtime modelName does not match model_info.json")
    if payload.get("version") != metadata.version:
        raise ReleaseError("Runtime model version does not match model_info.json")
    if payload.get("provenance") != metadata.provenance:
        raise ReleaseError("Runtime provenance does not match the release metadata")


def verify_runtime_image(
    image: str,
    metadata: ReleaseMetadata,
    timeout_seconds: int,
    probe: Callable[[str], None] | None = None,
) -> None:
    """Start the image and compare model-info; `probe` then gets the base URL of the running container."""
    container_name = f"pacs-ai-release-check-{uuid.uuid4().hex[:12]}"
    log("Starting a temporary container for /inference/model-info verification")
    run_command(
        (
            "docker",
            "run",
            "--detach",
            "--rm",
            "--name",
            container_name,
            "--publish",
            "127.0.0.1::80",
            image,
        )
    )
    try:
        port_result = run_command(("docker", "port", container_name, "80/tcp"))
        endpoint = port_result.stdout.strip().splitlines()[-1]
        try:
            port = int(endpoint.rsplit(":", maxsplit=1)[1])
        except (IndexError, ValueError) as exc:
            raise ReleaseError(
                f"Could not determine the temporary container port from {endpoint!r}"
            ) from exc

        deadline = time.monotonic() + timeout_seconds
        last_error = "container did not answer"
        while time.monotonic() < deadline:
            try:
                payload = fetch_runtime_model_info(port)
                verify_runtime_payload(payload, metadata)
                log("Runtime model-info matches the release metadata")
                break
            except (
                ReleaseError,
                urllib.error.URLError,
                ConnectionError,
                TimeoutError,
            ) as exc:
                last_error = str(exc)
                time.sleep(2)
        else:
            logs = run_command(("docker", "logs", container_name), check=False)
            detail = (logs.stderr or logs.stdout).strip()
            raise ReleaseError(
                f"Runtime model-info verification timed out: {last_error}"
                + (f"; container logs: {detail}" if detail else "")
            )
        if probe is not None:
            probe(f"http://127.0.0.1:{port}/api")
    finally:
        run_command(("docker", "rm", "--force", container_name), check=False)


def verify_same_outputs(
    model_dir: Path, image: str, image_repository: str, metadata: ReleaseMetadata
) -> str | None:
    """Compare the image with the release named in provenance.sameOutputsAs; None when the model declares none."""
    if metadata.same_outputs_as is None:
        return None
    log(f"Comparing the results of {image} with release {metadata.same_outputs_as['version']}")
    try:
        outcome = same_outputs.verify(
            model_dir, image, image_repository, metadata.same_outputs_as, metadata.version,
            metadata.weights_sha256, run_command, inspect_image,
        )
    except same_outputs.SameOutputsError as exc:
        raise ReleaseError(str(exc)) from exc
    log(outcome)
    return outcome


def runtime_probe(model_dir: Path) -> Callable[[str], None]:
    """Refuse an image that serves other resources than its manifest, another start rule than its facts
    (input_requirements), or whose report endpoint rejects a result as the platform stores it."""

    def probe(base_url: str) -> None:
        manifest = json.loads((model_dir / "data" / "model_info.json").read_text(encoding="utf-8"))
        try:
            info = report_chain.served_model_info(base_url)
            log(report_chain.check_resources(info, manifest))
            facts = json.loads((model_dir / "data" / "model_facts.json").read_text(encoding="utf-8"))
            log(report_chain.check_input_requirements(report_chain.served_model_facts(base_url), facts))
            log(report_chain.check_report(base_url, info, model_dir) or "The model has no report endpoint")
        except report_chain.ReportChainError as exc:
            raise ReleaseError(str(exc)) from exc

    return probe


def resolve_pushed_digest(
    image_repository: str,
    push_output: str,
    repo_digests: Sequence[str],
) -> str:
    digest_match = re.search(r"digest:\s*(sha256:[0-9a-f]{64})", push_output)
    if digest_match:
        return digest_match.group(1)
    prefix = f"{image_repository}@"
    for repo_digest in repo_digests:
        if repo_digest.startswith(prefix):
            digest = repo_digest.removeprefix(prefix)
            if DIGEST_PATTERN.fullmatch(digest):
                return digest
    raise ReleaseError("Docker push completed without a resolvable registry digest")


def publish_image(
    image: str,
    image_repository: str,
    publish_latest: bool,
) -> tuple[str, list[str]]:
    log(f"Pushing immutable version tag {image}")
    push_result = run_command(("docker", "push", image))
    _, _, repo_digests = inspect_image(image)
    digest = resolve_pushed_digest(
        image_repository,
        f"{push_result.stdout}\n{push_result.stderr}",
        repo_digests,
    )
    run_command(("docker", "manifest", "inspect", f"{image_repository}@{digest}"))

    aliases: list[str] = []
    if publish_latest:
        latest = f"{image_repository}:latest"
        log("Publishing optional latest alias; it is not release identity")
        run_command(("docker", "tag", image, latest))
        run_command(("docker", "push", latest))
        aliases.append(latest)
    return digest, aliases


def pull_existing_image(
    image: str,
    image_repository: str,
) -> tuple[str, dict[str, str], str]:
    """Pull an immutable existing tag so it can undergo the normal verification path."""

    log(f"Pulling existing immutable image {image} for verification")
    pull_result = run_command(("docker", "pull", image))
    image_id, labels, repo_digests = inspect_image(image)
    digest = resolve_pushed_digest(
        image_repository,
        f"{pull_result.stdout}\n{pull_result.stderr}",
        repo_digests,
    )
    run_command(("docker", "manifest", "inspect", f"{image_repository}@{digest}"))
    return image_id, labels, digest


def build_evidence(
    *,
    metadata: ReleaseMetadata,
    image: str,
    image_id: str,
    digest: str | None,
    aliases: Sequence[str],
    reused_existing: bool = False,
    same_outputs_check: str | None = None,
) -> dict[str, Any]:
    evidence = {
        "schemaVersion": 2,
        "createdAt": datetime.now(timezone.utc).isoformat(),
        "status": "published" if digest else "built",
        "release": {
            "channel": metadata.channel.upper(),
            "baseVersion": metadata.base_version or metadata.version,
            "sourceBranch": metadata.source_branch,
            "pullRequest": metadata.pull_request,
            "workflowRun": metadata.workflow_run,
            "reusedExisting": reused_existing,
        },
        "model": {
            "id": metadata.model_id,
            "name": metadata.model_name,
            "version": metadata.version,
        },
        "source": {
            "repository": metadata.source_repository,
            "revision": metadata.source_revision,
        },
        "weights": {
            "repository": metadata.model_repository,
            "revision": metadata.model_revision,
            "path": metadata.weights_path,
            "sha256": metadata.weights_sha256,
        },
        "image": {
            "reference": image,
            "localId": image_id,
            "registryDigest": digest,
            "immutableReference": (
                f"{image.split(':', maxsplit=1)[0]}@{digest}" if digest else None
            ),
            "aliases": list(aliases),
        },
        "automation": {
            "actor": os.getenv("GITHUB_ACTOR"),
            "repository": os.getenv("GITHUB_REPOSITORY"),
            "runId": os.getenv("GITHUB_RUN_ID"),
            "runAttempt": os.getenv("GITHUB_RUN_ATTEMPT"),
        },
    }
    if metadata.same_outputs_as is not None:
        evidence["sameOutputsAs"] = metadata.same_outputs_as
        evidence["sameOutputsCheck"] = same_outputs_check
    return evidence


def write_evidence(path: Path, evidence: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(json.dumps(evidence, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    temporary.replace(path)
    log(f"Release evidence written to {path}")


def release(args: argparse.Namespace) -> dict[str, Any]:
    model_dir = Path(args.model_dir).resolve()
    try:
        model_dir.relative_to(REPOSITORY_ROOT / "inference-models")
    except ValueError as exc:
        raise ReleaseError("Model directory must be inside inference-models/") from exc

    forced = refuse_deprecated_model(model_dir, getattr(args, "allow_deprecated", False))
    if forced:
        log(forced)
    require_clean_worktree()
    source_revision = resolve_source_revision()
    channel = getattr(args, "channel", RELEASE_CHANNEL)
    if args.publish and channel == RELEASE_CHANNEL:
        require_merged_source(source_revision)

    metadata = load_release_metadata(model_dir, source_revision)
    metadata = prepare_release_metadata(
        metadata,
        channel=channel,
        source_branch=getattr(args, "source_branch", None),
        pull_request=getattr(args, "pull_request", None),
        workflow_run=getattr(args, "workflow_run", None),
    )
    source_repository = resolve_source_repository()
    if metadata.source_repository != source_repository:
        raise ReleaseError("provenance.sourceRepository does not match the Git origin repository")
    try:
        approved_image_repository = resolve_image_repository(
            model_dir,
            mapping_path=Path(
                getattr(args, "repository_map", DEFAULT_MAPPING_PATH)
            ).resolve(),
            repository_root=REPOSITORY_ROOT,
        )
    except ModelImageRepositoryError as exc:
        raise ReleaseError(str(exc)) from exc
    requested_image_repository = getattr(args, "image_repository", None)
    if requested_image_repository and requested_image_repository != approved_image_repository:
        raise ReleaseError(
            "--image-repository does not match the approved model repository mapping"
        )
    image_repository = approved_image_repository
    validate_image_repository(image_repository, args.allowed_namespace)
    image = f"{image_repository}:{metadata.version}"
    dockerfile, uses_hf_secret = validate_dockerfile_contract(model_dir)

    hf_token_file: Path | None = None
    if uses_hf_secret:
        if not args.hf_token_file:
            raise ReleaseError(
                "This model requires --hf-token-file or the HF_TOKEN_FILE environment variable"
            )
        hf_token_file = Path(args.hf_token_file).resolve()
        if not hf_token_file.is_file():
            raise ReleaseError(f"Hugging Face token file not found: {hf_token_file}")

    if args.publish and remote_version_exists(image):
        if not getattr(args, "reuse_existing", False):
            raise ReleaseError(
                f"Refusing to overwrite existing immutable versioned image {image}"
            )

        image_id, labels, digest = pull_existing_image(image, image_repository)
        verify_image_labels(labels, metadata)
        log(f"Existing image labels verified ({image_id})")
        verify_packaged_weights(image, metadata)
        verify_runtime_image(image, metadata, args.runtime_timeout_seconds, runtime_probe(model_dir))
        same_outputs_check = verify_same_outputs(model_dir, image, image_repository, metadata)
        evidence = build_evidence(
            metadata=metadata,
            image=image,
            image_id=image_id,
            digest=digest,
            aliases=[],
            reused_existing=True,
            same_outputs_check=same_outputs_check,
        )
        write_evidence(Path(args.evidence).resolve(), evidence)
        return evidence

    log(f"Validated {metadata.model_name} {metadata.version} at {source_revision}")
    build_image(model_dir, dockerfile, image, metadata, hf_token_file)
    image_id, labels, _ = inspect_image(image)
    verify_image_labels(labels, metadata)
    log(f"Image labels verified ({image_id})")
    verify_packaged_weights(image, metadata)
    verify_runtime_image(image, metadata, args.runtime_timeout_seconds, runtime_probe(model_dir))
    same_outputs_check = verify_same_outputs(model_dir, image, image_repository, metadata)

    digest: str | None = None
    aliases: list[str] = []
    if args.publish:
        digest, aliases = publish_image(
            image,
            image_repository,
            args.publish_latest,
        )
        log(f"Published immutable image {image_repository}@{digest}")

    evidence = build_evidence(
        metadata=metadata,
        image=image,
        image_id=image_id,
        digest=digest,
        aliases=aliases,
        same_outputs_check=same_outputs_check,
    )
    write_evidence(Path(args.evidence).resolve(), evidence)
    return evidence


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description=(
            "Build and optionally publish an immutable, provenance-aware PACS-AI model image"
        )
    )
    parser.add_argument("model_dir", help="Model directory under inference-models/")
    parser.add_argument(
        "--channel",
        choices=(RELEASE_CHANNEL, CANDIDATE_CHANNEL),
        default=RELEASE_CHANNEL,
        help="Artifact channel (default: release)",
    )
    parser.add_argument(
        "--source-branch",
        default=os.getenv("GITHUB_HEAD_REF") or None,
        help="Candidate source branch (or GITHUB_HEAD_REF)",
    )
    parser.add_argument(
        "--pull-request",
        type=int,
        help="Candidate pull-request number",
    )
    parser.add_argument(
        "--workflow-run",
        default=os.getenv("GITHUB_RUN_ID") or None,
        help="GitHub workflow run ID (or GITHUB_RUN_ID)",
    )
    parser.add_argument(
        "--image-repository",
        default=None,
        help="Optional assertion of the approved mapped repository",
    )
    parser.add_argument(
        "--repository-map",
        default=str(DEFAULT_MAPPING_PATH),
        help="Approved model-to-Docker-repository mapping",
    )
    parser.add_argument(
        "--allowed-namespace",
        default=os.getenv("PACS_AI_RELEASE_NAMESPACE", "heartwisehub"),
        help="Registry namespace allowed for publication (default: heartwisehub)",
    )
    parser.add_argument(
        "--hf-token-file",
        default=os.getenv("HF_TOKEN_FILE"),
        help="Protected Hugging Face token file mounted as a BuildKit secret",
    )
    parser.add_argument(
        "--publish",
        action="store_true",
        help="Push the immutable version tag after build verification",
    )
    parser.add_argument(
        "--publish-latest",
        action="store_true",
        help="Also push latest as a non-authoritative convenience alias",
    )
    parser.add_argument(
        "--reuse-existing",
        action="store_true",
        help="Verify and reuse an identical existing immutable image instead of rebuilding it",
    )
    parser.add_argument(
        "--allow-deprecated",
        action="store_true",
        help="Release a model whose manifest says deprecated (refused otherwise)",
    )
    parser.add_argument(
        "--evidence",
        default="release-evidence.json",
        help="Path for machine-readable release evidence",
    )
    parser.add_argument(
        "--runtime-timeout-seconds",
        type=int,
        default=120,
        help="Timeout for temporary container model-info verification",
    )
    args = parser.parse_args(argv)
    if args.publish_latest and not args.publish:
        parser.error("--publish-latest requires --publish")
    if args.reuse_existing and not args.publish:
        parser.error("--reuse-existing requires --publish")
    if args.reuse_existing and args.publish_latest:
        parser.error("--reuse-existing cannot update the latest alias")
    if args.channel == CANDIDATE_CHANNEL and args.publish_latest:
        parser.error("candidate releases cannot publish the latest alias")
    if args.runtime_timeout_seconds <= 0:
        parser.error("--runtime-timeout-seconds must be greater than zero")
    return args


def main(argv: Sequence[str] | None = None) -> int:
    try:
        release(parse_args(argv))
    except ReleaseError as exc:
        print(f"[release] ERROR: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
