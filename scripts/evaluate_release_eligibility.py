#!/usr/bin/env python3
"""Evaluate model-release eligibility from reviewed source, live CI, and behavior.

Issue #824 / B2. On a trusted master push, fetches Unit-tests evidence from the
GitHub API (actions/checks/pull-requests read) for the merged PR that produced
the reviewed commit. Optionally validates caller-supplied behavior JSON against
the reviewed commit's model_info.json. Behavior evidence is not yet produced by
a trusted isolated job, so the highest verdict is
``ci_verified_behavior_unverified`` — never ``eligible``.

Does not publish images, dispatch protected release workflows, run inference,
use GPU/self-hosted runners, or store raw predictions, credentials, or fixture
input bytes. B3 binds this result schema to a published digest without rebuilding.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import os
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable, Mapping, Sequence
from pathlib import Path
from typing import Any

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
SCHEMA_VERSION = 1
EVIDENCE_KIND = "model-release-eligibility"
TRUSTED_REPOSITORY = "HeartWise-AI/pacs-ai-backend"
# PR caller workflow (not the reusable workflow_call file).
TRUSTED_UNIT_TESTS_WORKFLOW_PATH = ".github/workflows/self-hosted-unit-tests-pr.yml"
TRUSTED_CHECK_NAME = "unit-tests / Unit tests"
TRUSTED_ACTIONS_APP_ID = 15368
TRUSTED_EVENT = "pull_request"
ELIGIBILITY_WORKFLOW_PATH = ".github/workflows/evaluate-release-eligibility.yml"
GITHUB_API = "https://api.github.com"
GIT_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
GIT_TREE_PATTERN = re.compile(r"^[0-9a-f]{40}$")  # Git object IDs are SHA-1.
SHA256_HEX_PATTERN = re.compile(r"^[0-9a-f]{64}$")
DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")
RUN_ID_FROM_URL = re.compile(r"/actions/runs/(\d+)")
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
VERDICT_CI_VERIFIED = "ci_verified_behavior_unverified"
VERDICT_INELIGIBLE = "ineligible"
VERDICT_NEEDS_RERUN = "needs_trusted_rerun"
# Reserved for a future trusted behavior job + B3; never emitted by B2 alone.
VERDICT_ELIGIBLE = "eligible"


class EligibilityError(RuntimeError):
    """Eligibility evidence cannot be evaluated safely."""


JsonObject = dict[str, Any]
HttpGetter = Callable[[str, dict[str, str], dict[str, str] | None], tuple[Any, dict[str, str]]]


def require_mapping(value: Any, label: str) -> JsonObject:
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


def require_tree_oid(value: Any, label: str) -> str:
    oid = require_string(value, label).lower()
    if not GIT_TREE_PATTERN.fullmatch(oid):
        raise EligibilityError(f"{label} must be a 40-character Git tree object ID")
    return oid


def require_sha256(value: Any, label: str) -> str:
    digest = require_string(value, label).lower()
    if digest.startswith("sha256:"):
        digest = digest.removeprefix("sha256:")
    if not SHA256_HEX_PATTERN.fullmatch(digest):
        raise EligibilityError(f"{label} must be a 64-character lowercase SHA-256")
    return digest


def load_json(path: Path) -> JsonObject:
    try:
        payload = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise EligibilityError(f"Unable to read JSON from {path}: {exc}") from exc
    return require_mapping(payload, str(path))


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


def safe_relative_path(raw: str, *, label: str) -> Path:
    """Reject absolute paths and ``..`` components (workflow evidence inputs)."""
    text = require_string(raw, label)
    path = Path(text)
    if path.is_absolute() or text.startswith(("/", "\\")) or re.match(r"^[A-Za-z]:[\\/]", text):
        raise EligibilityError(f"{label} must be a relative path inside the checkout")
    if ".." in path.parts:
        raise EligibilityError(f"{label} must not contain '..'")
    return path


def resolve_evidence_file(raw: str, *, label: str, repository_root: Path) -> Path:
    """Resolve an evidence path; Actions forbids absolute paths and ``..``."""
    text = require_string(raw, label)
    path = Path(text)
    if ".." in path.parts:
        raise EligibilityError(f"{label} must not contain '..'")
    if path.is_absolute() or text.startswith(("/", "\\")) or re.match(r"^[A-Za-z]:[\\/]", text):
        if os.getenv("GITHUB_ACTIONS") == "true":
            raise EligibilityError(f"{label} must be a relative path inside the checkout")
        return path
    return repository_root / path


def default_http_get(
    url: str, headers: dict[str, str], params: dict[str, str] | None
) -> tuple[Any, dict[str, str]]:
    if params:
        url = f"{url}?{urllib.parse.urlencode(params)}"
    request = urllib.request.Request(url, headers=headers, method="GET")
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            body = response.read()
            response_headers = {
                key.lower(): value for key, value in response.headers.items()
            }
    except urllib.error.HTTPError as exc:
        detail = ""
        try:
            detail = exc.read(200).decode("utf-8", errors="replace")
        except Exception:
            detail = str(exc)
        headers = exc.headers or {}
        if exc.code in {403, 429} and (
            headers.get("X-RateLimit-Remaining") == "0"
            or headers.get("Retry-After")
            or "rate limit" in detail.lower()
        ):
            raise EligibilityError(
                f"GitHub API rate limited ({exc.code}); failing closed"
            ) from exc
        raise EligibilityError(
            f"GitHub API error {exc.code} for {url}: failing closed"
        ) from exc
    except urllib.error.URLError as exc:
        raise EligibilityError(f"GitHub API transport error for {url}: {exc}") from exc

    try:
        payload = json.loads(body.decode("utf-8")) if body else None
    except json.JSONDecodeError as exc:
        raise EligibilityError(f"GitHub API returned invalid JSON for {url}") from exc
    return payload, response_headers


class GitHubAPI:
    """Minimal fail-closed GitHub REST helper (injectable for tests)."""

    def __init__(
        self,
        *,
        token: str,
        repository: str = TRUSTED_REPOSITORY,
        http_get: HttpGetter | None = None,
        api_root: str = GITHUB_API,
    ) -> None:
        if not token:
            raise EligibilityError("GITHUB_TOKEN is required to fetch CI evidence")
        owner, _, repo = repository.partition("/")
        if not owner or not repo:
            raise EligibilityError(f"Invalid repository {repository!r}")
        self.repository = repository
        self.owner = owner
        self.repo = repo
        self.api_root = api_root.rstrip("/")
        self._http_get = http_get or default_http_get
        self._headers = {
            "Accept": "application/vnd.github+json",
            "Authorization": f"Bearer {token}",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "pacs-ai-release-eligibility",
        }

    def get(self, path: str, *, params: dict[str, str] | None = None) -> Any:
        url = f"{self.api_root}{path}"
        try:
            payload, headers = self._http_get(url, self._headers, params)
        except EligibilityError:
            raise
        except urllib.error.HTTPError as exc:
            raise EligibilityError(
                f"GitHub API error {exc.code} for {url}: failing closed"
            ) from exc
        except urllib.error.URLError as exc:
            raise EligibilityError(
                f"GitHub API transport error for {url}: {exc}"
            ) from exc
        remaining = headers.get("x-ratelimit-remaining")
        if remaining == "0":
            raise EligibilityError("GitHub API rate limit exhausted; failing closed")
        return payload, headers

    def get_json(self, path: str, *, params: dict[str, str] | None = None) -> Any:
        payload, _ = self.get(path, params=params)
        return payload

    def paginate(
        self,
        path: str,
        *,
        params: dict[str, str] | None = None,
        list_key: str | None = None,
        per_page: int = 100,
    ) -> list[Any]:
        """Follow Link rel=next; fail closed if a page is truncated."""
        query = dict(params or {})
        query["per_page"] = str(per_page)
        items: list[Any] = []
        next_path: str | None = path
        next_params: dict[str, str] | None = query
        pages = 0
        declared_total: int | None = None

        while next_path:
            pages += 1
            if pages > 50:
                raise EligibilityError("GitHub API pagination exceeded page budget")
            if next_path.startswith("https://"):
                if not next_path.startswith("https://api.github.com/"):
                    raise EligibilityError(
                        f"Refusing to follow pagination Link off api.github.com: {next_path}"
                    )
                try:
                    payload, headers = self._http_get(next_path, self._headers, None)
                except EligibilityError:
                    raise
                except (urllib.error.HTTPError, urllib.error.URLError) as exc:
                    raise EligibilityError(
                        f"GitHub API pagination error for {next_path}: failing closed"
                    ) from exc
                if headers.get("x-ratelimit-remaining") == "0":
                    raise EligibilityError(
                        "GitHub API rate limit exhausted; failing closed"
                    )
            elif next_path.startswith("http://"):
                raise EligibilityError(
                    f"Refusing insecure pagination Link URL: {next_path}"
                )
            else:
                payload, headers = self.get(next_path, params=next_params)

            if list_key is not None:
                if not isinstance(payload, Mapping) or list_key not in payload:
                    raise EligibilityError(
                        f"GitHub API response missing list key {list_key!r}"
                    )
                batch = payload[list_key]
                if "total_count" in payload:
                    try:
                        declared_total = int(payload["total_count"])
                    except (TypeError, ValueError) as exc:
                        raise EligibilityError(
                            "GitHub API total_count is not an integer"
                        ) from exc
            else:
                batch = payload
            if not isinstance(batch, list):
                raise EligibilityError("GitHub API page payload is not a list")
            if len(batch) > per_page:
                raise EligibilityError(
                    f"GitHub API page truncated or oversized ({len(batch)} > {per_page})"
                )
            items.extend(batch)

            link = headers.get("link", "")
            next_url = _parse_next_link(link)
            if next_url:
                # Incomplete last page while Link says next is inconsistent; still follow.
                if len(batch) == 0:
                    raise EligibilityError(
                        "GitHub API returned empty page with a next link; failing closed"
                    )
                next_path = next_url
                next_params = None
            else:
                next_path = None
                # If total_count says there is more but no Link next, fail closed.
                if declared_total is not None and len(items) < declared_total:
                    raise EligibilityError(
                        f"GitHub API pagination truncated: got {len(items)} of "
                        f"{declared_total} items"
                    )
        return items


def _parse_next_link(link_header: str) -> str | None:
    if not link_header:
        return None
    for part in link_header.split(","):
        section = part.strip()
        if 'rel="next"' not in section:
            continue
        if section.startswith("<") and ">" in section:
            return section[1 : section.index(">")]
    return None


def run_git(
    args: Sequence[str],
    *,
    repository_root: Path,
    check: bool = True,
) -> subprocess.CompletedProcess[str]:
    result = subprocess.run(
        ["git", *args],
        cwd=repository_root,
        check=False,
        text=True,
        capture_output=True,
    )
    if check and result.returncode != 0:
        raise EligibilityError(
            f"git {' '.join(args)} failed: {result.stderr.strip() or result.stdout.strip()}"
        )
    return result


def git_tree_oid(revision: str, *, repository_root: Path) -> str:
    require_revision(revision, "revision")
    result = run_git(
        ["rev-parse", f"{revision}^{{tree}}"],
        repository_root=repository_root,
    )
    return require_tree_oid(result.stdout.strip(), f"{revision}^{{tree}}")


def git_is_ancestor(ancestor: str, descendant: str, *, repository_root: Path) -> bool:
    result = run_git(
        ["merge-base", "--is-ancestor", ancestor, descendant],
        repository_root=repository_root,
        check=False,
    )
    return result.returncode == 0


def git_parents(revision: str, *, repository_root: Path) -> list[str]:
    result = run_git(
        ["rev-parse", f"{revision}^@"],
        repository_root=repository_root,
        check=False,
    )
    if result.returncode != 0:
        return []
    lines = [line.strip().lower() for line in result.stdout.splitlines() if line.strip()]
    return [require_revision(line, "parent") for line in lines]


def git_commit_exists(revision: str, *, repository_root: Path) -> bool:
    result = run_git(
        ["cat-file", "-e", f"{revision}^{{commit}}"],
        repository_root=repository_root,
        check=False,
    )
    return result.returncode == 0


def ensure_commit_fetched(
    revision: str,
    *,
    repository_root: Path,
    repository: str = TRUSTED_REPOSITORY,
    token: str | None = None,
) -> None:
    """Fetch a commit object when the PR head is not in the shallow checkout."""
    require_revision(revision, "revision")
    if git_commit_exists(revision, repository_root=repository_root):
        return
    auth_token = token or os.getenv("GITHUB_TOKEN") or os.getenv("GH_TOKEN") or ""
    remote = f"https://github.com/{repository}.git"
    env = os.environ.copy()
    fetch_args = ["fetch", "--no-tags", remote, revision]
    if auth_token:
        # Avoid embedding the token in process args visible to other users.
        env["GIT_CONFIG_COUNT"] = "1"
        env["GIT_CONFIG_KEY_0"] = "http.https://github.com/.extraheader"
        env["GIT_CONFIG_VALUE_0"] = f"AUTHORIZATION: bearer {auth_token}"
    result = subprocess.run(
        ["git", *fetch_args],
        cwd=repository_root,
        check=False,
        text=True,
        capture_output=True,
        env=env,
    )
    if result.returncode != 0 or not git_commit_exists(
        revision, repository_root=repository_root
    ):
        raise EligibilityError(
            f"Unable to fetch tested revision {revision} for tree comparison: "
            f"{result.stderr.strip() or result.stdout.strip() or 'unknown error'}"
        )


def git_show_text(revision: str, path: str, *, repository_root: Path) -> str | None:
    result = run_git(
        ["show", f"{revision}:{path}"],
        repository_root=repository_root,
        check=False,
    )
    if result.returncode != 0:
        return None
    return result.stdout


def model_info_fingerprint(payload: Mapping[str, Any]) -> str:
    canonical = json.dumps(payload, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(canonical.encode("utf-8")).hexdigest()


def producer_from_env() -> JsonObject:
    return {
        "eventName": os.getenv("GITHUB_EVENT_NAME"),
        "runId": os.getenv("GITHUB_RUN_ID"),
        "runAttempt": os.getenv("GITHUB_RUN_ATTEMPT"),
        "workflowPath": os.getenv("GITHUB_WORKFLOW_REF")
        or os.getenv("GITHUB_WORKFLOW")
        or ELIGIBILITY_WORKFLOW_PATH,
        "workflowFile": ELIGIBILITY_WORKFLOW_PATH,
        "ref": os.getenv("GITHUB_REF"),
        "repository": os.getenv("GITHUB_REPOSITORY") or TRUSTED_REPOSITORY,
        "sha": os.getenv("GITHUB_SHA"),
    }


def producer_is_trusted_master_push(producer: Mapping[str, Any] | None) -> bool:
    """Advisory producer gate until B3 signing.

    Reads self-declared ``producer`` fields from the evidence JSON (event, ref,
    workflow path). This is not cryptographic attestation: auto-publish stays
    locked, and B3 must bind digests before producer can authorize release.
    """
    if not isinstance(producer, Mapping):
        return False
    event = str(producer.get("eventName") or "").strip()
    ref = str(producer.get("ref") or "").strip()
    workflow_file = str(
        producer.get("workflowFile") or producer.get("workflowPath") or ""
    ).strip()
    if event != "push":
        return False
    if ref and ref != "refs/heads/master":
        return False
    if ELIGIBILITY_WORKFLOW_PATH not in workflow_file and not workflow_file.endswith(
        "evaluate-release-eligibility.yml"
    ):
        # Allow env GITHUB_WORKFLOW display name only when workflowFile is set correctly.
        if producer.get("workflowFile") != ELIGIBILITY_WORKFLOW_PATH:
            return False
    return True


def select_merged_pull(
    pulls: Sequence[Mapping[str, Any]],
    *,
    reviewed_revision: str,
) -> JsonObject:
    matches = [
        dict(pull)
        for pull in pulls
        if isinstance(pull, Mapping)
        and pull.get("merged_at")
        and str(pull.get("merge_commit_sha") or "").lower() == reviewed_revision
    ]
    if not matches:
        raise EligibilityError(
            "No merged pull request has merge_commit_sha equal to the reviewed revision"
        )
    if len(matches) > 1:
        numbers = sorted(int(item.get("number") or 0) for item in matches)
        raise EligibilityError(
            "Ambiguous merged pull requests for the reviewed revision: expected "
            f"exactly one, got {len(matches)} (numbers={numbers})"
        )
    return matches[0]


def extract_run_id(check_run: Mapping[str, Any]) -> int:
    for key in ("details_url", "html_url"):
        url = str(check_run.get(key) or "")
        match = RUN_ID_FROM_URL.search(url)
        if match:
            return int(match.group(1))
    raise EligibilityError(
        "Unable to resolve Actions run id from Unit tests check run URLs"
    )


def fetch_ci_evidence_from_github(
    *,
    reviewed_revision: str,
    api: GitHubAPI,
    repository_root: Path,
) -> JsonObject:
    """Fetch and validate Unit-tests evidence for the reviewed master commit."""
    reviewed = require_revision(reviewed_revision, "reviewed_revision")
    pulls = api.paginate(
        f"/repos/{api.owner}/{api.repo}/commits/{reviewed}/pulls",
        params={"per_page": "100"},
    )
    pull = select_merged_pull(pulls, reviewed_revision=reviewed)
    pull_number = int(pull["number"])
    head = require_mapping(pull.get("head") or {}, "pull.head")
    tested = require_revision(head.get("sha"), "pull.head.sha")

    # Fetch the PR head so squash/rebase trees resolve in the checkout.
    ensure_commit_fetched(
        tested,
        repository_root=repository_root,
        repository=api.repository,
        token=os.getenv("GITHUB_TOKEN") or os.getenv("GH_TOKEN"),
    )

    check_runs = api.paginate(
        f"/repos/{api.owner}/{api.repo}/commits/{tested}/check-runs",
        params={"filter": "latest", "per_page": "100"},
        list_key="check_runs",
    )
    unit_checks = []
    for run in check_runs:
        if not isinstance(run, Mapping):
            continue
        if str(run.get("name") or "") != TRUSTED_CHECK_NAME:
            continue
        app = run.get("app") or {}
        try:
            if int((app or {}).get("id")) != TRUSTED_ACTIONS_APP_ID:
                continue
        except (TypeError, ValueError):
            continue
        unit_checks.append(run)
    if not unit_checks:
        raise EligibilityError(
            f"Required check {TRUSTED_CHECK_NAME!r} from app {TRUSTED_ACTIONS_APP_ID} "
            f"is missing for {tested}"
        )
    unit_checks.sort(key=lambda item: int(item.get("id") or 0), reverse=True)
    check = unit_checks[0]
    app_id = TRUSTED_ACTIONS_APP_ID
    status = normalize_conclusion(check.get("status"))
    conclusion = normalize_conclusion(check.get("conclusion"))
    if status != "completed":
        raise EligibilityError(
            f"Unit tests check is not completed (status={status or 'missing'})"
        )
    if conclusion in {"skipped", "cancelled", "canceled", "pending", ""}:
        raise EligibilityError(
            f"Unit tests check conclusion is {conclusion or 'missing'}; "
            "skipped/cancelled/pending evidence cannot publish"
        )
    if conclusion != "success":
        raise EligibilityError(
            f"Unit tests check conclusion must be success, got {conclusion}"
        )

    check_suite = require_mapping(check.get("check_suite") or {}, "check.check_suite")
    try:
        check_suite_id = int(check_suite.get("id"))
    except (TypeError, ValueError) as exc:
        raise EligibilityError("check.check_suite.id is required") from exc

    run_id = extract_run_id(check)
    # /actions/runs/{id} returns the newest attempt for that run.
    workflow_run = require_mapping(
        api.get_json(f"/repos/{api.owner}/{api.repo}/actions/runs/{run_id}"),
        "workflow_run",
    )
    path = require_string(workflow_run.get("path"), "workflow_run.path")
    event = require_string(workflow_run.get("event"), "workflow_run.event")
    run_head = require_revision(
        workflow_run.get("head_sha") or workflow_run.get("headSha"),
        "workflow_run.head_sha",
    )
    run_status = normalize_conclusion(workflow_run.get("status"))
    run_conclusion = normalize_conclusion(workflow_run.get("conclusion"))
    if path != TRUSTED_UNIT_TESTS_WORKFLOW_PATH:
        raise EligibilityError(
            f"workflow path must be {TRUSTED_UNIT_TESTS_WORKFLOW_PATH}, got {path}"
        )
    if event != TRUSTED_EVENT:
        raise EligibilityError(
            f"workflow event must be {TRUSTED_EVENT}, got {event} "
            "(workflow_dispatch and other events are rejected)"
        )
    if "manual-tests" in path.lower() or "manual_tests" in path.lower():
        raise EligibilityError("manual-tests workflows are rejected")
    if run_head != tested:
        raise EligibilityError(
            "workflow run head_sha does not match the merged PR head"
        )
    if run_status != "completed":
        raise EligibilityError(
            f"newest workflow run attempt is not completed (status={run_status or 'missing'})"
        )
    if run_conclusion != "success":
        raise EligibilityError(
            f"newest workflow run attempt conclusion must be success, "
            f"got {run_conclusion or 'missing'}"
        )

    try:
        run_attempt = int(workflow_run.get("run_attempt") or workflow_run.get("runAttempt"))
    except (TypeError, ValueError) as exc:
        raise EligibilityError("workflow run_attempt is missing") from exc
    if run_attempt < 1:
        raise EligibilityError("workflow run_attempt must be >= 1")

    try:
        run_suite_id = int(workflow_run.get("check_suite_id"))
    except (TypeError, ValueError) as exc:
        raise EligibilityError("workflow_run.check_suite_id is required") from exc
    if check_suite_id != run_suite_id:
        raise EligibilityError(
            "Unit tests check belongs to a different check suite than the newest "
            f"workflow run attempt (check_suite={check_suite_id}, "
            f"run_suite={run_suite_id})"
        )

    # Confirm the job on this attempt matches the run attempt.
    jobs_payload = api.get_json(
        f"/repos/{api.owner}/{api.repo}/actions/runs/{run_id}/attempts/{run_attempt}/jobs",
        params={"per_page": "100"},
    )
    jobs = jobs_payload.get("jobs") if isinstance(jobs_payload, Mapping) else None
    if not isinstance(jobs, list):
        # Fallback for APIs that omit /attempts/{n}/jobs.
        jobs_payload = api.get_json(
            f"/repos/{api.owner}/{api.repo}/actions/runs/{run_id}/jobs",
            params={"per_page": "100"},
        )
        jobs = jobs_payload.get("jobs") if isinstance(jobs_payload, Mapping) else None
    if not isinstance(jobs, list):
        raise EligibilityError("Unable to list jobs for the Unit tests workflow attempt")
    matching_jobs = [
        job
        for job in jobs
        if isinstance(job, Mapping)
        and (
            str(job.get("name") or "") == "Unit tests"
            or str(job.get("name") or "") == TRUSTED_CHECK_NAME
        )
    ]
    if not matching_jobs:
        raise EligibilityError(
            "Unit tests job is missing on the newest workflow run attempt"
        )
    job = matching_jobs[0]
    try:
        job_attempt = int(job.get("run_attempt") or run_attempt)
    except (TypeError, ValueError) as exc:
        raise EligibilityError("job.run_attempt is missing") from exc
    if job_attempt != run_attempt:
        raise EligibilityError(
            f"Unit tests job attempt {job_attempt} does not match workflow "
            f"run_attempt {run_attempt}"
        )
    job_status = normalize_conclusion(job.get("status"))
    job_conclusion = normalize_conclusion(job.get("conclusion"))
    if job_status != "completed" or job_conclusion != "success":
        raise EligibilityError(
            f"Unit tests job on newest attempt is not successful "
            f"(status={job_status or 'missing'}, conclusion={job_conclusion or 'missing'})"
        )

    # Approvals: record reviews; do not invent a requirement beyond the ruleset.
    reviews = api.paginate(
        f"/repos/{api.owner}/{api.repo}/pulls/{pull_number}/reviews",
        params={"per_page": "100"},
    )
    approvals = [
        {
            "user": (review.get("user") or {}).get("login"),
            "state": review.get("state"),
            "submittedAt": review.get("submitted_at"),
            "commitId": review.get("commit_id"),
        }
        for review in reviews
        if isinstance(review, Mapping)
        and str(review.get("state") or "").upper() == "APPROVED"
    ]

    # TOCTOU: re-read the PR head after checks.
    live_pull = require_mapping(
        api.get_json(f"/repos/{api.owner}/{api.repo}/pulls/{pull_number}"),
        "pull",
    )
    live_head = require_revision(
        (live_pull.get("head") or {}).get("sha"),
        "live pull.head.sha",
    )
    if live_head != tested:
        raise EligibilityError(
            "PR head moved during evaluation (TOCTOU); refusing stale evidence"
        )
    live_merge = str(live_pull.get("merge_commit_sha") or "").lower()
    if live_merge != reviewed:
        raise EligibilityError(
            "PR merge_commit_sha no longer matches the reviewed revision"
        )

    parents = git_parents(reviewed, repository_root=repository_root)
    reviewed_tree = git_tree_oid(reviewed, repository_root=repository_root)
    tested_tree = git_tree_oid(tested, repository_root=repository_root)
    if reviewed_tree != tested_tree:
        raise EligibilityError(
            "reviewed and tested commit trees differ; equivalence cannot be "
            "established — rerun Unit tests on the reviewed content"
        )
    if len(parents) >= 2:
        if tested not in parents:
            raise EligibilityError(
                "merge commit does not list the tested PR head as a parent"
            )
        strategy = "merge_commit_tree_match"
    elif git_is_ancestor(tested, reviewed, repository_root=repository_root):
        strategy = "rebase_tree_match"
    else:
        # Single-parent squash (or equivalent): tree equality is the proof.
        strategy = "squash_tree_match"

    return {
        "repository": api.repository,
        "pull": {
            "number": pull_number,
            "merged": True,
            "mergeCommitSha": reviewed,
            "headSha": tested,
            "approvals": approvals,
        },
        "workflow": {
            "path": path,
            "event": event,
            "name": require_string(
                workflow_run.get("name") or "PACS AI backend self-hosted unit tests (PR)",
                "workflow_run.name",
            ),
        },
        "run": {
            "id": run_id,
            "attempt": run_attempt,
            "headSha": tested,
            "status": run_status,
            "conclusion": run_conclusion,
            "checkSuiteId": run_suite_id,
        },
        "check": {
            "name": TRUSTED_CHECK_NAME,
            "appId": app_id,
            "status": status,
            "conclusion": conclusion,
            "id": check.get("id"),
            "checkSuiteId": check_suite_id,
        },
        "merge": {
            "strategy": strategy,
            "mergeCommit": reviewed,
            "parents": parents,
            "reviewedTree": reviewed_tree,
            "testedTree": tested_tree,
            "testedTip": tested,
        },
    }


def evaluate_fetched_ci(
    ci: Mapping[str, Any],
    *,
    reviewed_revision: str,
    expected_repository: str = TRUSTED_REPOSITORY,
) -> tuple[JsonObject, list[str]]:
    """Validate a CI evidence object (from fetch or fixture) against identity rules."""
    assert_no_sensitive_payload(ci, "ci evidence")
    issues: list[str] = []
    repository = require_string(ci.get("repository"), "ci.repository")
    if repository != expected_repository:
        issues.append(
            f"CI repository mismatch: expected {expected_repository}, got {repository}"
        )

    workflow = require_mapping(ci.get("workflow") or {}, "ci.workflow")
    path = require_string(workflow.get("path"), "ci.workflow.path")
    event = require_string(workflow.get("event"), "ci.workflow.event")
    name = require_string(workflow.get("name"), "ci.workflow.name")
    if "manual-tests" in path.lower() or "manual_tests" in path.lower() or "manual-tests" in name.lower():
        issues.append("manual-tests workflows are rejected")
    if event == "workflow_dispatch":
        issues.append("workflow_dispatch Unit tests runs are rejected")
    if event != TRUSTED_EVENT:
        issues.append(f"workflow event must be {TRUSTED_EVENT}, got {event}")
    if path != TRUSTED_UNIT_TESTS_WORKFLOW_PATH:
        issues.append(
            f"workflow path must be {TRUSTED_UNIT_TESTS_WORKFLOW_PATH}, got {path}"
        )

    check = require_mapping(ci.get("check") or {}, "ci.check")
    check_name = require_string(check.get("name"), "ci.check.name")
    if check_name != TRUSTED_CHECK_NAME:
        issues.append(
            f"check name must be {TRUSTED_CHECK_NAME!r}, got {check_name!r}"
        )
    try:
        app_id = int(check.get("appId"))
    except (TypeError, ValueError):
        issues.append("ci.check.appId is required")
        app_id = -1
    if app_id != -1 and app_id != TRUSTED_ACTIONS_APP_ID:
        issues.append(
            f"check appId must be {TRUSTED_ACTIONS_APP_ID}, got {app_id}"
        )
    check_status = normalize_conclusion(check.get("status"))
    check_conclusion = normalize_conclusion(check.get("conclusion"))
    if check_status != "completed":
        issues.append(f"check status must be completed, got {check_status or 'missing'}")
    if check_conclusion in {"skipped", "cancelled", "canceled", "pending"}:
        issues.append(f"check conclusion is {check_conclusion}")
    elif check_conclusion != "success":
        issues.append(
            f"check conclusion must be success, got {check_conclusion or 'missing'}"
        )

    run = require_mapping(ci.get("run") or {}, "ci.run")
    tested = require_revision(run.get("headSha") or run.get("head_sha"), "ci.run.headSha")
    run_conclusion = normalize_conclusion(run.get("conclusion"))
    run_status = normalize_conclusion(run.get("status"))
    if not run_status:
        issues.append("CI run status is missing")
    elif run_status != "completed":
        issues.append(f"CI run is not complete (status={run_status})")
    if not run_conclusion:
        issues.append("CI run conclusion is missing")
    elif run_conclusion != "success":
        issues.append(f"CI run conclusion must be success, got {run_conclusion}")

    try:
        check_suite_id = int(check.get("checkSuiteId"))
    except (TypeError, ValueError):
        issues.append("ci.check.checkSuiteId is required")
        check_suite_id = -1
    try:
        run_suite_id = int(run.get("checkSuiteId"))
    except (TypeError, ValueError):
        issues.append("ci.run.checkSuiteId is required")
        run_suite_id = -2
    if check_suite_id >= 0 and run_suite_id >= 0 and check_suite_id != run_suite_id:
        issues.append(
            "check checkSuiteId does not match workflow run checkSuiteId"
        )

    merge = require_mapping(ci.get("merge") or {}, "ci.merge")
    strategy = require_string(merge.get("strategy"), "ci.merge.strategy")
    if strategy not in {
        "merge_commit_tree_match",
        "squash_tree_match",
        "rebase_tree_match",
        "ancestor_tree_match",
    }:
        issues.append(f"unsupported merge strategy {strategy!r}")
    reviewed_tree = require_tree_oid(merge.get("reviewedTree"), "ci.merge.reviewedTree")
    tested_tree = require_tree_oid(merge.get("testedTree"), "ci.merge.testedTree")
    if reviewed_tree != tested_tree:
        issues.append("reviewed and tested commit trees differ")
    merge_commit = require_revision(merge.get("mergeCommit"), "ci.merge.mergeCommit")
    if merge_commit != reviewed_revision:
        issues.append("merge.mergeCommit must equal the reviewed revision")
    if tested != require_revision(merge.get("testedTip"), "ci.merge.testedTip"):
        issues.append("merge.testedTip does not match CI tested revision")

    pull = require_mapping(ci.get("pull") or {}, "ci.pull")
    if pull.get("merged") is not True:
        issues.append("pull must be merged")
    if require_revision(pull.get("mergeCommitSha"), "pull.mergeCommitSha") != reviewed_revision:
        issues.append("pull.mergeCommitSha must equal the reviewed revision")
    if require_revision(pull.get("headSha"), "pull.headSha") != tested:
        issues.append("pull.headSha must equal the tested revision")

    summary = {
        "repository": repository,
        "workflowPath": path,
        "workflowName": name,
        "event": event,
        "runId": run.get("id"),
        "runAttempt": run.get("attempt") or run.get("runAttempt"),
        "checkName": check_name,
        "checkAppId": app_id if app_id != -1 else None,
        "testedRevision": tested,
        "reviewedRevision": reviewed_revision,
        "mergeStrategy": strategy,
        "reviewedTree": reviewed_tree,
        "testedTree": tested_tree,
        "pullNumber": pull.get("number"),
        "approvals": pull.get("approvals") or [],
        "runConclusion": run_conclusion or check_conclusion,
        "checkConclusion": check_conclusion,
    }
    return summary, issues


def is_finite_number(value: Any) -> bool:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    return math.isfinite(float(value))


def evaluate_metric_bounds(metrics: Mapping[str, Any]) -> tuple[JsonObject, list[str]]:
    issues: list[str] = []
    results: JsonObject = {}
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
        if "min" not in spec and "minimum" not in spec and "max" not in spec and "maximum" not in spec:
            issues.append(f"metric {name!r} requires at least one bound (min and/or max)")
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
        passed = True
        if lower is not None:
            if not is_finite_number(lower):
                issues.append(f"metric {name!r} min is nonfinite")
                continue
            if numeric + tol < float(lower):
                passed = False
                issues.append(
                    f"metric {name!r} regressed below reviewed minimum "
                    f"({numeric} < {float(lower)} tol={tol})"
                )
        if upper is not None:
            if not is_finite_number(upper):
                issues.append(f"metric {name!r} max is nonfinite")
                continue
            if numeric - tol > float(upper):
                passed = False
                issues.append(
                    f"metric {name!r} exceeded reviewed maximum "
                    f"({numeric} > {float(upper)} tol={tol})"
                )
        results[name] = {
            "value": numeric,
            "min": float(lower) if lower is not None else None,
            "max": float(upper) if upper is not None else None,
            "tolerance": tol,
            "verdict": "pass" if passed else "fail",
        }
    return results, issues


def evaluate_behavior_evidence(
    behavior_payload: Mapping[str, Any],
    *,
    reviewed_revision: str,
    expected_model_id: str,
    expected_version: str,
    model_info: Mapping[str, Any] | None,
) -> tuple[JsonObject, list[str]]:
    assert_no_sensitive_payload(behavior_payload, "behavior evidence")
    issues: list[str] = []

    model_id = require_string(behavior_payload.get("modelId"), "behavior.modelId")
    version = require_string(behavior_payload.get("version"), "behavior.version")
    source_revision = require_revision(
        behavior_payload.get("sourceRevision"), "behavior.sourceRevision"
    )
    if model_id != expected_model_id:
        issues.append(
            f"behavior modelId mismatch: expected {expected_model_id}, got {model_id}"
        )
    if version != expected_version:
        issues.append(
            f"behavior version mismatch: expected {expected_version}, got {version}"
        )
    if source_revision != reviewed_revision:
        issues.append(
            "behavior sourceRevision does not match the reviewed master revision"
        )

    if model_info is not None:
        info_id = str(model_info.get("modelId") or "")
        info_version = str(model_info.get("version") or "")
        if info_id != model_id:
            issues.append(
                f"model_info.json modelId {info_id!r} does not match behavior {model_id!r}"
            )
        if info_version != version:
            issues.append(
                f"model_info.json version {info_version!r} does not match behavior {version!r}"
            )
        expected_fp = model_info_fingerprint(model_info)
        runtime = require_mapping(
            behavior_payload.get("runtime") or {}, "behavior.runtime"
        )
        provided_fp = require_sha256(
            runtime.get("modelInfoFingerprint"), "runtime.modelInfoFingerprint"
        )
        if provided_fp != expected_fp:
            issues.append(
                "runtime.modelInfoFingerprint does not match reviewed model_info.json"
            )
    else:
        runtime = require_mapping(
            behavior_payload.get("runtime") or {}, "behavior.runtime"
        )
        require_sha256(
            runtime.get("modelInfoFingerprint"), "runtime.modelInfoFingerprint"
        )
        issues.append(
            "reviewed model_info.json was not available to fingerprint-compare"
        )

    candidate = require_mapping(
        behavior_payload.get("candidateImage") or {}, "behavior.candidateImage"
    )
    local_id = require_string(candidate.get("localId"), "candidateImage.localId")
    if not re.fullmatch(r"(sha256:)?[0-9a-f]{64}", local_id.lower()):
        issues.append("candidateImage.localId must be a sha256 image id")
    reference = require_string(candidate.get("reference"), "candidateImage.reference")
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
    if model_info is not None:
        provenance = model_info.get("provenance") or {}
        if isinstance(provenance, Mapping):
            info_sha = str(provenance.get("weightsSha256") or "").lower()
            if info_sha and info_sha != declared:
                issues.append(
                    "behavior weights.sha256 does not match model_info provenance"
                )

    health = require_string(runtime.get("health"), "runtime.health").lower()
    if health not in {"ok", "healthy", "pass", "passed"}:
        issues.append(f"runtime health is not healthy ({health})")
    if runtime.get("identityMatch") is not True:
        issues.append("runtime identity does not match the candidate image/model_info")

    hardware = require_mapping(
        behavior_payload.get("hardware") or {}, "behavior.hardware"
    )
    gpu_required = bool(hardware.get("gpuRequired"))
    if model_info is not None:
        resources = model_info.get("resources") or {}
        if isinstance(resources, Mapping) and "gpuRequired" in resources:
            gpu_required = bool(resources.get("gpuRequired"))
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
    metrics = behavior.get("metrics") or {}
    if not isinstance(metrics, Mapping):
        issues.append("behavior.metrics must be an object")
        metric_results: JsonObject = {}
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
    # Connected-site eligibility requires a trusted behavior job (follow-up) plus
    # scientific approval; B2 alone never sets this true.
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
            "modelInfoFingerprint": require_sha256(
                runtime.get("modelInfoFingerprint"), "runtime.modelInfoFingerprint"
            ),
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
            "connectedSiteEligible": False,
            "note": (
                "Connected-site eligibility requires a trusted isolated behavior "
                "job (follow-up) in addition to model-owner approval"
            ),
        },
        "trustedBehaviorJob": False,
    }
    return summary, issues


def build_eligibility_result(
    *,
    reviewed_revision: str,
    repository: str,
    ci_summary: Mapping[str, Any] | None,
    ci_issues: Sequence[str],
    behavior_summary: Mapping[str, Any] | None,
    behavior_issues: Sequence[str],
    model_directory: str | None = None,
    producer: Mapping[str, Any] | None = None,
) -> JsonObject:
    blocking = sorted(set(ci_issues) | set(behavior_issues))
    ci_ok = not ci_issues and ci_summary is not None
    behavior_ok = behavior_summary is not None and not behavior_issues
    needs_rerun = any(
        "rerun Unit tests" in item or "trees differ" in item or "equivalence" in item
        for item in ci_issues
    )

    # B2 never emits verdict=eligible: behavior is not from a trusted job yet.
    if ci_ok and behavior_ok:
        verdict = VERDICT_CI_VERIFIED
    elif ci_ok and behavior_summary is None:
        verdict = VERDICT_CI_VERIFIED
        blocking = sorted(
            set(blocking)
            | {
                "trusted isolated behavior job not yet available; "
                "verdict remains below eligible"
            }
        )
    elif needs_rerun and not behavior_issues:
        verdict = VERDICT_NEEDS_RERUN
    else:
        verdict = VERDICT_INELIGIBLE

    producer_payload = dict(producer or producer_from_env())
    result: JsonObject = {
        "schemaVersion": SCHEMA_VERSION,
        "kind": EVIDENCE_KIND,
        "verdict": verdict,
        "connectedSiteEligible": False,
        "unitTestsVerified": False,  # Planner must never treat caller flags as true.
        "ciVerified": ci_ok,
        "behaviorTrusted": False,
        "source": {
            "repository": repository,
            "revision": reviewed_revision,
            "mergeStrategy": (ci_summary or {}).get("mergeStrategy"),
        },
        "model": {
            "id": (behavior_summary or {}).get("modelId"),
            "version": (behavior_summary or {}).get("version"),
            "directory": model_directory,
        },
        "candidateImage": (behavior_summary or {}).get("candidateImage"),
        "ci": dict(ci_summary) if ci_summary else None,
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
            "trustedBehaviorJob": False,
        },
        "producer": producer_payload,
        "blockingIssues": blocking,
        "digestBinding": "pending_b3",
        "remediation": remediation_for(verdict, blocking),
    }
    assert_no_sensitive_payload(result, "eligibility result")
    return result


def remediation_for(verdict: str, blocking: Sequence[str]) -> list[str]:
    tips: list[str] = []
    if verdict == VERDICT_NEEDS_RERUN:
        tips.append(
            "Rerun the full self-hosted unit-tests / Unit tests job on content "
            "equivalent to the reviewed master commit."
        )
    if verdict == VERDICT_CI_VERIFIED:
        tips.append(
            "CI is verified. A trusted isolated behavior job (follow-up) is "
            "required before verdict can become eligible for B3 digest binding "
            "and publication."
        )
    if any("skipped" in item or "cancelled" in item for item in blocking):
        tips.append("A skipped or cancelled Unit tests check is not evidence.")
    if any("appId" in item or "app.id" in item for item in blocking):
        tips.append("Only GitHub Actions (app id 15368) Unit tests checks are trusted.")
    if any("workflow_dispatch" in item for item in blocking):
        tips.append("Reject workflow_dispatch Unit tests; require pull_request event.")
    if any("trees differ" in item for item in blocking):
        tips.append(
            "Reviewed and tested git trees differ; rebase/remerge and retest."
        )
    if any("metric" in item.lower() for item in blocking):
        tips.append(
            "Investigate metric regression; threshold changes need model-owner review."
        )
    if not tips and verdict == VERDICT_INELIGIBLE:
        tips.append("Resolve every blockingIssues entry and re-evaluate on master push.")
    return tips


def evaluate_release_eligibility(
    *,
    reviewed_revision: str,
    ci_evidence: Mapping[str, Any] | None = None,
    behavior_evidence: Mapping[str, Any] | None = None,
    repository: str = TRUSTED_REPOSITORY,
    model_directory: str | None = None,
    model_id: str | None = None,
    version: str | None = None,
    model_info: Mapping[str, Any] | None = None,
    producer: Mapping[str, Any] | None = None,
) -> JsonObject:
    reviewed = require_revision(reviewed_revision, "reviewed_revision")
    ci_summary = None
    ci_issues: list[str] = []
    if ci_evidence is None:
        ci_issues.append("CI evidence is required")
    else:
        ci_summary, ci_issues = evaluate_fetched_ci(
            ci_evidence,
            reviewed_revision=reviewed,
            expected_repository=repository,
        )

    behavior_summary = None
    behavior_issues: list[str] = []
    if behavior_evidence is not None:
        if not model_id or not version:
            behavior_issues.append(
                "--model-id and --version are required with behavior evidence"
            )
        else:
            summary, issues = evaluate_behavior_evidence(
                behavior_evidence,
                reviewed_revision=reviewed,
                expected_model_id=model_id,
                expected_version=version,
                model_info=model_info,
            )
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
        producer=producer,
    )


def eligibility_accepts_for_planner(
    evidence: Mapping[str, Any],
    *,
    head_revision: str,
    model_id: str | None = None,
    version: str | None = None,
) -> bool:
    """Whether planner may record CI verification for a model (never auto-publish)."""
    if evidence.get("kind") != EVIDENCE_KIND:
        return False
    if evidence.get("schemaVersion") != SCHEMA_VERSION:
        return False
    if not producer_is_trusted_master_push(evidence.get("producer")):
        return False
    source = evidence.get("source") or {}
    revision = source.get("revision")
    if not isinstance(revision, str) or not GIT_REVISION_PATTERN.fullmatch(revision):
        return False
    if revision != head_revision:
        return False
    if evidence.get("ciVerified") is not True:
        return False
    if evidence.get("verdict") not in {VERDICT_CI_VERIFIED}:
        return False
    model = evidence.get("model") or {}
    if model_id is not None and model.get("id") not in {None, model_id}:
        # Allow evidence without model when CI-only; when both set, must match.
        if model.get("id") is not None and model.get("id") != model_id:
            return False
    if version is not None and model.get("version") not in {None, version}:
        if model.get("version") is not None and model.get("version") != version:
            return False
    return True


def eligibility_proves_publish(
    evidence: Mapping[str, Any],
    *,
    head_revision: str,
    model_id: str | None = None,
    version: str | None = None,
) -> bool:
    """B2 never unlocks publish; reserved for trusted behavior + B3 signature."""
    del evidence, head_revision, model_id, version
    return False


# Back-compat aliases used by earlier planner wiring.
def eligibility_proves_unit_tests(
    evidence: Mapping[str, Any],
    *,
    head_revision: str,
) -> bool:
    return eligibility_accepts_for_planner(evidence, head_revision=head_revision)


def write_json(path: Path, payload: Mapping[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def result_for_live_ci_fetch_failure(
    *,
    reviewed_revision: str,
    repository: str,
    error: str,
    producer: Mapping[str, Any] | None = None,
) -> JsonObject:
    """Build ``needs_trusted_rerun`` evidence for a live ``--fetch-ci`` failure.

    Verification failures (tree mismatch, missing/skipped Unit tests, failed
    attempt, moved PR head, ambiguous merged PR, …) must still emit the
    versioned JSON/summary contract so the master-push workflow can attach
    remediation while failing closed.
    """
    reviewed = require_revision(reviewed_revision, "reviewed_revision")
    issue = error.strip() or "live CI fetch failed"
    result = build_eligibility_result(
        reviewed_revision=reviewed,
        repository=repository,
        ci_summary=None,
        ci_issues=[issue],
        behavior_summary=None,
        behavior_issues=[],
        producer=producer,
    )
    result["verdict"] = VERDICT_NEEDS_RERUN
    result["ciVerified"] = False
    result["behaviorTrusted"] = False
    result["connectedSiteEligible"] = False
    result["unitTestsVerified"] = False
    result["remediation"] = remediation_for(
        VERDICT_NEEDS_RERUN, list(result.get("blockingIssues") or [])
    )
    assert_no_sensitive_payload(result, "eligibility result")
    return result


def emit_eligibility_outputs(
    result: Mapping[str, Any],
    *,
    json_path: str | None,
    summary_path: str | None,
) -> None:
    if json_path:
        write_json(Path(json_path), result)
        print(f"[evaluate-release-eligibility] Wrote evidence: {json_path}")
    else:
        print(json.dumps(result, indent=2, sort_keys=True))

    summary = render_summary(result)
    if summary_path:
        path = Path(summary_path)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(summary, encoding="utf-8")
        print(f"[evaluate-release-eligibility] Wrote summary: {summary_path}")
    else:
        print(summary, file=sys.stderr)


def render_summary(result: Mapping[str, Any]) -> str:
    lines = [
        "## Model release eligibility",
        "",
        f"- Verdict: `{result['verdict']}`",
        f"- CI verified: `{result.get('ciVerified')}`",
        f"- Behavior trusted: `{result.get('behaviorTrusted')}`",
        f"- Connected-site eligible: `{result['connectedSiteEligible']}`",
        f"- Reviewed revision: `{result['source']['revision']}`",
        f"- Merge strategy: `{result['source'].get('mergeStrategy')}`",
        f"- Digest binding: `{result.get('digestBinding')}`",
        f"- Producer event: `{(result.get('producer') or {}).get('eventName')}`",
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
        "--fetch-ci",
        action="store_true",
        help="Fetch Unit-tests evidence from the GitHub API using GITHUB_TOKEN",
    )
    parser.add_argument(
        "--ci-evidence",
        help="Optional CI evidence JSON (tests/fixtures); ignored when --fetch-ci",
    )
    parser.add_argument(
        "--behavior-evidence",
        help="Optional behavior evidence JSON (not trusted for verdict=eligible yet)",
    )
    parser.add_argument("--model-id", help="Expected model id when validating behavior")
    parser.add_argument("--version", help="Expected model version when validating behavior")
    parser.add_argument(
        "--model-directory",
        help="Optional inference-models directory for model_info.json comparison",
    )
    parser.add_argument(
        "--repository",
        default=TRUSTED_REPOSITORY,
        help="Expected GitHub repository full name",
    )
    parser.add_argument(
        "--repository-root",
        default=str(REPOSITORY_ROOT),
        help="Git repository root for tree OID computation",
    )
    parser.add_argument("--json", dest="json_path", help="Write eligibility JSON")
    parser.add_argument("--summary", dest="summary_path", help="Write Markdown summary")
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    repository_root = Path(args.repository_root)
    producer = producer_from_env()
    producer["workflowFile"] = ELIGIBILITY_WORKFLOW_PATH

    try:
        reviewed = require_revision(args.reviewed_revision, "--reviewed-revision")
    except EligibilityError as exc:
        print(f"[evaluate-release-eligibility] ERROR: {exc}", file=sys.stderr)
        return 2

    fetch_failure: str | None = None
    ci_evidence: Mapping[str, Any] | None = None
    if args.fetch_ci:
        try:
            token = os.getenv("GITHUB_TOKEN") or os.getenv("GH_TOKEN") or ""
            api = GitHubAPI(token=token, repository=args.repository)
            ci_evidence = fetch_ci_evidence_from_github(
                reviewed_revision=reviewed,
                api=api,
                repository_root=repository_root,
            )
        except EligibilityError as exc:
            # Live verification failures must still emit needs_trusted_rerun
            # evidence so the master-push workflow can attach remediation.
            fetch_failure = str(exc)
            print(f"[evaluate-release-eligibility] ERROR: {exc}", file=sys.stderr)
    elif args.ci_evidence:
        try:
            ci_evidence = load_json(
                resolve_evidence_file(
                    args.ci_evidence,
                    label="--ci-evidence",
                    repository_root=repository_root,
                )
            )
        except EligibilityError as exc:
            print(f"[evaluate-release-eligibility] ERROR: {exc}", file=sys.stderr)
            return 2
    else:
        print(
            "[evaluate-release-eligibility] ERROR: Provide --fetch-ci or --ci-evidence",
            file=sys.stderr,
        )
        return 2

    if fetch_failure is not None:
        result = result_for_live_ci_fetch_failure(
            reviewed_revision=reviewed,
            repository=args.repository,
            error=fetch_failure,
            producer=producer,
        )
    else:
        try:
            behavior_evidence = None
            model_info = None
            if args.behavior_evidence:
                behavior_evidence = load_json(
                    resolve_evidence_file(
                        args.behavior_evidence,
                        label="--behavior-evidence",
                        repository_root=repository_root,
                    )
                )
                if not args.model_id or not args.version:
                    raise EligibilityError(
                        "--model-id and --version are required with --behavior-evidence"
                    )
                if args.model_directory:
                    model_dir = safe_relative_path(
                        args.model_directory, label="--model-directory"
                    )
                    info_path = f"{model_dir.as_posix()}/data/model_info.json"
                    text = git_show_text(
                        reviewed, info_path, repository_root=repository_root
                    )
                    if text is not None:
                        model_info = require_mapping(
                            json.loads(text), "model_info.json"
                        )

            result = evaluate_release_eligibility(
                reviewed_revision=reviewed,
                ci_evidence=ci_evidence,
                behavior_evidence=behavior_evidence,
                repository=args.repository,
                model_directory=args.model_directory,
                model_id=args.model_id,
                version=args.version,
                model_info=model_info,
                producer=producer,
            )
        except EligibilityError as exc:
            print(f"[evaluate-release-eligibility] ERROR: {exc}", file=sys.stderr)
            return 2

    emit_eligibility_outputs(
        result,
        json_path=args.json_path,
        summary_path=args.summary_path,
    )

    # CI-verified (with or without unverified behavior) is a successful evaluation.
    if result["verdict"] in {VERDICT_CI_VERIFIED}:
        return 0
    print(
        f"[evaluate-release-eligibility] ERROR: verdict={result['verdict']}",
        file=sys.stderr,
    )
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
