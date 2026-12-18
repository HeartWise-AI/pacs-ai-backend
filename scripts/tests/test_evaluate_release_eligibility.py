"""Behavioral tests for B2 release-eligibility evaluation (#824)."""

from __future__ import annotations

import hashlib
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "evaluate_release_eligibility.py"
PLAN_SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "plan_model_releases.py"
ELIGIBILITY_WORKFLOW = (
    REPOSITORY_ROOT / ".github" / "workflows" / "evaluate-release-eligibility.yml"
)
DOCS_PATH = REPOSITORY_ROOT / "docs" / "model-image-release.md"

REVIEWED_SHA = "a" * 40
TESTED_SHA = "b" * 40
BASE_PARENT = "c" * 40
WEIGHTS = "e" * 64
FIXTURE_HASH = "f" * 64
PREDICTION_DIGEST = "1" * 64
LOCAL_IMAGE = "sha256:" + ("3" * 64)


def load_module(path: Path, name: str):
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


ELIG = load_module(SCRIPT_PATH, "pacs_ai_evaluate_release_eligibility_v2")
PLAN = load_module(PLAN_SCRIPT_PATH, "pacs_ai_plan_model_releases_b2_v2")


def fingerprint(payload: dict) -> str:
    return hashlib.sha256(
        json.dumps(payload, sort_keys=True, separators=(",", ":")).encode()
    ).hexdigest()


def model_info(version: str = "1.0.0", model_id: str = "SyntheticFixture") -> dict:
    return {
        "modelId": model_id,
        "modelName": model_id,
        "version": version,
        "provenance": {
            "sourceRepository": "HeartWise-AI/pacs-ai-backend",
            "sourceRevision": None,
            "modelRepository": "heartwise/example",
            "modelRevision": "0" * 40,
            "weightsPath": "models/checkpoint.pt",
            "weightsSha256": WEIGHTS,
        },
        "resources": {"gpuRequired": True},
    }


def init_git_repo(root: Path) -> None:
    subprocess.run(["git", "init"], cwd=root, check=True, capture_output=True)
    subprocess.run(
        ["git", "branch", "-M", "master"], cwd=root, check=True, capture_output=True
    )
    subprocess.run(
        ["git", "config", "user.email", "test@example.com"],
        cwd=root,
        check=True,
        capture_output=True,
    )
    subprocess.run(
        ["git", "config", "user.name", "Test"],
        cwd=root,
        check=True,
        capture_output=True,
    )


def commit_tree(root: Path, message: str, files: dict[str, str]) -> str:
    for rel, content in files.items():
        path = root / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
    subprocess.run(["git", "add", "-A"], cwd=root, check=True, capture_output=True)
    subprocess.run(
        ["git", "commit", "-m", message],
        cwd=root,
        check=True,
        capture_output=True,
    )
    return subprocess.check_output(
        ["git", "rev-parse", "HEAD"], cwd=root, text=True
    ).strip()


def tree_oid(root: Path, revision: str) -> str:
    return subprocess.check_output(
        ["git", "rev-parse", f"{revision}^{{tree}}"], cwd=root, text=True
    ).strip()


def empty_commit(root: Path, message: str) -> str:
    subprocess.run(
        ["git", "commit", "--allow-empty", "-m", message],
        cwd=root,
        check=True,
        capture_output=True,
    )
    return subprocess.check_output(
        ["git", "rev-parse", "HEAD"], cwd=root, text=True
    ).strip()


class FakeGitHub:
    """URL-keyed GitHub API stub with optional pagination Link headers."""

    def __init__(self) -> None:
        self.routes: dict[str, object] = {}
        self.headers: dict[str, dict[str, str]] = {}
        self.errors: dict[str, Exception] = {}
        self.calls: list[str] = []

    def add(self, path: str, payload, *, link: str | None = None, params: str = "") -> None:
        key = path + (("?" + params) if params else "")
        self.routes[key] = payload
        headers = {"x-ratelimit-remaining": "100"}
        if link:
            headers["link"] = link
        self.headers[key] = headers

    def http_get(self, url, headers, params):
        del headers
        parsed = url
        if params:
            from urllib.parse import urlencode

            parsed = f"{url}?{urlencode(params)}"
        # Normalize to path key.
        path = parsed.split("https://api.github.com", 1)[-1]
        self.calls.append(path)
        if path in self.errors:
            raise self.errors[path]
        # Try exact, then without query for simple stubs.
        if path not in self.routes:
            base = path.split("?", 1)[0]
            candidates = [key for key in self.routes if key.startswith(base)]
            if len(candidates) == 1:
                path = candidates[0]
            elif base in self.routes:
                path = base
            else:
                raise ELIG.EligibilityError(f"missing stub for {path}")
        return self.routes[path], self.headers.get(
            path, {"x-ratelimit-remaining": "100"}
        )


