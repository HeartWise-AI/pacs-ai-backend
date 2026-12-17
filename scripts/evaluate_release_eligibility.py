#!/usr/bin/env python3
"""Evaluate model-release eligibility from reviewed source, CI, and behavior.

Credential-free gate for issue #824 / B2. Consumes machine-readable CI and
model-behavior evidence fixtures (or live Actions snapshots without registry
credentials), binds them to a reviewed master revision, and emits a versioned
eligibility result for B3 to attach to a published digest without rebuilding.

Does not publish images, dispatch protected release workflows, or store raw
predictions, credentials, or fixture input bytes.
"""

from __future__ import annotations

import argparse
import json
import math
import re
import sys
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
SCHEMA_VERSION = 1
EVIDENCE_KIND = "model-release-eligibility"
TRUSTED_REPOSITORY = "HeartWise-AI/pacs-ai-backend"
TRUSTED_UNIT_TESTS_WORKFLOW_PATH = ".github/workflows/self-hosted-unit-tests.yml"
TRUSTED_UNIT_TESTS_WORKFLOW_NAME = "PACS AI backend self-hosted unit tests"
TRUSTED_UNIT_TESTS_JOB_NAME = "Unit tests"
# Job-id form used in check-run names and Actions UI ("unit-tests / Unit tests").
TRUSTED_UNIT_TESTS_JOB_ID = "unit-tests"
UNTRUSTED_WORKFLOW_MARKERS = (
    "manual-tests",
    "manual_tests",
    "plan-model-releases",
    "plan_model_releases",
)
GIT_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
SHA256_HEX_PATTERN = re.compile(r"^[0-9a-f]{64}$")
DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")
FORBIDDEN_EVIDENCE_KEYS = frozenset(
    {
        "token",
        "password",
        "secret",
        "credential",
        "hf_token",
        "authorization",
        "rawpredictions",
        "raw_predictions",
        "predictions",
        "inputdata",
        "input_data",
        "dicom",
        "pixels",
        "fixturebytes",
        "fixture_bytes",
        "fixturepayload",
        "fixture_payload",
    }
)
SUPPORTED_MERGE_STRATEGIES = frozenset(
    {
        "exact_sha",
        "merge_commit_tree_match",
        "squash_tree_match",
        "rebase_tree_match",
    }
)
PASSING_CONCLUSIONS = frozenset({"success"})
FAILING_OR_UNPROVEN_CONCLUSIONS = frozenset(
    {
        "failure",
        "cancelled",
        "canceled",
        "skipped",
        "timed_out",
        "action_required",
        "neutral",
        "stale",
        "",
        None,
    }
)
ACTIVE_STATUSES = frozenset({"queued", "in_progress", "waiting", "requested", "pending"})


class EligibilityError(RuntimeError):
    """Eligibility evidence cannot be evaluated safely."""


def require_mapping(value: Any, label: str) -> dict[str, Any]:
    if not isinstance(value, Mapping):
        raise EligibilityError(f"{label} must be an object")
    return dict(value)


