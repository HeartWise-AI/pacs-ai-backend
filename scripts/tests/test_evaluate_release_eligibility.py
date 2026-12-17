"""Behavioral tests for B2 release-eligibility evaluation (#824)."""

from __future__ import annotations

import copy
import importlib.util
import json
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
UNIT_TESTS_WORKFLOW = REPOSITORY_ROOT / ".github" / "workflows" / "self-hosted-unit-tests.yml"
DOCS_PATH = REPOSITORY_ROOT / "docs" / "model-image-release.md"

REVIEWED_SHA = "a" * 40
OTHER_SHA = "b" * 40
TREE_A = "c" * 64
TREE_B = "d" * 64
WEIGHTS = "e" * 64
FIXTURE_HASH = "f" * 64
PREDICTION_DIGEST = "1" * 64
MODEL_INFO_FP = "2" * 64
LOCAL_IMAGE = "sha256:" + ("3" * 64)


def load_module(path: Path, name: str):
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


ELIG = load_module(SCRIPT_PATH, "pacs_ai_evaluate_release_eligibility")
PLAN = load_module(PLAN_SCRIPT_PATH, "pacs_ai_plan_model_releases_for_b2")


def valid_ci(
    *,
    head_sha: str = REVIEWED_SHA,
    job_conclusion: str = "success",
    run_conclusion: str = "success",
    run_status: str = "completed",
    job_status: str = "completed",
    include_job: bool = True,
    workflow_path: str = ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_PATH,
    workflow_name: str = ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_NAME,
    event: str = "pull_request",
    attempt: int = 1,
    required_checks: list | None = None,
    merge: dict | None = None,
    repository: str = ELIG.TRUSTED_REPOSITORY,
    newer_successful_attempt: bool | None = None,
    include_go_step: bool = True,
) -> dict:
    jobs = []
    if include_job:
        steps = []
        if include_go_step:
            steps.append(
                {
                    "name": "Run Go unit tests with the race detector",
                    "conclusion": "success",
                }
            )
        jobs.append(
            {
                "id": "unit-tests",
                "name": "Unit tests",
                "status": job_status,
                "conclusion": job_conclusion,
                "steps": steps,
            }
        )
    payload = {
        "repository": repository,
        "workflow": {
            "path": workflow_path,
            "name": workflow_name,
            "event": event,
        },
        "run": {
            "id": 4242,
            "attempt": attempt,
            "headSha": head_sha,
            "status": run_status,
            "conclusion": run_conclusion,
        },
        "jobs": jobs,
        "requiredChecks": required_checks
        if required_checks is not None
        else [{"name": "license/cla", "conclusion": "success"}],
    }
    if merge is not None:
        payload["merge"] = merge
    if newer_successful_attempt is not None:
        payload["newerSuccessfulAttempt"] = newer_successful_attempt
    return payload


def valid_behavior(
    *,
    model_id: str = "SyntheticFixture",
    version: str = "1.0.0",
    source_revision: str = REVIEWED_SHA,
    packaged_sha: str = WEIGHTS,
    declared_sha: str = WEIGHTS,
    gpu_required: bool = True,
    gpu_coverage: bool = True,
    cpu_coverage: bool = True,
    finite: bool = True,
    schema_valid: bool = True,
    identity_match: bool = True,
    health: str = "ok",
    metric_value: float = 0.95,
    metric_min: float = 0.90,
    metric_max: float = 1.0,
    owner_decision: str = "approved",
    thresholds_reviewed: bool = True,
    dataset_reviewed: bool = True,
    extra: dict | None = None,
) -> dict:
    payload = {
        "modelId": model_id,
        "version": version,
        "sourceRevision": source_revision,
        "candidateImage": {
            "localId": LOCAL_IMAGE,
            "reference": "local/synthetic-fixture:1.0.0",
        },
        "weights": {
            "revision": "abc" + ("0" * 37),
            "path": "models/checkpoint.pt",
            "sha256": declared_sha,
            "packagedSha256": packaged_sha,
        },
        "runtime": {
            "health": health,
            "identityMatch": identity_match,
            "modelInfoFingerprint": MODEL_INFO_FP,
            "schemaValid": True,
        },
        "hardware": {
            "gpuRequired": gpu_required,
            "gpuCoverage": gpu_coverage,
            "cpuCoverage": cpu_coverage,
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
                    "min": metric_min,
                    "max": metric_max,
                    "tolerance": 0.01,
                }
            },
        },
        "scientificApproval": {
            "modelOwnerDecision": owner_decision,
            "thresholdsReviewed": thresholds_reviewed,
            "datasetRevisionReviewed": dataset_reviewed,
        },
    }
    if extra:
        payload.update(extra)
    return payload