def stub_merged_pull(
    fake: FakeGitHub,
    *,
    reviewed: str,
    tested: str,
    pull_number: int = 42,
) -> None:
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/commits/{reviewed}/pulls",
        [
            {
                "number": pull_number,
                "merged_at": "2026-01-01T00:00:00Z",
                "merge_commit_sha": reviewed,
                "head": {"sha": tested},
            }
        ],
    )
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/pulls/{pull_number}/reviews",
        [{"user": {"login": "alice"}, "state": "APPROVED", "commit_id": tested}],
    )
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/pulls/{pull_number}",
        {
            "number": pull_number,
            "merged_at": "2026-01-01T00:00:00Z",
            "merge_commit_sha": reviewed,
            "head": {"sha": tested},
        },
    )


def stub_unit_tests_check(
    fake: FakeGitHub,
    *,
    tested: str,
    run_id: int = 555,
    check_id: int = 100,
    suite_id: int = 777,
    attempt: int = 1,
    run_status: str = "completed",
    run_conclusion: str = "success",
    check_status: str = "completed",
    check_conclusion: str = "success",
    app_id: int = ELIG.TRUSTED_ACTIONS_APP_ID,
    check_name: str = ELIG.TRUSTED_CHECK_NAME,
    event: str = "pull_request",
    path: str = ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_PATH,
    extra_checks: list | None = None,
    job_attempt: int | None = None,
) -> None:
    checks = list(extra_checks or [])
    checks.append(
        {
            "id": check_id,
            "name": check_name,
            "status": check_status,
            "conclusion": check_conclusion,
            "app": {"id": app_id},
            "check_suite": {"id": suite_id},
            "details_url": (
                "https://github.com/HeartWise-AI/pacs-ai-backend/"
                f"actions/runs/{run_id}/job/1"
            ),
        }
    )
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/commits/{tested}/check-runs",
        {"total_count": len(checks), "check_runs": checks},
        params="filter=latest&per_page=100",
    )
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/actions/runs/{run_id}",
        {
            "id": run_id,
            "path": path,
            "event": event,
            "head_sha": tested,
            "run_attempt": attempt,
            "status": run_status,
            "conclusion": run_conclusion,
            "check_suite_id": suite_id,
            "name": "PACS AI backend self-hosted unit tests (PR)",
        },
    )
    jobs = {
        "jobs": [
            {
                "id": 1,
                "name": "Unit tests",
                "status": "completed",
                "conclusion": "success",
                "run_attempt": job_attempt if job_attempt is not None else attempt,
            }
        ]
    }
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/actions/runs/{run_id}/attempts/{attempt}/jobs",
        jobs,
        params="per_page=100",
    )
    fake.add(
        f"/repos/HeartWise-AI/pacs-ai-backend/actions/runs/{run_id}/jobs",
        jobs,
        params="per_page=100",
    )


def valid_behavior(
    *,
    model_id: str = "SyntheticFixture",
    version: str = "1.0.0",
    source_revision: str = REVIEWED_SHA,
    info: dict | None = None,
    metric_value: float = 0.95,
    packaged_sha: str = WEIGHTS,
    finite: bool = True,
    schema_valid: bool = True,
    gpu_coverage: bool = True,
    extra: dict | None = None,
) -> dict:
    info = info or model_info(version, model_id)
    payload = {
        "modelId": model_id,
        "version": version,
        "sourceRevision": source_revision,
        "candidateImage": {
            "localId": LOCAL_IMAGE,
            "reference": "local/synthetic-fixture:1.0.0",
        },
        "weights": {
            "revision": "0" * 40,
            "path": "models/checkpoint.pt",
            "sha256": WEIGHTS,
            "packagedSha256": packaged_sha,
        },
        "runtime": {
            "health": "ok",
            "identityMatch": True,
            "modelInfoFingerprint": fingerprint(info),
            "schemaValid": True,
        },
        "hardware": {
            "gpuRequired": True,
            "gpuCoverage": gpu_coverage,
            "cpuCoverage": True,
        },
        "behavior": {
            "fixtureRevision": "fixture-v1",
            "fixtureHash": FIXTURE_HASH,
            "predictionDigest": PREDICTION_DIGEST,
            "outputSchemaValid": schema_valid,
            "finite": finite,
            "metrics": {
                "primary": {
                    "value": metric_value,
                    "min": 0.90,
                    "max": 1.0,
                    "tolerance": 0.01,
                }
            },
        },
        "scientificApproval": {
            "modelOwnerDecision": "approved",
            "thresholdsReviewed": True,
            "datasetRevisionReviewed": True,
        },
    }
    if extra:
        payload.update(extra)
    return payload


def ci_fixture(
    *,
    reviewed: str = REVIEWED_SHA,
    tested: str = TESTED_SHA,
    path: str = ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_PATH,
    event: str = "pull_request",
    check_name: str = ELIG.TRUSTED_CHECK_NAME,
    app_id: int = ELIG.TRUSTED_ACTIONS_APP_ID,
    check_status: str = "completed",
    check_conclusion: str = "success",
    reviewed_tree: str | None = None,
    tested_tree: str | None = None,
) -> dict:
    tree = reviewed_tree or ("1" * 40)
    return {
        "repository": ELIG.TRUSTED_REPOSITORY,
        "pull": {
            "number": 12,
            "merged": True,
            "mergeCommitSha": reviewed,
            "headSha": tested,
            "approvals": [{"user": "reviewer", "state": "APPROVED"}],
        },
        "workflow": {
            "path": path,
            "event": event,
            "name": "PACS AI backend self-hosted unit tests (PR)",
        },
        "run": {
            "id": 99,
            "attempt": 1,
            "headSha": tested,
            "status": "completed",
            "conclusion": "success",
            "checkSuiteId": 42,
        },
        "check": {
            "name": check_name,
            "appId": app_id,
            "status": check_status,
            "conclusion": check_conclusion,
            "id": 7,
            "checkSuiteId": 42,
        },
        "merge": {
            "strategy": "merge_commit_tree_match",
            "mergeCommit": reviewed,
            "parents": [BASE_PARENT, tested],
            "reviewedTree": tree,
            "testedTree": tested_tree or tree,
            "testedTip": tested,
        },
    }