def require_string(value: Any, label: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise EligibilityError(f"{label} must be a non-empty string")
    return value.strip()


def require_revision(value: Any, label: str) -> str:
    revision = require_string(value, label).lower()
    if not GIT_REVISION_PATTERN.fullmatch(revision):
        raise EligibilityError(f"{label} must be a 40-character lowercase Git SHA")
    return revision


def require_sha256(value: Any, label: str) -> str:
    digest = require_string(value, label).lower()
    if digest.startswith("sha256:"):
        digest = digest.removeprefix("sha256:")
    if not SHA256_HEX_PATTERN.fullmatch(digest):
        raise EligibilityError(f"{label} must be a 64-character lowercase SHA-256")
    return digest


def load_json(path: Path) -> dict[str, Any]:
    try:
        payload = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise EligibilityError(f"Unable to read JSON from {path}: {exc}") from exc
    return require_mapping(payload, str(path))


def nested_get(payload: Mapping[str, Any], *keys: str) -> Any:
    current: Any = payload
    for key in keys:
        if not isinstance(current, Mapping) or key not in current:
            return None
        current = current[key]
    return current


def collect_forbidden_keys(payload: Any, *, path: str = "") -> list[str]:
    found: list[str] = []
    if isinstance(payload, Mapping):
        for key, value in payload.items():
            normalized = re.sub(r"[^a-z0-9_]", "", str(key).lower())
            child = f"{path}.{key}" if path else str(key)
            if normalized in FORBIDDEN_EVIDENCE_KEYS or any(
                marker in normalized
                for marker in ("password", "secret", "token", "credential")
            ):
                found.append(child)
            found.extend(collect_forbidden_keys(value, path=child))
    elif isinstance(payload, list):
        for index, item in enumerate(payload):
            found.extend(collect_forbidden_keys(item, path=f"{path}[{index}]"))
    return found


def assert_no_sensitive_payload(payload: Mapping[str, Any], label: str) -> None:
    forbidden = collect_forbidden_keys(payload)
    if forbidden:
        raise EligibilityError(
            f"{label} contains forbidden fields (credentials, inputs, or raw "
            f"predictions): {', '.join(sorted(forbidden))}"
        )


def normalize_conclusion(value: Any) -> str:
    if value is None:
        return ""
    return str(value).strip().lower()


def job_matches_unit_tests(job: Mapping[str, Any]) -> bool:
    name = str(job.get("name") or "").strip()
    job_id = str(job.get("id") or job.get("jobId") or "").strip()
    if job_id == TRUSTED_UNIT_TESTS_JOB_ID:
        return True
    if name == TRUSTED_UNIT_TESTS_JOB_NAME:
        return True
    # Actions check-run style: "unit-tests / Unit tests"
    if " / " in name:
        left, right = name.split(" / ", maxsplit=1)
        if left.strip() == TRUSTED_UNIT_TESTS_JOB_ID and right.strip() == TRUSTED_UNIT_TESTS_JOB_NAME:
            return True
    return False


def workflow_is_untrusted(ci: Mapping[str, Any]) -> list[str]:
    issues: list[str] = []
    workflow = require_mapping(ci.get("workflow") or {}, "ci.workflow")
    path = str(workflow.get("path") or "").strip()
    name = str(workflow.get("name") or "").strip()
    event = str(workflow.get("event") or workflow.get("eventName") or "").strip().lower()

    combined = f"{path} {name}".lower()
    for marker in UNTRUSTED_WORKFLOW_MARKERS:
        if marker in combined:
            issues.append(
                f"workflow identity is untrusted for release eligibility ({marker})"
            )

    if path and path != TRUSTED_UNIT_TESTS_WORKFLOW_PATH:
        issues.append(
            "trusted Unit tests workflow path mismatch: "
            f"expected {TRUSTED_UNIT_TESTS_WORKFLOW_PATH}, got {path}"
        )
    if name and name != TRUSTED_UNIT_TESTS_WORKFLOW_NAME:
        issues.append(
            "trusted Unit tests workflow name mismatch: "
            f"expected {TRUSTED_UNIT_TESTS_WORKFLOW_NAME!r}, got {name!r}"
        )

    # Planner / eligibility manual artifacts are not CI proof. A manual
    # workflow_dispatch of Unit tests may still be accepted when the job
    # identity is the trusted Unit tests job and the SHA matches, but the
    # planner workflow itself is never trusted (handled by markers above).
    if event == "workflow_dispatch" and "plan" in combined:
        issues.append("manual planner workflow_dispatch artifacts are not trusted")

    return issues


def evaluate_source_equivalence(
    *,
    reviewed_revision: str,
    tested_revision: str,
    merge: Mapping[str, Any] | None,
) -> tuple[str | None, list[str]]:
    """Return (merge_strategy, blocking_issues)."""
    if reviewed_revision == tested_revision:
        return "exact_sha", []

    if not merge:
        return None, [
            "CI evidence SHA differs from the reviewed master revision and no "
            "merge-equivalence record was supplied; rerun Unit tests on the "
            "exact reviewed revision in a trusted context"
        ]

    strategy = require_string(merge.get("strategy"), "merge.strategy")
    if strategy not in SUPPORTED_MERGE_STRATEGIES:
        return None, [
            f"unsupported merge strategy {strategy!r}; supported: "
            + ", ".join(sorted(SUPPORTED_MERGE_STRATEGIES))
        ]

    if strategy == "exact_sha":
        return None, [
            "merge.strategy is exact_sha but reviewed and tested revisions differ"
        ]

    reviewed_tree = require_sha256(merge.get("reviewedTree"), "merge.reviewedTree")
    tested_tree = require_sha256(merge.get("testedTree"), "merge.testedTree")
    if reviewed_tree != tested_tree:
        return None, [
            "reviewed and tested commit trees differ; equivalence cannot be "
            "established — rerun Unit tests on the reviewed revision"
        ]

    if strategy == "merge_commit_tree_match":
        parents = merge.get("parents")
        if not isinstance(parents, list) or len(parents) != 2:
            return None, [
                "merge_commit_tree_match requires exactly two parent SHAs"
            ]
        parent_shas = [require_revision(item, "merge.parents[]") for item in parents]
        if tested_revision not in parent_shas:
            return None, [
                "tested revision is not a parent of the merge commit; "
                "refusing stale or unrelated CI evidence"
            ]
        if reviewed_revision != require_revision(
            merge.get("mergeCommit"), "merge.mergeCommit"
        ):
            return None, [
                "merge.mergeCommit must equal the reviewed master revision"
            ]
        return strategy, []

    if strategy in {"squash_tree_match", "rebase_tree_match"}:
        # Tree equality already proven; optional tip check when provided.
        tip = merge.get("testedTip")
        if tip is not None and require_revision(tip, "merge.testedTip") != tested_revision:
            return None, ["merge.testedTip does not match CI tested revision"]
        return strategy, []

    return None, [f"unhandled merge strategy {strategy!r}"]


def evaluate_ci_evidence(
    ci: Mapping[str, Any],
    *,
    reviewed_revision: str,
    expected_repository: str = TRUSTED_REPOSITORY,
) -> tuple[dict[str, Any], list[str]]:
    assert_no_sensitive_payload(ci, "ci evidence")
    issues: list[str] = []

    repository = require_string(ci.get("repository"), "ci.repository")
    if repository != expected_repository:
        issues.append(
            f"CI repository mismatch: expected {expected_repository}, got {repository}"
        )

    issues.extend(workflow_is_untrusted(ci))

    run = require_mapping(ci.get("run") or {}, "ci.run")
    run_id = run.get("id")
    if run_id is None or str(run_id).strip() == "":
        issues.append("ci.run.id is required")
    attempt_raw = run.get("attempt", run.get("runAttempt"))
    try:
        run_attempt = int(attempt_raw)
    except (TypeError, ValueError):
        issues.append("ci.run.attempt must be a positive integer")
        run_attempt = 0
    else:
        if run_attempt < 1:
            issues.append("ci.run.attempt must be >= 1")

    tested_revision = require_revision(
        run.get("headSha") or run.get("head_sha") or ci.get("headSha"),
        "ci.run.headSha",
    )
    run_status = normalize_conclusion(run.get("status"))
    run_conclusion = normalize_conclusion(run.get("conclusion"))

    if run_status in ACTIVE_STATUSES or run_status in {"", "pending"}:
        issues.append(f"CI run is not complete (status={run_status or 'missing'})")
    if run_conclusion in FAILING_OR_UNPROVEN_CONCLUSIONS or run_conclusion not in PASSING_CONCLUSIONS:
        if run_conclusion in {"skipped", "cancelled", "canceled"}:
            issues.append(
                f"full Unit tests run conclusion is {run_conclusion or 'missing'}; "
                "skipped or cancelled evidence cannot publish"
            )
        elif run_conclusion != "success":
            issues.append(
                f"CI run conclusion must be success, got {run_conclusion or 'missing'}"
            )

    jobs = ci.get("jobs")
    if not isinstance(jobs, list) or not jobs:
        issues.append("ci.jobs must list the Unit tests job")
        unit_job = None
    else:
        unit_job = next((job for job in jobs if isinstance(job, Mapping) and job_matches_unit_tests(job)), None)
        if unit_job is None:
            issues.append(
                "actual full Unit tests job "
                f"({TRUSTED_UNIT_TESTS_JOB_ID} / {TRUSTED_UNIT_TESTS_JOB_NAME}) is missing"
            )

    if unit_job is not None:
        job_status = normalize_conclusion(unit_job.get("status"))
        job_conclusion = normalize_conclusion(unit_job.get("conclusion"))
        if job_status in ACTIVE_STATUSES or job_status in {"", "pending"}:
            issues.append(f"Unit tests job is pending or incomplete (status={job_status})")
        if job_conclusion in {"skipped", "cancelled", "canceled", "stale"}:
            issues.append(
                f"Unit tests job conclusion is {job_conclusion}; "
                "partial or skipped jobs block eligibility"
            )
        elif job_conclusion not in PASSING_CONCLUSIONS:
            issues.append(
                f"Unit tests job conclusion must be success, got {job_conclusion or 'missing'}"
            )

        # Require the Go test step when step evidence is present.
        steps = unit_job.get("steps")
        if isinstance(steps, list) and steps:
            test_steps = [
                step
                for step in steps
                if isinstance(step, Mapping)
                and "go unit tests" in str(step.get("name") or "").lower()
            ]
            if test_steps:
                step_conclusion = normalize_conclusion(test_steps[-1].get("conclusion"))
                if step_conclusion != "success":
                    issues.append(
                        "Unit tests Go suite step did not succeed "
                        f"(conclusion={step_conclusion or 'missing'})"
                    )

    required_checks = ci.get("requiredChecks") or ci.get("required_checks") or []
    if not isinstance(required_checks, list):
        issues.append("ci.requiredChecks must be a list when present")
        required_checks = []
    for check in required_checks:
        if not isinstance(check, Mapping):
            issues.append("required check entries must be objects")
            continue
        check_name = str(check.get("name") or check.get("context") or "unknown")
        check_conclusion = normalize_conclusion(
            check.get("conclusion") or check.get("state")
        )
        if check_conclusion in {"success", "passed", "pass"}:
            continue
        if check_conclusion in {"skipped", "neutral"}:
            # Neutral/skipped required checks are not proof.
            issues.append(
                f"required check {check_name!r} is {check_conclusion or 'incomplete'}"
            )
        else:
            issues.append(
                f"required check {check_name!r} is not successful "
                f"(conclusion={check_conclusion or 'missing'})"
            )

    # Stale attempt: a newer successful attempt exists for the same run.
    newer_attempt = ci.get("newerSuccessfulAttempt")
    if newer_attempt is True:
        issues.append("CI evidence is a stale run attempt; use the latest successful attempt")

    merge = ci.get("merge")
    merge_strategy, merge_issues = evaluate_source_equivalence(
        reviewed_revision=reviewed_revision,
        tested_revision=tested_revision,
        merge=require_mapping(merge, "ci.merge") if merge is not None else None,
    )
    issues.extend(merge_issues)

    summary = {
        "repository": repository,
        "workflowPath": nested_get(ci, "workflow", "path") or TRUSTED_UNIT_TESTS_WORKFLOW_PATH,
        "workflowName": nested_get(ci, "workflow", "name") or TRUSTED_UNIT_TESTS_WORKFLOW_NAME,
        "event": nested_get(ci, "workflow", "event")
        or nested_get(ci, "workflow", "eventName"),
        "runId": run_id,
        "runAttempt": run_attempt if run_attempt >= 1 else None,
        "jobName": TRUSTED_UNIT_TESTS_JOB_NAME,
        "jobId": TRUSTED_UNIT_TESTS_JOB_ID,
        "testedRevision": tested_revision,
        "reviewedRevision": reviewed_revision,
        "mergeStrategy": merge_strategy,
        "runConclusion": run_conclusion or None,
        "jobConclusion": (
            normalize_conclusion(unit_job.get("conclusion")) if unit_job else None
        ),
    }
    return summary, issues


def is_finite_number(value: Any) -> bool:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    return math.isfinite(float(value))


def evaluate_metric_bounds(
    metrics: Mapping[str, Any],
) -> tuple[dict[str, Any], list[str]]:
    issues: list[str] = []
    results: dict[str, Any] = {}
    if not metrics:
        issues.append("behavior.metrics must define at least one reviewed bound")
        return results, issues

    for name, spec in metrics.items():
        if not isinstance(spec, Mapping):
            issues.append(f"metric {name!r} must be an object")
            continue
        if "value" not in spec:
            issues.append(f"metric {name!r} is missing value")
            continue
        value = spec.get("value")
        if not is_finite_number(value):
            issues.append(f"metric {name!r} value is nonfinite or non-numeric")
            continue
        numeric = float(value)
        lower = spec.get("min", spec.get("minimum"))
        upper = spec.get("max", spec.get("maximum"))
        tolerance = spec.get("tolerance", 0.0)
        if tolerance is not None and not is_finite_number(tolerance):
            issues.append(f"metric {name!r} tolerance is nonfinite")
            continue
        tol = float(tolerance or 0.0)
        if lower is not None:
            if not is_finite_number(lower):
                issues.append(f"metric {name!r} min is nonfinite")
                continue
            if numeric + tol < float(lower):
                issues.append(
                    f"metric {name!r} regressed below reviewed minimum "
                    f"({numeric} < {float(lower)} tol={tol})"
                )
        if upper is not None:
            if not is_finite_number(upper):
                issues.append(f"metric {name!r} max is nonfinite")
                continue
            if numeric - tol > float(upper):
                issues.append(
                    f"metric {name!r} exceeded reviewed maximum "
                    f"({numeric} > {float(upper)} tol={tol})"
                )
        results[name] = {
            "value": numeric,
            "min": float(lower) if lower is not None else None,
            "max": float(upper) if upper is not None else None,
            "tolerance": tol,
            "verdict": "pass",
        }
    return results, issues


def evaluate_behavior_evidence(
    behavior_payload: Mapping[str, Any],
    *,
    expected_model_id: str | None = None,
    expected_version: str | None = None,
) -> tuple[dict[str, Any], list[str]]:
    assert_no_sensitive_payload(behavior_payload, "behavior evidence")
    issues: list[str] = []

    model_id = require_string(behavior_payload.get("modelId"), "behavior.modelId")
    version = require_string(behavior_payload.get("version"), "behavior.version")
    if expected_model_id and model_id != expected_model_id:
        issues.append(
            f"behavior modelId mismatch: expected {expected_model_id}, got {model_id}"
        )
    if expected_version and version != expected_version:
        issues.append(
            f"behavior version mismatch: expected {expected_version}, got {version}"
        )

    source_revision = behavior_payload.get("sourceRevision")
    if source_revision is not None:
        require_revision(source_revision, "behavior.sourceRevision")

    candidate = require_mapping(
        behavior_payload.get("candidateImage") or {}, "behavior.candidateImage"
    )
    local_id = require_string(candidate.get("localId"), "candidateImage.localId")
    if not (DIGEST_PATTERN.fullmatch(local_id) or SHA256_HEX_PATTERN.fullmatch(local_id)):
        # Allow bare hex or sha256: digest forms for local image IDs.
        if not re.fullmatch(r"sha256:[0-9a-f]{64}|[0-9a-f]{64}", local_id.lower()):
            issues.append("candidateImage.localId must be a sha256 image id")
    reference = require_string(candidate.get("reference"), "candidateImage.reference")
    # Gate must work without registry credentials: registry digest is optional.
    registry_digest = candidate.get("registryDigest")
    if registry_digest is not None:
        digest = require_string(registry_digest, "candidateImage.registryDigest")
        if not DIGEST_PATTERN.fullmatch(digest.lower()):
            issues.append("candidateImage.registryDigest must look like sha256:<hex>")

    weights = require_mapping(behavior_payload.get("weights") or {}, "behavior.weights")
    declared = require_sha256(weights.get("sha256"), "weights.sha256")
    packaged = require_sha256(weights.get("packagedSha256"), "weights.packagedSha256")
    if declared != packaged:
        issues.append("packaged weights SHA-256 does not match declared provenance")
    weights_revision = require_string(weights.get("revision"), "weights.revision")
    weights_path = require_string(weights.get("path"), "weights.path")
    if Path(weights_path).is_absolute() or ".." in Path(weights_path).parts:
        issues.append("weights.path must be a normalized relative path")

    runtime = require_mapping(behavior_payload.get("runtime") or {}, "behavior.runtime")
    health = require_string(runtime.get("health"), "runtime.health").lower()
    if health not in {"ok", "healthy", "pass", "passed"}:
        issues.append(f"runtime health is not healthy ({health})")
    if runtime.get("identityMatch") is not True:
        issues.append("runtime identity does not match the candidate image/model_info")
    model_info_fingerprint = require_sha256(
        runtime.get("modelInfoFingerprint"), "runtime.modelInfoFingerprint"
    )
    if runtime.get("schemaValid") is False:
        issues.append("runtime output schema is invalid")

    hardware = require_mapping(
        behavior_payload.get("hardware") or {}, "behavior.hardware"
    )
    gpu_required = bool(hardware.get("gpuRequired"))
    gpu_coverage = hardware.get("gpuCoverage")
    cpu_coverage = hardware.get("cpuCoverage")
    if cpu_coverage is not True:
        issues.append("CPU coverage evidence is missing")
    if gpu_required and gpu_coverage is not True:
        issues.append("required GPU coverage is missing or unavailable")

    behavior = require_mapping(
        behavior_payload.get("behavior") or {}, "behavior.behavior"
    )
    fixture_revision = require_string(
        behavior.get("fixtureRevision"), "behavior.fixtureRevision"
    )
    fixture_hash = require_sha256(behavior.get("fixtureHash"), "behavior.fixtureHash")
    prediction_digest = require_sha256(
        behavior.get("predictionDigest"), "behavior.predictionDigest"
    )
    if behavior.get("outputSchemaValid") is not True:
        issues.append("representative inference output schema is invalid")
    if behavior.get("finite") is not True:
        issues.append("representative inference produced nonfinite predictions")
    # Incorrect predictions relative to reviewed bounds.
    metrics = behavior.get("metrics") or {}
    if not isinstance(metrics, Mapping):
        issues.append("behavior.metrics must be an object")
        metric_results: dict[str, Any] = {}
    else:
        metric_results, metric_issues = evaluate_metric_bounds(metrics)
        issues.extend(metric_issues)

    scientific = require_mapping(
        behavior_payload.get("scientificApproval") or {},
        "behavior.scientificApproval",
    )
    owner_decision = str(scientific.get("modelOwnerDecision") or "pending").lower()
    if owner_decision not in {"approved", "pending", "rejected"}:
        issues.append(
            "scientificApproval.modelOwnerDecision must be approved, pending, or rejected"
        )
    thresholds_reviewed = scientific.get("thresholdsReviewed") is True
    dataset_reviewed = scientific.get("datasetRevisionReviewed") is True
    connected_site_ok = (
        owner_decision == "approved" and thresholds_reviewed and dataset_reviewed
    )
    if owner_decision == "rejected":
        issues.append("model-owner scientific decision is rejected")

    summary = {
        "modelId": model_id,
        "version": version,
        "sourceRevision": source_revision,
        "candidateImage": {
            "localId": local_id,
            "reference": reference,
            "registryDigest": registry_digest,
        },
        "weights": {
            "revision": weights_revision,
            "path": weights_path,
            "sha256": declared,
            "packagedSha256": packaged,
        },
        "runtime": {
            "health": health,
            "identityMatch": runtime.get("identityMatch") is True,
            "modelInfoFingerprint": model_info_fingerprint,
        },
        "hardware": {
            "gpuRequired": gpu_required,
            "gpuCoverage": gpu_coverage is True,
            "cpuCoverage": cpu_coverage is True,
        },
        "behavior": {
            "fixtureRevision": fixture_revision,
            "fixtureHash": fixture_hash,
            "predictionDigest": prediction_digest,
            "outputSchemaValid": behavior.get("outputSchemaValid") is True,
            "finite": behavior.get("finite") is True,
            "metrics": metric_results,
        },
        "scientificApproval": {
            "modelOwnerDecision": owner_decision,
            "thresholdsReviewed": thresholds_reviewed,
            "datasetRevisionReviewed": dataset_reviewed,
            "connectedSiteEligible": connected_site_ok,
        },
    }
    return summary, issues


def build_eligibility_result(
    *,
    reviewed_revision: str,
    repository: str,
    ci_summary: Mapping[str, Any],
    ci_issues: Sequence[str],
    behavior_summary: Mapping[str, Any] | None,
    behavior_issues: Sequence[str],
    model_directory: str | None = None,
) -> dict[str, Any]:
    blocking = sorted(set(ci_issues) | set(behavior_issues))
    unit_tests_verified = not ci_issues
    infrastructure_ok = not blocking
    needs_rerun = bool(ci_issues) and any(
        "rerun Unit tests" in item or "equivalence cannot be established" in item
        for item in ci_issues
    )
    scientific = (behavior_summary or {}).get("scientificApproval") or {}
    connected = bool(scientific.get("connectedSiteEligible")) and infrastructure_ok

    if infrastructure_ok:
        verdict = "eligible"
    elif needs_rerun and not behavior_issues:
        verdict = "needs_trusted_rerun"
    else:
        verdict = "ineligible"

    result = {
        "schemaVersion": SCHEMA_VERSION,
        "kind": EVIDENCE_KIND,
        "verdict": verdict,
        "connectedSiteEligible": connected,
        "unitTestsVerified": unit_tests_verified,
        "source": {
            "repository": repository,
            "revision": reviewed_revision,
            "mergeStrategy": ci_summary.get("mergeStrategy"),
        },
        "model": {
            "id": (behavior_summary or {}).get("modelId"),
            "version": (behavior_summary or {}).get("version"),
            "directory": model_directory,
        },
        "candidateImage": (behavior_summary or {}).get("candidateImage"),
        "ci": dict(ci_summary),
        "behavior": None
        if behavior_summary is None
        else {
            "fixtureHash": behavior_summary["behavior"]["fixtureHash"],
            "predictionDigest": behavior_summary["behavior"]["predictionDigest"],
            "hardware": behavior_summary["hardware"],
            "metrics": behavior_summary["behavior"]["metrics"],
            "runtime": behavior_summary["runtime"],
            "weights": {
                "revision": behavior_summary["weights"]["revision"],
                "path": behavior_summary["weights"]["path"],
                "sha256": behavior_summary["weights"]["sha256"],
            },
            "scientificApproval": behavior_summary["scientificApproval"],
        },
        "blockingIssues": blocking,
        "digestBinding": "pending_b3",
        "remediation": remediation_for(verdict, blocking),
    }
    assert_no_sensitive_payload(result, "eligibility result")
    return result


def remediation_for(verdict: str, blocking: Sequence[str]) -> list[str]:
    tips: list[str] = []
    if verdict == "needs_trusted_rerun":
        tips.append(
            "Rerun the full self-hosted Unit tests job on the exact reviewed "
            "master commit (or supply a supported merge-equivalence record with "
            "matching trees)."
        )
    if any("skipped" in item or "cancelled" in item for item in blocking):
        tips.append(
            "A skipped or cancelled Unit tests job is not evidence; wait for a "
            "complete successful run on the reviewed content."
        )
    if any("stale" in item for item in blocking):
        tips.append("Use the latest successful run attempt for the reviewed SHA.")
    if any("GPU" in item for item in blocking):
        tips.append(
            "Re-run representative inference on a runner that provides the "
            "required GPU coverage."
        )
    if any("weights" in item for item in blocking):
        tips.append(
            "Rebuild or re-package so packaged weights SHA-256 matches declared "
            "provenance."
        )
    if any("metric" in item.lower() for item in blocking):
        tips.append(
            "Investigate metric regression; threshold or fixture changes require "
            "independent model-owner review."
        )
    if any("scientific" in item or "model-owner" in item for item in blocking):
        tips.append(
            "Obtain an explicit model-owner scientific approval before "
            "connected-site eligibility."
        )
    if not tips and verdict == "ineligible":
        tips.append(
            "Resolve every blockingIssues entry, then re-evaluate eligibility "
            "without registry credentials using synthetic fixtures."
        )
    return tips


def evaluate_release_eligibility(
    *,
    reviewed_revision: str,
    ci_evidence: Mapping[str, Any],
    behavior_evidence: Mapping[str, Any] | None = None,
    repository: str = TRUSTED_REPOSITORY,
    model_directory: str | None = None,
    require_behavior: bool = True,
) -> dict[str, Any]:
    reviewed = require_revision(reviewed_revision, "reviewed_revision")
    ci_summary, ci_issues = evaluate_ci_evidence(
        ci_evidence,
        reviewed_revision=reviewed,
        expected_repository=repository,
    )

    behavior_summary = None
    behavior_issues: list[str] = []
    if behavior_evidence is None:
        if require_behavior:
            behavior_issues.append(
                "model behavior evidence is required for release eligibility"
            )
    else:
        # Behavior evidence must also target the reviewed revision when set.
        behavior_revision = behavior_evidence.get("sourceRevision")
        if behavior_revision is not None:
            behavior_revision = require_revision(
                behavior_revision, "behavior.sourceRevision"
            )
            if behavior_revision != reviewed:
                behavior_issues.append(
                    "behavior evidence sourceRevision does not match the reviewed "
                    "master revision"
                )
        summary, issues = evaluate_behavior_evidence(behavior_evidence)
        behavior_summary = summary
        behavior_issues.extend(issues)

    return build_eligibility_result(
        reviewed_revision=reviewed,
        repository=repository,
        ci_summary=ci_summary,
        ci_issues=ci_issues,
        behavior_summary=behavior_summary,
        behavior_issues=behavior_issues,
        model_directory=model_directory,
    )


def eligibility_proves_unit_tests(
    evidence: Mapping[str, Any],
    *,
    head_revision: str,
) -> bool:
    """Whether B1 may treat Unit tests as verified for this head."""
    if evidence.get("kind") != EVIDENCE_KIND:
        return False
    if evidence.get("schemaVersion") != SCHEMA_VERSION:
        return False
    source = evidence.get("source") or {}
    revision = source.get("revision")
    if not isinstance(revision, str) or not GIT_REVISION_PATTERN.fullmatch(revision):
        return False
    if revision != head_revision:
        return False
    if evidence.get("unitTestsVerified") is not True:
        return False
    # CI-derived blocking issues must be absent; behavior-only failures may
    # still leave unitTestsVerified true while verdict is ineligible.
    ci = evidence.get("ci") or {}
    if ci.get("jobConclusion") != "success":
        return False
    if ci.get("runConclusion") != "success":
        return False
    return True


def eligibility_proves_publish(
    evidence: Mapping[str, Any],
    *,
    head_revision: str,
    model_id: str | None = None,
    version: str | None = None,
) -> bool:
    """Whether automatic publication may treat this model as publish-eligible."""
    if not eligibility_proves_unit_tests(evidence, head_revision=head_revision):
        return False
    if evidence.get("verdict") != "eligible":
        return False
    if evidence.get("blockingIssues"):
        return False
    model = evidence.get("model") or {}
    if model_id is not None and model.get("id") != model_id:
        return False
    if version is not None and model.get("version") != version:
        return False
    return True


def write_json(path: Path, payload: Mapping[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def render_summary(result: Mapping[str, Any]) -> str:
    lines = [
        "## Model release eligibility",
        "",
        f"- Verdict: `{result['verdict']}`",
        f"- Connected-site eligible: `{result['connectedSiteEligible']}`",
        f"- Unit tests verified: `{result['unitTestsVerified']}`",
        f"- Reviewed revision: `{result['source']['revision']}`",
        f"- Merge strategy: `{result['source'].get('mergeStrategy')}`",
        f"- Digest binding: `{result.get('digestBinding')}`",
        "",
    ]
    blocking = result.get("blockingIssues") or []
    if blocking:
        lines.extend(["### Blocking issues", ""])
        for item in blocking:
            lines.append(f"- {item}")
        lines.append("")
    remediation = result.get("remediation") or []
    if remediation:
        lines.extend(["### Remediation", ""])
        for item in remediation:
            lines.append(f"- {item}")
        lines.append("")
    return "\n".join(lines) + "\n"


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--reviewed-revision",
        required=True,
        help="Exact reviewed master commit SHA to bind eligibility to",
    )
    parser.add_argument(
        "--ci-evidence",
        required=True,
        help="JSON file with Unit tests workflow/run/job evidence",
    )
    parser.add_argument(
        "--behavior-evidence",
        help="JSON file with packaged-weight, runtime, hardware, and metric evidence",
    )
    parser.add_argument(
        "--repository",
        default=TRUSTED_REPOSITORY,
        help="Expected GitHub repository full name",
    )
    parser.add_argument(
        "--model-directory",
        help="Optional inference-models directory for the candidate",
    )
    parser.add_argument(
        "--allow-missing-behavior",
        action="store_true",
        help="Evaluate CI-only (not sufficient for publish eligibility)",
    )
    parser.add_argument(
        "--json",
        dest="json_path",
        help="Write eligibility evidence JSON to this path",
    )
    parser.add_argument(
        "--summary",
        dest="summary_path",
        help="Write a Markdown summary to this path",
    )
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        ci_evidence = load_json(Path(args.ci_evidence))
        behavior_evidence = (
            load_json(Path(args.behavior_evidence)) if args.behavior_evidence else None
        )
        result = evaluate_release_eligibility(
            reviewed_revision=args.reviewed_revision,
            ci_evidence=ci_evidence,
            behavior_evidence=behavior_evidence,
            repository=args.repository,
            model_directory=args.model_directory,
            require_behavior=not args.allow_missing_behavior,
        )
    except EligibilityError as exc:
        print(f"[evaluate-release-eligibility] ERROR: {exc}", file=sys.stderr)
        return 2

    serialized = json.dumps(result, indent=2, sort_keys=True) + "\n"
    if args.json_path:
        write_json(Path(args.json_path), result)
        print(f"[evaluate-release-eligibility] Wrote evidence: {args.json_path}")
    else:
        print(serialized, end="")

    summary = render_summary(result)
    if args.summary_path:
        summary_path = Path(args.summary_path)
        summary_path.parent.mkdir(parents=True, exist_ok=True)
        summary_path.write_text(summary, encoding="utf-8")
        print(f"[evaluate-release-eligibility] Wrote summary: {args.summary_path}")
    else:
        print(summary, file=sys.stderr)

    if result["verdict"] != "eligible":
        print(
            "[evaluate-release-eligibility] ERROR: release is not eligible "
            f"(verdict={result['verdict']})",
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