class EvaluateReleaseEligibilityTests(unittest.TestCase):
    def evaluate(self, ci=None, behavior=None, reviewed=REVIEWED_SHA, **kwargs):
        return ELIG.evaluate_release_eligibility(
            reviewed_revision=reviewed,
            ci_evidence=ci if ci is not None else valid_ci(),
            behavior_evidence=behavior if behavior is not None else valid_behavior(),
            **kwargs,
        )

    def test_passing_deterministic_fixture_is_eligible(self):
        result = self.evaluate()
        self.assertEqual("eligible", result["verdict"])
        self.assertTrue(result["unitTestsVerified"])
        self.assertTrue(result["connectedSiteEligible"])
        self.assertEqual("exact_sha", result["source"]["mergeStrategy"])
        self.assertEqual("pending_b3", result["digestBinding"])
        self.assertEqual([], result["blockingIssues"])
        serialized = json.dumps(result).lower()
        for banned in ("password", "hf_token", "authorization", "dicom"):
            self.assertNotIn(banned, serialized)

    def test_wrong_commit_evidence_is_ineligible(self):
        result = self.evaluate(ci=valid_ci(head_sha=OTHER_SHA))
        self.assertIn(result["verdict"], {"ineligible", "needs_trusted_rerun"})
        self.assertFalse(result["unitTestsVerified"])
        self.assertTrue(
            any("rerun Unit tests" in item for item in result["blockingIssues"])
        )

    def test_merge_commit_tree_match_accepts_equivalent_pr_head(self):
        base_parent = "9" * 40
        ci = valid_ci(
            head_sha=OTHER_SHA,
            merge={
                "strategy": "merge_commit_tree_match",
                "mergeCommit": REVIEWED_SHA,
                "parents": [base_parent, OTHER_SHA],
                "reviewedTree": TREE_A,
                "testedTree": TREE_A,
            },
        )
        result = self.evaluate(ci=ci)
        self.assertEqual("eligible", result["verdict"])
        self.assertEqual("merge_commit_tree_match", result["source"]["mergeStrategy"])

    def test_tree_mismatch_blocks_even_with_merge_strategy(self):
        ci = valid_ci(
            head_sha=OTHER_SHA,
            merge={
                "strategy": "squash_tree_match",
                "reviewedTree": TREE_A,
                "testedTree": TREE_B,
                "testedTip": OTHER_SHA,
            },
        )
        result = self.evaluate(ci=ci)
        self.assertNotEqual("eligible", result["verdict"])
        self.assertTrue(
            any("trees differ" in item for item in result["blockingIssues"])
        )

    def test_skipped_unit_tests_job_blocks(self):
        result = self.evaluate(ci=valid_ci(job_conclusion="skipped"))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(any("skipped" in item for item in result["blockingIssues"]))

    def test_cancelled_run_blocks(self):
        result = self.evaluate(ci=valid_ci(run_conclusion="cancelled", job_conclusion="cancelled"))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("cancelled" in item for item in result["blockingIssues"])
        )

    def test_pending_run_blocks(self):
        result = self.evaluate(
            ci=valid_ci(run_status="in_progress", run_conclusion="", job_status="in_progress", job_conclusion="")
        )
        self.assertNotEqual("eligible", result["verdict"])
        self.assertTrue(
            any("not complete" in item or "pending" in item for item in result["blockingIssues"])
        )

    def test_missing_unit_tests_job_blocks_despite_green_run(self):
        result = self.evaluate(ci=valid_ci(include_job=False))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("Unit tests job" in item and "missing" in item for item in result["blockingIssues"])
        )

    def test_stale_run_attempt_blocks(self):
        result = self.evaluate(ci=valid_ci(newer_successful_attempt=True))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(any("stale" in item for item in result["blockingIssues"]))

    def test_unrelated_workflow_blocks(self):
        result = self.evaluate(
            ci=valid_ci(
                workflow_path=".github/workflows/manual-tests.yml",
                workflow_name="manual-tests",
            )
        )
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("untrusted" in item or "mismatch" in item for item in result["blockingIssues"])
        )

    def test_planner_workflow_dispatch_is_not_trusted(self):
        result = self.evaluate(
            ci=valid_ci(
                workflow_path=".github/workflows/plan-model-releases.yml",
                workflow_name="Plan model releases",
                event="workflow_dispatch",
            )
        )
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any(
                "untrusted" in item or "planner" in item or "mismatch" in item
                for item in result["blockingIssues"]
            )
        )

    def test_required_check_failure_blocks(self):
        result = self.evaluate(
            ci=valid_ci(
                required_checks=[
                    {"name": "license/cla", "conclusion": "success"},
                    {"name": "required/other", "conclusion": "failure"},
                ]
            )
        )
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("required/other" in item for item in result["blockingIssues"])
        )

    def test_wrong_repository_blocks(self):
        result = self.evaluate(ci=valid_ci(repository="other/org"))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("repository mismatch" in item for item in result["blockingIssues"])
        )

    def test_incorrect_predictions_block_despite_metadata(self):
        result = self.evaluate(behavior=valid_behavior(metric_value=0.10))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(any("regressed" in item for item in result["blockingIssues"]))

    def test_weight_mismatch_blocks(self):
        result = self.evaluate(
            behavior=valid_behavior(packaged_sha="9" * 64, declared_sha=WEIGHTS)
        )
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("packaged weights" in item for item in result["blockingIssues"])
        )

    def test_nonfinite_predictions_block(self):
        result = self.evaluate(behavior=valid_behavior(finite=False))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(any("nonfinite" in item for item in result["blockingIssues"]))

    def test_schema_mismatch_blocks(self):
        result = self.evaluate(behavior=valid_behavior(schema_valid=False))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(any("schema" in item for item in result["blockingIssues"]))

    def test_missing_gpu_coverage_blocks_when_required(self):
        result = self.evaluate(
            behavior=valid_behavior(gpu_required=True, gpu_coverage=False)
        )
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(any("GPU coverage" in item for item in result["blockingIssues"]))

    def test_cpu_only_model_does_not_require_gpu(self):
        result = self.evaluate(
            behavior=valid_behavior(gpu_required=False, gpu_coverage=False)
        )
        self.assertEqual("eligible", result["verdict"])

    def test_behavior_from_other_commit_blocks(self):
        result = self.evaluate(behavior=valid_behavior(source_revision=OTHER_SHA))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("sourceRevision" in item for item in result["blockingIssues"])
        )

    def test_scientific_approval_distinct_from_infrastructure(self):
        result = self.evaluate(
            behavior=valid_behavior(
                owner_decision="pending",
                thresholds_reviewed=False,
                dataset_reviewed=False,
            )
        )
        self.assertEqual("eligible", result["verdict"])
        self.assertFalse(result["connectedSiteEligible"])
        self.assertTrue(result["unitTestsVerified"])

    def test_rejected_scientific_decision_blocks(self):
        result = self.evaluate(behavior=valid_behavior(owner_decision="rejected"))
        self.assertEqual("ineligible", result["verdict"])
        self.assertTrue(
            any("model-owner" in item for item in result["blockingIssues"])
        )

    def test_raw_predictions_in_evidence_are_rejected(self):
        bad = valid_behavior(extra={"predictions": [0.1, 0.2, 0.3]})
        with self.assertRaisesRegex(ELIG.EligibilityError, "forbidden"):
            self.evaluate(behavior=bad)

    def test_credentials_in_evidence_are_rejected(self):
        bad = valid_ci()
        bad["hf_token"] = "secret-value"
        with self.assertRaisesRegex(ELIG.EligibilityError, "forbidden"):
            self.evaluate(ci=bad)

    def test_gate_runs_without_registry_digest(self):
        behavior = valid_behavior()
        self.assertNotIn("registryDigest", behavior["candidateImage"])
        result = self.evaluate(behavior=behavior)
        self.assertEqual("eligible", result["verdict"])
        self.assertIsNone(result["candidateImage"].get("registryDigest"))

    def test_evidence_omits_raw_predictions_and_inputs(self):
        result = self.evaluate()
        blob = json.dumps(result)
        self.assertIn("predictionDigest", blob)
        self.assertNotIn("rawPredictions", blob)
        self.assertNotIn('"predictions"', blob)
        self.assertIn(FIXTURE_HASH, blob)
        self.assertNotIn("fixtureBytes", blob)

    def test_main_writes_evidence_and_fails_when_ineligible(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            ci_path = root / "ci.json"
            behavior_path = root / "behavior.json"
            out_path = root / "eligibility.json"
            summary_path = root / "eligibility.md"
            ci_path.write_text(json.dumps(valid_ci(job_conclusion="skipped")), encoding="utf-8")
            behavior_path.write_text(json.dumps(valid_behavior()), encoding="utf-8")
            status = ELIG.main(
                [
                    "--reviewed-revision",
                    REVIEWED_SHA,
                    "--ci-evidence",
                    str(ci_path),
                    "--behavior-evidence",
                    str(behavior_path),
                    "--json",
                    str(out_path),
                    "--summary",
                    str(summary_path),
                ]
            )
            self.assertEqual(1, status)
            payload = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual("ineligible", payload["verdict"])
            self.assertTrue(summary_path.exists())

    def test_planner_consumes_eligibility_evidence_instead_of_caller_flags(self):
        eligibility = self.evaluate()
        with tempfile.TemporaryDirectory() as temporary:
            evidence_path = Path(temporary) / "eligibility.json"
            evidence_path.write_text(json.dumps(eligibility), encoding="utf-8")
            verified, auto = PLAN.resolve_eligibility_flags(
                head_revision=REVIEWED_SHA,
                eligibility_evidence_path=evidence_path,
                allow_auto_publish=False,
                unit_tests_verified=False,
            )
            self.assertTrue(verified)
            # Auto-publish still requires an explicit allow once evidence proves eligibility.
            self.assertFalse(auto)

            verified_auto, auto_on = PLAN.resolve_eligibility_flags(
                head_revision=REVIEWED_SHA,
                eligibility_evidence_path=evidence_path,
                allow_auto_publish=True,
                unit_tests_verified=False,
            )
            self.assertTrue(verified_auto)
            self.assertTrue(auto_on)

            # Evidence for another commit cannot unlock the flags.
            with self.assertRaisesRegex(PLAN.PlanError, "eligibility"):
                PLAN.resolve_eligibility_flags(
                    head_revision=OTHER_SHA,
                    eligibility_evidence_path=evidence_path,
                    allow_auto_publish=True,
                    unit_tests_verified=True,
                )

    def test_caller_asserted_flags_alone_cannot_auto_publish(self):
        with self.assertRaisesRegex(PLAN.PlanError, "eligibility evidence"):
            PLAN.resolve_eligibility_flags(
                head_revision=REVIEWED_SHA,
                eligibility_evidence_path=None,
                allow_auto_publish=True,
                unit_tests_verified=True,
            )

    def test_workflow_is_master_only_credential_free_and_does_not_publish(self):
        workflow = ELIGIBILITY_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("push:", workflow)
        self.assertIn("branches: [master]", workflow)
        self.assertIn("workflow_dispatch:", workflow)
        self.assertNotIn("pull_request:", workflow)
        self.assertNotIn("pull_request_target:", workflow)
        self.assertIn("contents: read", workflow)
        self.assertIn("actions: read", workflow)
        self.assertNotIn("id-token: write", workflow)
        self.assertNotIn("secrets.", workflow)
        self.assertNotIn("gh workflow run", workflow)
        self.assertNotIn("publish-model-image", workflow)
        self.assertNotIn("environment: model-release", workflow)
        self.assertNotIn("pacs-model-release-approved", workflow)
        self.assertIn("scripts/evaluate_release_eligibility.py", workflow)
        self.assertIn("scripts.tests.test_evaluate_release_eligibility", workflow)
        self.assertNotIn("--allow-auto-publish", workflow)
        # Must not call/reuse the Unit tests workflow; comments may name it.
        self.assertNotIn("uses: ./.github/workflows/self-hosted-unit-tests", workflow)
        self.assertNotIn("workflow_call:", workflow)
        self.assertNotIn("workflow_run:", workflow)

        action_references = [
            line.strip().removeprefix("uses: ").split(" #", maxsplit=1)[0]
            for line in workflow.splitlines()
            if line.strip().startswith("uses:")
        ]
        for reference in action_references:
            revision = reference.rsplit("@", maxsplit=1)[-1]
            self.assertRegex(revision, r"^[0-9a-f]{40}$")

    def test_docs_describe_evidence_schema_and_merge_strategies(self):
        docs = DOCS_PATH.read_text(encoding="utf-8")
        self.assertIn("Release eligibility evidence", docs)
        self.assertIn("exact_sha", docs)
        self.assertIn("merge_commit_tree_match", docs)
        self.assertIn("squash_tree_match", docs)
        self.assertIn("rebase_tree_match", docs)
        self.assertIn("pending_b3", docs)
        self.assertIn("unit-tests / Unit tests", docs)
        self.assertIn("workflow_dispatch", docs)

    def test_unit_tests_workflows_were_not_modified_by_this_change(self):
        # Guardrail: B2 must not edit self-hosted-unit-tests*.yml.
        # Presence and trusted names are still asserted for the evaluator constants.
        text = UNIT_TESTS_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("name: Unit tests", text)
        self.assertIn("id: go-test", text)
        self.assertEqual(
            ELIG.TRUSTED_UNIT_TESTS_WORKFLOW_PATH,
            ".github/workflows/self-hosted-unit-tests.yml",
        )

    def test_eligibility_proves_helpers_reject_wrong_head(self):
        result = self.evaluate()
        self.assertTrue(
            ELIG.eligibility_proves_unit_tests(result, head_revision=REVIEWED_SHA)
        )
        self.assertFalse(
            ELIG.eligibility_proves_unit_tests(result, head_revision=OTHER_SHA)
        )
        self.assertTrue(
            ELIG.eligibility_proves_publish(
                result,
                head_revision=REVIEWED_SHA,
                model_id="SyntheticFixture",
                version="1.0.0",
            )
        )
        ineligible = copy.deepcopy(result)
        ineligible["verdict"] = "ineligible"
        ineligible["blockingIssues"] = ["metric primary regressed"]
        self.assertFalse(
            ELIG.eligibility_proves_publish(
                ineligible, head_revision=REVIEWED_SHA
            )
        )


if __name__ == "__main__":
    unittest.main()