class EvaluateReleaseEligibilityTests(unittest.TestCase):
    def producer(self, **overrides):
        payload = {
            "eventName": "push",
            "runId": "1",
            "runAttempt": "1",
            "workflowFile": ELIG.ELIGIBILITY_WORKFLOW_PATH,
            "workflowPath": ELIG.ELIGIBILITY_WORKFLOW_PATH,
            "ref": "refs/heads/master",
            "repository": ELIG.TRUSTED_REPOSITORY,
        }
        payload.update(overrides)
        return payload

    def test_ci_verified_caps_below_eligible(self):
        result = ELIG.evaluate_release_eligibility(
            reviewed_revision=REVIEWED_SHA,
            ci_evidence=ci_fixture(),
            producer=self.producer(),
        )
        self.assertEqual(ELIG.VERDICT_CI_VERIFIED, result["verdict"])
        self.assertNotEqual(ELIG.VERDICT_ELIGIBLE, result["verdict"])
        self.assertTrue(result["ciVerified"])
        self.assertFalse(result["behaviorTrusted"])
        self.assertFalse(result["unitTestsVerified"])
        self.assertFalse(result["connectedSiteEligible"])
        self.assertEqual("pending_b3", result["digestBinding"])

    def test_behavior_regression_is_ineligible(self):
        info = model_info()
        result = ELIG.evaluate_release_eligibility(
            reviewed_revision=REVIEWED_SHA,
            ci_evidence=ci_fixture(),
            behavior_evidence=valid_behavior(info=info, metric_value=0.1),
            model_id="SyntheticFixture",
            version="1.0.0",
            model_info=info,
            producer=self.producer(),
        )
        self.assertEqual(ELIG.VERDICT_INELIGIBLE, result["verdict"])
        self.assertTrue(any("regressed" in item for item in result["blockingIssues"]))
        metrics, _ = ELIG.evaluate_metric_bounds(
            valid_behavior(info=info, metric_value=0.1)["behavior"]["metrics"]
        )
        self.assertEqual("fail", metrics["primary"]["verdict"])

    def test_empty_model_info_id_or_version_is_mismatch(self):
        info = model_info()
        empty_id = {**info, "modelId": ""}
        _, issues = ELIG.evaluate_behavior_evidence(
            valid_behavior(info=info),
            reviewed_revision=REVIEWED_SHA,
            expected_model_id="SyntheticFixture",
            expected_version="1.0.0",
            model_info=empty_id,
        )
        self.assertTrue(any("modelId" in item for item in issues))
        empty_version = {**info, "version": ""}
        _, issues = ELIG.evaluate_behavior_evidence(
            valid_behavior(info=info),
            reviewed_revision=REVIEWED_SHA,
            expected_model_id="SyntheticFixture",
            expected_version="1.0.0",
            model_info=empty_version,
        )
        self.assertTrue(any("version" in item for item in issues))

    def test_reject_empty_run_status_or_conclusion(self):
        missing_status = ci_fixture()
        missing_status["run"]["status"] = ""
        _, issues = ELIG.evaluate_fetched_ci(
            missing_status, reviewed_revision=REVIEWED_SHA
        )
        self.assertTrue(any("run status is missing" in item for item in issues))

        missing_conclusion = ci_fixture()
        missing_conclusion["run"]["conclusion"] = ""
        _, issues = ELIG.evaluate_fetched_ci(
            missing_conclusion, reviewed_revision=REVIEWED_SHA
        )
        self.assertTrue(any("run conclusion is missing" in item for item in issues))

    def test_behavior_requires_model_id_version_and_source_revision(self):
        info = model_info()
        with self.assertRaisesRegex(ELIG.EligibilityError, "sourceRevision"):
            ELIG.evaluate_behavior_evidence(
                {**valid_behavior(info=info), "sourceRevision": None},
                reviewed_revision=REVIEWED_SHA,
                expected_model_id="SyntheticFixture",
                expected_version="1.0.0",
                model_info=info,
            )

    def test_metric_requires_at_least_one_bound(self):
        info = model_info()
        behavior = valid_behavior(info=info)
        behavior["behavior"]["metrics"] = {"primary": {"value": 0.95}}
        _, issues = ELIG.evaluate_behavior_evidence(
            behavior,
            reviewed_revision=REVIEWED_SHA,
            expected_model_id="SyntheticFixture",
            expected_version="1.0.0",
            model_info=info,
        )
        self.assertTrue(any("at least one bound" in item for item in issues))

    def test_fingerprint_mismatch_against_model_info(self):
        info = model_info()
        behavior = valid_behavior(info=info)
        behavior["runtime"]["modelInfoFingerprint"] = "9" * 64
        result = ELIG.evaluate_release_eligibility(
            reviewed_revision=REVIEWED_SHA,
            ci_evidence=ci_fixture(),
            behavior_evidence=behavior,
            model_id="SyntheticFixture",
            version="1.0.0",
            model_info=info,
            producer=self.producer(),
        )
        self.assertEqual(ELIG.VERDICT_INELIGIBLE, result["verdict"])
        self.assertTrue(
            any("modelInfoFingerprint" in item for item in result["blockingIssues"])
        )

    def test_reject_wrong_check_name_and_empty_identity(self):
        bad = ci_fixture(check_name="Unit tests")
        _, issues = ELIG.evaluate_fetched_ci(bad, reviewed_revision=REVIEWED_SHA)
        self.assertTrue(any("check name must be" in item for item in issues))

        empty = ci_fixture()
        empty["workflow"]["path"] = ""
        with self.assertRaisesRegex(ELIG.EligibilityError, "non-empty"):
            ELIG.evaluate_fetched_ci(empty, reviewed_revision=REVIEWED_SHA)

    def test_reject_wrong_app_id_and_manual_tests_and_dispatch(self):
        _, issues = ELIG.evaluate_fetched_ci(
            ci_fixture(app_id=1), reviewed_revision=REVIEWED_SHA
        )
        self.assertTrue(any("appId" in item for item in issues))

        _, issues = ELIG.evaluate_fetched_ci(
            ci_fixture(
                path=".github/workflows/manual-tests.yml",
                event="pull_request",
            ),
            reviewed_revision=REVIEWED_SHA,
        )
        self.assertTrue(any("manual-tests" in item for item in issues))

        _, issues = ELIG.evaluate_fetched_ci(
            ci_fixture(event="workflow_dispatch"),
            reviewed_revision=REVIEWED_SHA,
        )
        self.assertTrue(any("workflow_dispatch" in item for item in issues))

    def test_reject_skipped_cancelled_pending(self):
        for conclusion in ("skipped", "cancelled", "pending"):
            _, issues = ELIG.evaluate_fetched_ci(
                ci_fixture(check_conclusion=conclusion),
                reviewed_revision=REVIEWED_SHA,
            )
            self.assertTrue(
                any(conclusion in item for item in issues),
                msg=conclusion,
            )

    def test_tree_mismatch_blocks(self):
        _, issues = ELIG.evaluate_fetched_ci(
            ci_fixture(reviewed_tree="1" * 40, tested_tree="2" * 40),
            reviewed_revision=REVIEWED_SHA,
        )
        self.assertTrue(any("trees differ" in item for item in issues))

    def test_absolute_and_parent_paths_rejected(self):
        with self.assertRaisesRegex(ELIG.EligibilityError, "relative"):
            ELIG.safe_relative_path("/tmp/ci.json", label="ci")
        with self.assertRaisesRegex(ELIG.EligibilityError, r"\.\."):
            ELIG.safe_relative_path("../ci.json", label="ci")

    def test_git_tree_oids_from_temp_repo(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            tip = commit_tree(root, "one", {"README": "a\n"})
            oid = ELIG.git_tree_oid(tip, repository_root=root)
            self.assertRegex(oid, r"^[0-9a-f]{40}$")
            self.assertEqual(oid, tree_oid(root, tip))
            with self.assertRaises(ELIG.EligibilityError):
                ELIG.require_tree_oid("f" * 64, "tree")

    def test_merge_commit_binding_with_matching_trees(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            base = commit_tree(root, "base", {"file.txt": "base\n"})
            subprocess.run(
                ["git", "checkout", "-b", "feature"],
                cwd=root,
                check=True,
                capture_output=True,
            )
            feature = commit_tree(root, "feature", {"file.txt": "feature\n"})
            subprocess.run(
                ["git", "checkout", "master"],
                cwd=root,
                check=True,
                capture_output=True,
            )
            # Ensure master exists (git init default branch may be master/main).
            branch = subprocess.check_output(
                ["git", "rev-parse", "--abbrev-ref", "HEAD"], cwd=root, text=True
            ).strip()
            subprocess.run(
                ["git", "merge", "--no-ff", "feature", "-m", "merge"],
                cwd=root,
                check=True,
                capture_output=True,
            )
            merge = subprocess.check_output(
                ["git", "rev-parse", "HEAD"], cwd=root, text=True
            ).strip()
            self.assertTrue(
                ELIG.git_is_ancestor(feature, merge, repository_root=root)
            )
            # After conflict-free merge of tip, trees of merge and feature match.
            self.assertEqual(
                ELIG.git_tree_oid(merge, repository_root=root),
                ELIG.git_tree_oid(feature, repository_root=root),
            )
            del base, branch

    def test_fetch_ci_happy_path_with_mocked_http(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            base = commit_tree(root, "base", {"f": "1\n"})
            subprocess.run(
                ["git", "checkout", "-b", "pr"], cwd=root, check=True, capture_output=True
            )
            tested = commit_tree(root, "pr", {"f": "2\n"})
            subprocess.run(
                ["git", "checkout", "-"], cwd=root, check=True, capture_output=True
            )
            subprocess.run(
                ["git", "merge", "--no-ff", "pr", "-m", "merge"],
                cwd=root,
                check=True,
                capture_output=True,
            )
            reviewed = subprocess.check_output(
                ["git", "rev-parse", "HEAD"], cwd=root, text=True
            ).strip()

            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested)
            stub_unit_tests_check(fake, tested=tested)

            api = ELIG.GitHubAPI(
                token="test-token",
                http_get=fake.http_get,
            )
            evidence = ELIG.fetch_ci_evidence_from_github(
                reviewed_revision=reviewed,
                api=api,
                repository_root=root,
            )
            self.assertEqual(tested, evidence["pull"]["headSha"])
            self.assertEqual(reviewed, evidence["pull"]["mergeCommitSha"])
            self.assertEqual(
                ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_PATH, evidence["workflow"]["path"]
            )
            self.assertEqual("completed", evidence["run"]["status"])
            self.assertEqual("success", evidence["run"]["conclusion"])
            self.assertEqual(777, evidence["run"]["checkSuiteId"])
            self.assertEqual("merge_commit_tree_match", evidence["merge"]["strategy"])
            self.assertEqual(40, len(evidence["merge"]["reviewedTree"]))
            del base

    def test_squash_merge_tree_equality(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            commit_tree(root, "base", {"f": "1\n"})
            subprocess.run(
                ["git", "checkout", "-b", "pr"], cwd=root, check=True, capture_output=True
            )
            tested = commit_tree(root, "pr", {"f": "2\n"})
            subprocess.run(
                ["git", "checkout", "master"], cwd=root, check=True, capture_output=True
            )
            subprocess.run(
                ["git", "merge", "--squash", "pr"],
                cwd=root,
                check=True,
                capture_output=True,
            )
            subprocess.run(
                ["git", "commit", "-m", "squash"],
                cwd=root,
                check=True,
                capture_output=True,
            )
            reviewed = subprocess.check_output(
                ["git", "rev-parse", "HEAD"], cwd=root, text=True
            ).strip()
            self.assertEqual(tree_oid(root, reviewed), tree_oid(root, tested))
            self.assertNotIn(
                tested, ELIG.git_parents(reviewed, repository_root=root)
            )

            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=50)
            stub_unit_tests_check(fake, tested=tested, run_id=50, check_id=50)
            evidence = ELIG.fetch_ci_evidence_from_github(
                reviewed_revision=reviewed,
                api=ELIG.GitHubAPI(token="t", http_get=fake.http_get),
                repository_root=root,
            )
            self.assertEqual("squash_tree_match", evidence["merge"]["strategy"])

    def test_rebase_merge_tree_equality(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            commit_tree(root, "base", {"f": "1\n"})
            tested = commit_tree(root, "tip", {"f": "2\n"})
            reviewed = empty_commit(root, "rebase-equivalent")
            self.assertEqual(tree_oid(root, reviewed), tree_oid(root, tested))
            self.assertTrue(
                ELIG.git_is_ancestor(tested, reviewed, repository_root=root)
            )

            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=51)
            stub_unit_tests_check(fake, tested=tested, run_id=51, check_id=51)
            evidence = ELIG.fetch_ci_evidence_from_github(
                reviewed_revision=reviewed,
                api=ELIG.GitHubAPI(token="t", http_get=fake.http_get),
                repository_root=root,
            )
            self.assertEqual("rebase_tree_match", evidence["merge"]["strategy"])

    def test_squash_with_different_tree_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            commit_tree(root, "base", {"f": "1\n"})
            subprocess.run(
                ["git", "checkout", "-b", "pr"], cwd=root, check=True, capture_output=True
            )
            tested = commit_tree(root, "pr", {"f": "2\n"})
            subprocess.run(
                ["git", "checkout", "master"], cwd=root, check=True, capture_output=True
            )
            reviewed = commit_tree(root, "other", {"f": "different\n"})
            self.assertNotEqual(tree_oid(root, reviewed), tree_oid(root, tested))

            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=52)
            stub_unit_tests_check(fake, tested=tested, run_id=52, check_id=52)
            with self.assertRaisesRegex(ELIG.EligibilityError, "trees differ") as raised:
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed,
                    api=ELIG.GitHubAPI(token="t", http_get=fake.http_get),
                    repository_root=root,
                )

            out_dir = Path(temporary) / "out"
            json_path = out_dir / "model-release-eligibility.json"
            summary_path = out_dir / "model-release-eligibility.md"
            original_fetch = ELIG.fetch_ci_evidence_from_github
            error_text = str(raised.exception)

            def boom(**_kwargs):
                raise ELIG.EligibilityError(error_text)

            ELIG.fetch_ci_evidence_from_github = boom
            previous_token = os.environ.get("GITHUB_TOKEN")
            os.environ["GITHUB_TOKEN"] = "test-token"
            try:
                code = ELIG.main(
                    [
                        "--reviewed-revision",
                        reviewed,
                        "--fetch-ci",
                        "--repository-root",
                        str(root),
                        "--json",
                        str(json_path),
                        "--summary",
                        str(summary_path),
                    ]
                )
            finally:
                ELIG.fetch_ci_evidence_from_github = original_fetch
                if previous_token is None:
                    os.environ.pop("GITHUB_TOKEN", None)
                else:
                    os.environ["GITHUB_TOKEN"] = previous_token

            self.assertNotEqual(0, code)
            payload = json.loads(json_path.read_text(encoding="utf-8"))
            self.assertEqual(ELIG.VERDICT_NEEDS_RERUN, payload["verdict"])
            self.assertFalse(payload["ciVerified"])
            self.assertTrue(any("trees differ" in item for item in payload["blockingIssues"]))
            self.assertTrue(payload.get("remediation"))
            summary = summary_path.read_text(encoding="utf-8")
            self.assertIn("needs_trusted_rerun", summary)
            self.assertIn("trees differ", summary)

    def test_fetch_rejects_wrong_app_spoofed_name_dispatch_and_errors(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            tested = commit_tree(root, "t", {"f": "1\n"})
            # Solo commit acts as reviewed==tested for error-path stubs.
            reviewed = tested
            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=1)

            api = ELIG.GitHubAPI(token="t", http_get=fake.http_get)
            stub_unit_tests_check(
                fake, tested=tested, run_id=9, check_id=1, check_name="manual-tests / Unit tests"
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "missing"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed, api=api, repository_root=root
                )

            stub_unit_tests_check(
                fake, tested=tested, run_id=9, check_id=1, app_id=999
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "missing"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed, api=api, repository_root=root
                )

            stub_unit_tests_check(
                fake, tested=tested, run_id=9, check_id=1, check_conclusion="skipped"
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "skipped"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed, api=api, repository_root=root
                )

            stub_unit_tests_check(
                fake, tested=tested, run_id=9, check_id=1, event="workflow_dispatch"
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "pull_request"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed, api=api, repository_root=root
                )

            fake.errors.clear()
            fake.routes.clear()
            fake.add(
                f"/repos/HeartWise-AI/pacs-ai-backend/commits/{reviewed}/pulls",
                [],
            )
            fake.errors[
                f"/repos/HeartWise-AI/pacs-ai-backend/commits/{reviewed}/pulls?per_page=100"
            ] = ELIG.EligibilityError("GitHub API error 500 for pulls: failing closed")
            with self.assertRaisesRegex(ELIG.EligibilityError, "failing closed|API error"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed, api=api, repository_root=root
                )

    def test_pagination_rejects_off_github_link(self):
        fake = FakeGitHub()
        fake.add(
            "/repos/o/r/items",
            {"total_count": 2, "check_runs": [{"id": 1}]},
            link='<https://evil.example/next>; rel="next"',
            params="per_page=100",
        )
        api = ELIG.GitHubAPI(token="t", http_get=fake.http_get)
        with self.assertRaisesRegex(ELIG.EligibilityError, "api.github.com"):
            api.paginate("/repos/o/r/items", list_key="check_runs", per_page=100)

    def test_pagination_and_truncation_fail_closed(self):
        fake = FakeGitHub()
        page1 = [{"id": i} for i in range(100)]
        fake.add(
            "/repos/o/r/items",
            {"total_count": 150, "check_runs": page1},
            link='<https://api.github.com/repos/o/r/items?page=2>; rel="next"',
            params="per_page=100",
        )
        # Missing page 2 / truncated totals:
        fake.add(
            "/repos/o/r/items?page=2",
            {"total_count": 150, "check_runs": [{"id": 100}]},
        )
        api = ELIG.GitHubAPI(token="t", http_get=fake.http_get)
        # Follow next then detect truncated total.
        with self.assertRaisesRegex(ELIG.EligibilityError, "truncated"):
            api.paginate("/repos/o/r/items", list_key="check_runs", per_page=100)

    def test_toctou_moving_head_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            tested = commit_tree(root, "t", {"f": "1\n"})
            reviewed = tested
            moved = "d" * 40
            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=3)
            stub_unit_tests_check(fake, tested=tested, run_id=9, check_id=1)
            # Override live PR head after checks.
            fake.add(
                "/repos/HeartWise-AI/pacs-ai-backend/pulls/3",
                {
                    "number": 3,
                    "merged_at": "2026-01-01T00:00:00Z",
                    "merge_commit_sha": reviewed,
                    "head": {"sha": moved},
                },
            )
            api = ELIG.GitHubAPI(token="t", http_get=fake.http_get)
            with self.assertRaisesRegex(ELIG.EligibilityError, "TOCTOU|moved"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed, api=api, repository_root=root
                )

    def test_newer_attempt_still_running_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            tested = commit_tree(root, "t", {"f": "1\n"})
            reviewed = tested
            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=4)
            stub_unit_tests_check(
                fake,
                tested=tested,
                run_id=10,
                check_id=2,
                attempt=2,
                run_status="in_progress",
                run_conclusion="",
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "not completed"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed,
                    api=ELIG.GitHubAPI(token="t", http_get=fake.http_get),
                    repository_root=root,
                )

    def test_newer_attempt_failed_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            tested = commit_tree(root, "t", {"f": "1\n"})
            reviewed = tested
            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=5)
            stub_unit_tests_check(
                fake,
                tested=tested,
                run_id=11,
                check_id=3,
                attempt=2,
                run_status="completed",
                run_conclusion="failure",
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "conclusion must be success"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed,
                    api=ELIG.GitHubAPI(token="t", http_get=fake.http_get),
                    repository_root=root,
                )

    def test_check_from_different_suite_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            init_git_repo(root)
            tested = commit_tree(root, "t", {"f": "1\n"})
            reviewed = tested
            fake = FakeGitHub()
            stub_merged_pull(fake, reviewed=reviewed, tested=tested, pull_number=6)
            stub_unit_tests_check(
                fake,
                tested=tested,
                run_id=12,
                check_id=4,
                suite_id=100,
            )
            # Newest workflow run reports a different suite than the check.
            fake.add(
                "/repos/HeartWise-AI/pacs-ai-backend/actions/runs/12",
                {
                    "id": 12,
                    "path": ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_PATH,
                    "event": "pull_request",
                    "head_sha": tested,
                    "run_attempt": 1,
                    "status": "completed",
                    "conclusion": "success",
                    "check_suite_id": 999,
                    "name": "PACS AI backend self-hosted unit tests (PR)",
                },
            )
            with self.assertRaisesRegex(ELIG.EligibilityError, "different check suite"):
                ELIG.fetch_ci_evidence_from_github(
                    reviewed_revision=reviewed,
                    api=ELIG.GitHubAPI(token="t", http_get=fake.http_get),
                    repository_root=root,
                )

    def test_ambiguous_merged_pulls_fail_closed(self):
        pulls = [
            {
                "number": 10,
                "merged_at": "2026-01-01T00:00:00Z",
                "merge_commit_sha": REVIEWED_SHA,
                "head": {"sha": TESTED_SHA},
            },
            {
                "number": 11,
                "merged_at": "2026-01-02T00:00:00Z",
                "merge_commit_sha": REVIEWED_SHA,
                "head": {"sha": TESTED_SHA},
            },
        ]
        with self.assertRaisesRegex(ELIG.EligibilityError, "Ambiguous merged pull"):
            ELIG.select_merged_pull(pulls, reviewed_revision=REVIEWED_SHA)

        result = ELIG.result_for_live_ci_fetch_failure(
            reviewed_revision=REVIEWED_SHA,
            repository=ELIG.TRUSTED_REPOSITORY,
            error=(
                "Ambiguous merged pull requests for the reviewed revision: "
                "expected exactly one, got 2 (numbers=[10, 11])"
            ),
            producer=self.producer(),
        )
        self.assertEqual(ELIG.VERDICT_NEEDS_RERUN, result["verdict"])
        self.assertFalse(result["ciVerified"])
        self.assertTrue(
            any("Ambiguous merged pull" in item for item in result["blockingIssues"])
        )

    def test_live_fetch_ci_failures_write_needs_trusted_rerun(self):
        cases = (
            "Required check 'unit-tests / Unit tests' from app 15368 is missing",
            "Unit tests check conclusion is skipped; skipped/cancelled/pending "
            "evidence cannot publish",
            "newest workflow run attempt conclusion must be success, got failure",
            "PR head moved during evaluation (TOCTOU); refusing stale evidence",
            "Ambiguous merged pull requests for the reviewed revision: "
            "expected exactly one, got 2 (numbers=[10, 11])",
        )
        for message in cases:
            with self.subTest(message=message):
                with tempfile.TemporaryDirectory() as temporary:
                    json_path = Path(temporary) / "elig.json"
                    summary_path = Path(temporary) / "elig.md"
                    original_fetch = ELIG.fetch_ci_evidence_from_github

                    def boom(message=message, **_kwargs):
                        raise ELIG.EligibilityError(message)

                    ELIG.fetch_ci_evidence_from_github = boom
                    previous_token = os.environ.get("GITHUB_TOKEN")
                    os.environ["GITHUB_TOKEN"] = "test-token"
                    try:
                        code = ELIG.main(
                            [
                                "--reviewed-revision",
                                REVIEWED_SHA,
                                "--fetch-ci",
                                "--json",
                                str(json_path),
                                "--summary",
                                str(summary_path),
                            ]
                        )
                    finally:
                        ELIG.fetch_ci_evidence_from_github = original_fetch
                        if previous_token is None:
                            os.environ.pop("GITHUB_TOKEN", None)
                        else:
                            os.environ["GITHUB_TOKEN"] = previous_token

                    self.assertNotEqual(0, code)
                    payload = json.loads(json_path.read_text(encoding="utf-8"))
                    self.assertEqual(ELIG.VERDICT_NEEDS_RERUN, payload["verdict"])
                    self.assertEqual(
                        ELIG.EVIDENCE_KIND, payload["kind"]
                    )
                    self.assertEqual(1, payload["schemaVersion"])
                    self.assertFalse(payload["ciVerified"])
                    self.assertTrue(
                        any(message in item for item in payload["blockingIssues"])
                    )
                    self.assertTrue(payload["remediation"])
                    summary = summary_path.read_text(encoding="utf-8")
                    self.assertIn("needs_trusted_rerun", summary)
                    self.assertIn(message.split(";", 1)[0][:40], summary)

    def test_planner_never_unlocks_auto_publish_or_unit_tests_flag(self):
        evidence = ELIG.evaluate_release_eligibility(
            reviewed_revision=REVIEWED_SHA,
            ci_evidence=ci_fixture(),
            producer=self.producer(),
        )
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "elig.json"
            path.write_text(json.dumps(evidence), encoding="utf-8")
            with self.assertRaisesRegex(PLAN.PlanError, "cannot be unlocked"):
                PLAN.resolve_eligibility_for_plan(
                    head_revision=REVIEWED_SHA,
                    eligibility_evidence_path=path,
                    allow_auto_publish=True,
                    models=[],
                )
            loaded, per_model = PLAN.resolve_eligibility_for_plan(
                head_revision=REVIEWED_SHA,
                eligibility_evidence_path=path,
                allow_auto_publish=False,
                models=[{"modelDirectory": "inference-models/Alpha", "headVersion": "1.0.0"}],
            )
            self.assertTrue(per_model["*"])
            self.assertEqual("push", loaded["producer"]["eventName"])

        # Dispatch-produced evidence is not trusted by the planner.
        evidence["producer"] = self.producer(eventName="workflow_dispatch")
        self.assertFalse(
            ELIG.eligibility_accepts_for_planner(
                evidence, head_revision=REVIEWED_SHA
            )
        )
        self.assertFalse(
            ELIG.eligibility_proves_publish(evidence, head_revision=REVIEWED_SHA)
        )

    def test_workflow_contract_permissions_and_fetch(self):
        workflow = ELIGIBILITY_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("push:", workflow)
        self.assertIn("branches: [master]", workflow)
        self.assertIn("pull_request:", workflow)
        self.assertIn("github.event_name == 'pull_request'", workflow)
        self.assertIn(
            "github.event_name != 'pull_request' && github.ref == 'refs/heads/master'",
            workflow,
        )
        self.assertNotIn("pull_request_target:", workflow)
        self.assertIn("contents: read", workflow)
        self.assertIn("actions: read", workflow)
        self.assertIn("checks: read", workflow)
        self.assertIn("pull-requests: read", workflow)
        self.assertNotIn("id-token:", workflow)
        self.assertNotIn("secrets.", workflow)
        self.assertIn("--fetch-ci", workflow)
        self.assertNotIn("not_evaluated", workflow)
        self.assertIn("git fetch --no-tags origin", workflow)
        self.assertIn("fetch_ok=false", workflow)
        self.assertIn("needs_trusted_rerun", workflow)
        self.assertIn("behavior_evidence_path must be a relative path", workflow)
        self.assertIn("scripts.tests.test_evaluate_release_eligibility", workflow)
        self.assertIn("scripts.tests.test_plan_model_releases", workflow)

        action_and_dispatch_lines = [
            line.strip()
            for line in workflow.splitlines()
            if line.strip().startswith("uses:") or "gh workflow run" in line
        ]
        for line in action_and_dispatch_lines:
            self.assertNotIn("publish-model-image", line)
            self.assertNotIn("self-hosted-unit-tests", line)
        self.assertFalse(
            any("gh workflow run" in line for line in action_and_dispatch_lines)
        )

        action_references = [
            line.strip().removeprefix("uses: ").split(" #", maxsplit=1)[0]
            for line in workflow.splitlines()
            if line.strip().startswith("uses:")
        ]
        for reference in action_references:
            revision = reference.rsplit("@", maxsplit=1)[-1]
            self.assertRegex(revision, r"^[0-9a-f]{40}$")

    def test_docs_describe_schema_producer_and_behavior_cap(self):
        docs = DOCS_PATH.read_text(encoding="utf-8")
        self.assertIn("ci_verified_behavior_unverified", docs)
        self.assertIn("unit-tests / Unit tests", docs)
        self.assertIn("self-hosted-unit-tests-pr.yml", docs)
        self.assertIn("15368", docs)
        self.assertIn("pending_b3", docs)
        self.assertIn("producer", docs)
        self.assertIn("advisory only", docs)
        self.assertIn("squash_tree_match", docs)
        self.assertIn("trusted isolated behavior job", docs)
        self.assertIn("path-filtered `pull_request` job", docs)
        self.assertIn("needs_trusted_rerun", docs)
        self.assertNotIn("`pull_request` /\n`pull_request_target` triggers", docs)

    def test_evidence_omits_secrets_and_raw_predictions(self):
        info = model_info()
        result = ELIG.evaluate_release_eligibility(
            reviewed_revision=REVIEWED_SHA,
            ci_evidence=ci_fixture(),
            behavior_evidence=valid_behavior(info=info),
            model_id="SyntheticFixture",
            version="1.0.0",
            model_info=info,
            producer=self.producer(),
        )
        blob = json.dumps(result)
        self.assertIn("predictionDigest", blob)
        self.assertNotIn('"predictions"', blob)
        with self.assertRaisesRegex(ELIG.EligibilityError, "forbidden"):
            ELIG.evaluate_release_eligibility(
                reviewed_revision=REVIEWED_SHA,
                ci_evidence={**ci_fixture(), "hf_token": "x"},
                producer=self.producer(),
            )


if __name__ == "__main__":
    unittest.main()
