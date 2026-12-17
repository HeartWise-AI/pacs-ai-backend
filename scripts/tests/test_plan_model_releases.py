import hashlib
import importlib.util
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "plan_model_releases.py"
PUBLISH_WORKFLOW = REPOSITORY_ROOT / ".github" / "workflows" / "publish-model-image.yml"
PLAN_WORKFLOW = REPOSITORY_ROOT / ".github" / "workflows" / "plan-model-releases.yml"
UNIT_TESTS_WORKFLOW = REPOSITORY_ROOT / ".github" / "workflows" / "self-hosted-unit-tests.yml"
UNIT_TESTS_PR_WORKFLOW = (
    REPOSITORY_ROOT / ".github" / "workflows" / "self-hosted-unit-tests-pr.yml"
)

MODEL_REVISION = "b" * 40
WEIGHTS_SHA256 = "c" * 64
BASE_REVISION = "a" * 40
HEAD_REVISION = "d" * 40


def load_module():
    spec = importlib.util.spec_from_file_location("pacs_ai_plan_model_releases", SCRIPT_PATH)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {SCRIPT_PATH}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


PLAN = load_module()


def valid_manifest(version: str = "1.0.0", *, local: bool = False) -> dict:
    payload = {
        "modelId": "Example",
        "modelName": "Example",
        "version": version,
        "provenance": {
            "sourceRepository": "HeartWise-AI/pacs-ai-backend",
            "sourceRevision": None,
            "modelRepository": "heartwise/example",
            "modelRevision": MODEL_REVISION,
            "weightsPath": "release/model.pt",
            "weightsSha256": WEIGHTS_SHA256,
        },
    }
    if local:
        payload = {
            "modelId": "Local",
            "modelName": "Local",
            "version": version,
            "releaseChannel": "local",
        }
    return payload


class PlanModelReleasesTests(unittest.TestCase):
    def setUp(self):
        self.mapping = {
            "inference-models/Alpha": "heartwisehub/pacs-ai-alpha",
            "inference-models/Beta": "heartwisehub/pacs-ai-beta",
            "inference-models/Family/Child": "heartwisehub/pacs-ai-child",
        }
        self.base_files: dict[str, str] = {}
        self.head_files: dict[str, str] = {}
        for key, version in (
            ("inference-models/Alpha", "1.0.0"),
            ("inference-models/Beta", "2.0.0"),
            ("inference-models/Family/Child", "3.0.0"),
        ):
            text = json.dumps(valid_manifest(version))
            self.base_files[f"{key}/data/model_info.json"] = text
            self.head_files[f"{key}/data/model_info.json"] = text
            self.base_files[f"{key}/Dockerfile"] = "FROM python:3.12.1-slim\n"
            self.head_files[f"{key}/Dockerfile"] = "FROM python:3.12.1-slim\n"

    def read_base(self, path: str) -> str | None:
        return self.base_files.get(path)

    def read_head(self, path: str) -> str | None:
        return self.head_files.get(path)

    def plan(
        self,
        changed: list[PLAN.ChangedPath],
        *,
        auto_publish: bool = False,
        unit_tests_verified: bool = False,
    ):
        return PLAN.build_release_plan(
            changed,
            base_revision=BASE_REVISION,
            head_revision=HEAD_REVISION,
            mapping=self.mapping,
            read_base=self.read_base,
            read_head=self.read_head,
            auto_publish_enabled=auto_publish,
            unit_tests_verified=unit_tests_verified,
        )

    def bump(self, key: str, version: str) -> None:
        payload = valid_manifest(version)
        self.head_files[f"{key}/data/model_info.json"] = json.dumps(payload)

    def test_docs_only_change_is_noop(self):
        plan = self.plan(
            [
                PLAN.ChangedPath("docs/model-image-release.md", "M"),
                PLAN.ChangedPath("AGENTS.md", "M"),
                PLAN.ChangedPath("inference-models/Alpha/README.md", "M"),
            ]
        )
        self.assertEqual("noop", plan["outcome"])
        self.assertEqual([], plan["models"])
        self.assertEqual([], plan["publishMatrix"])

    def test_single_model_change_with_version_bump_is_review_ready(self):
        self.bump("inference-models/Alpha", "1.0.1")
        self.head_files["inference-models/Alpha/logic.py"] = "print('patched')\n"
        plan = self.plan(
            [PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
             PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M")]
        )
        self.assertEqual("review", plan["outcome"])
        self.assertEqual(1, len(plan["models"]))
        model = plan["models"][0]
        self.assertEqual("review_ready", model["decision"])
        self.assertEqual("1.0.1", model["headVersion"])
        self.assertFalse(model["publish"])
        self.assertEqual([], plan["publishMatrix"])
        self.assertEqual("inference-models/Alpha", plan["reviewRequired"][0]["modelDirectory"])

    def test_missing_version_bump_blocks_silent_publish(self):
        self.head_files["inference-models/Alpha/logic.py"] = "print('patched')\n"
        plan = self.plan([PLAN.ChangedPath("inference-models/Alpha/logic.py", "M")])
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual("needs_version_bump", plan["models"][0]["decision"])
        self.assertEqual([], plan["publishMatrix"])
        self.assertTrue(plan["blocked"])

    def test_shared_template_fix_lists_all_mapped_models(self):
        plan = self.plan(
            [PLAN.ChangedPath("inference-model-template/utils/model_lifecycle.py", "M")]
        )
        self.assertEqual("blocked", plan["outcome"])
        self.assertTrue(plan["sharedImpact"])
        directories = {model["modelDirectory"] for model in plan["models"]}
        self.assertEqual(set(self.mapping), directories)
        for model in plan["models"]:
            self.assertEqual("needs_version_bump", model["decision"])
            self.assertIn("shared_runtime_or_release_inputs", model["reasons"])

    def test_shared_fix_with_bumps_becomes_review_list(self):
        self.bump("inference-models/Alpha", "1.1.0")
        self.bump("inference-models/Beta", "2.0.1")
        self.bump("inference-models/Family/Child", "3.0.1")
        plan = self.plan(
            [PLAN.ChangedPath("inference-model-template/utils/resource_config.py", "M")]
        )
        self.assertEqual("review", plan["outcome"])
        self.assertEqual(3, len(plan["reviewRequired"]))
        self.assertTrue(
            all(item["decision"] == "review_ready" for item in plan["reviewRequired"])
        )

    def test_several_models_changed(self):
        self.bump("inference-models/Alpha", "1.0.1")
        self.bump("inference-models/Beta", "2.1.0")
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/requirements.txt", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
                PLAN.ChangedPath("inference-models/Beta/Dockerfile", "M"),
                PLAN.ChangedPath("inference-models/Beta/data/model_info.json", "M"),
            ]
        )
        self.assertEqual("review", plan["outcome"])
        self.assertEqual(
            {"inference-models/Alpha", "inference-models/Beta"},
            {model["modelDirectory"] for model in plan["models"]},
        )

    def test_local_only_model_is_excluded(self):
        local_key = "inference-models/LocalOnly"
        self.head_files[f"{local_key}/data/model_info.json"] = json.dumps(
            valid_manifest("0.1.0", local=True)
        )
        self.head_files[f"{local_key}/Dockerfile.local"] = "FROM python:3.12.1-slim\n"
        plan = self.plan([PLAN.ChangedPath(f"{local_key}/logic.py", "M")])
        self.assertEqual(1, len(plan["models"]))
        self.assertEqual("excluded_local", plan["models"][0]["decision"])
        self.assertEqual([], plan["publishMatrix"])

    def test_deleted_model_is_not_publishable(self):
        del self.head_files["inference-models/Alpha/data/model_info.json"]
        del self.head_files["inference-models/Alpha/Dockerfile"]
        plan = self.plan(
            [PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "D")]
        )
        self.assertEqual("removed", plan["models"][0]["decision"])
        self.assertEqual([], plan["publishMatrix"])

    def test_renamed_model_directory(self):
        old = "inference-models/Alpha"
        new = "inference-models/AlphaRenamed"
        self.mapping[new] = "heartwisehub/pacs-ai-alpha"
        del self.mapping[old]
        self.head_files[f"{new}/data/model_info.json"] = json.dumps(valid_manifest("1.0.1"))
        self.head_files[f"{new}/Dockerfile"] = "FROM python:3.12.1-slim\n"
        del self.head_files[f"{old}/data/model_info.json"]
        del self.head_files[f"{old}/Dockerfile"]
        plan = self.plan(
            [
                PLAN.ChangedPath(
                    f"{new}/data/model_info.json",
                    "R",
                    previous_path=f"{old}/data/model_info.json",
                ),
                PLAN.ChangedPath(
                    f"{new}/Dockerfile",
                    "R",
                    previous_path=f"{old}/Dockerfile",
                ),
            ]
        )
        decisions = {model["modelDirectory"]: model["decision"] for model in plan["models"]}
        self.assertEqual("removed", decisions[old])
        self.assertEqual("review_ready", decisions[new])

    def test_helper_move_between_models_keeps_source_subject_to_gates(self):
        self.bump("inference-models/Beta", "2.0.1")
        self.head_files["inference-models/Beta/utils/helper.py"] = "def helper():\n    return 1\n"
        plan = self.plan(
            [
                PLAN.ChangedPath(
                    "inference-models/Beta/utils/helper.py",
                    "R",
                    previous_path="inference-models/Alpha/utils/helper.py",
                ),
                PLAN.ChangedPath("inference-models/Beta/data/model_info.json", "M"),
            ]
        )
        by_dir = {model["modelDirectory"]: model for model in plan["models"]}
        self.assertEqual("needs_version_bump", by_dir["inference-models/Alpha"]["decision"])
        self.assertEqual("review_ready", by_dir["inference-models/Beta"]["decision"])
        self.assertNotIn("renamed", by_dir["inference-models/Beta"]["reasons"])
        self.assertNotIn("renamed_away", by_dir["inference-models/Alpha"]["reasons"])
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual([], plan["publishMatrix"])

    def test_nested_family_model_is_selected(self):
        self.bump("inference-models/Family/Child", "3.1.0")
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Family/Child/utils/http_utils.py", "M"),
                PLAN.ChangedPath("inference-models/Family/Child/data/model_info.json", "M"),
            ]
        )
        self.assertEqual(
            ["inference-models/Family/Child"],
            [model["modelDirectory"] for model in plan["models"]],
        )
        self.assertEqual("review_ready", plan["models"][0]["decision"])

    def test_incomplete_provenance_blocks_publish(self):
        payload = valid_manifest("1.0.1")
        del payload["provenance"]["weightsSha256"]
        self.head_files["inference-models/Alpha/data/model_info.json"] = json.dumps(payload)
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ]
        )
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual("needs_immutable_inputs", plan["models"][0]["decision"])

    def test_parent_directory_weights_path_blocks_publish(self):
        payload = valid_manifest("1.0.1")
        payload["provenance"]["weightsPath"] = "../model.pt"
        self.head_files["inference-models/Alpha/data/model_info.json"] = json.dumps(payload)
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ]
        )
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual("needs_immutable_inputs", plan["models"][0]["decision"])
        self.assertTrue(
            any(
                "weightsPath" in issue
                for issue in plan["models"][0]["blockingIssues"]
            )
        )
        self.assertEqual([], plan["publishMatrix"])

    def test_unknown_base_revision_fails_visibly(self):
        with self.assertRaisesRegex(PLAN.PlanError, "absent"):
            PLAN.build_release_plan(
                [PLAN.ChangedPath("docs/readme.md", "M")],
                base_revision="0" * 40,
                head_revision=HEAD_REVISION,
                mapping=self.mapping,
                read_base=self.read_base,
                read_head=self.read_head,
            )

    def test_auto_publish_remains_off_by_default(self):
        self.bump("inference-models/Alpha", "1.0.1")
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ]
        )
        self.assertFalse(plan["autoPublishEnabled"])
        self.assertEqual([], plan["publishMatrix"])

    def test_allow_auto_publish_fills_matrix_with_pinned_revision(self):
        self.bump("inference-models/Alpha", "1.0.1")
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ],
            auto_publish=True,
            unit_tests_verified=True,
        )
        self.assertEqual("publish", plan["outcome"])
        self.assertEqual(
            [
                {
                    "modelDirectory": "inference-models/Alpha",
                    "imageRepository": "heartwisehub/pacs-ai-alpha",
                    "version": "1.0.1",
                    "sourceRevision": HEAD_REVISION,
                }
            ],
            plan["publishMatrix"],
        )

    def test_skipped_unit_tests_cannot_publish_silently(self):
        self.bump("inference-models/Alpha", "1.0.1")
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ],
            auto_publish=True,
            unit_tests_verified=False,
        )
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual("needs_test_evidence", plan["models"][0]["decision"])
        self.assertEqual([], plan["publishMatrix"])
        self.assertFalse(plan["unitTestsVerified"])

    def test_mapping_file_change_is_shared_impact(self):
        self.bump("inference-models/Alpha", "1.1.0")
        self.bump("inference-models/Beta", "2.0.1")
        self.bump("inference-models/Family/Child", "3.0.1")
        plan = self.plan(
            [PLAN.ChangedPath(".github/model-image-repositories.json", "M")]
        )
        self.assertTrue(plan["sharedImpact"])
        self.assertEqual(
            {".github/model-image-repositories.json"},
            set(plan["sharedInputs"]),
        )
        self.assertEqual(set(self.mapping), {model["modelDirectory"] for model in plan["models"]})
        self.assertTrue(all(model["decision"] == "review_ready" for model in plan["models"]))

    def test_publish_workflow_change_is_shared_impact(self):
        plan = self.plan(
            [PLAN.ChangedPath(".github/workflows/publish-model-image.yml", "M")]
        )
        self.assertEqual("blocked", plan["outcome"])
        self.assertTrue(plan["sharedImpact"])
        self.assertIn(
            ".github/workflows/publish-model-image.yml",
            plan["sharedInputs"],
        )
        self.assertEqual(set(self.mapping), {model["modelDirectory"] for model in plan["models"]})
        self.assertTrue(
            all(model["decision"] == "needs_version_bump" for model in plan["models"])
        )

    def test_unknown_path_blocks_with_undetermined_impact(self):
        plan = self.plan([PLAN.ChangedPath("packaging/base-image/Dockerfile", "M")])
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual(["packaging/base-image/Dockerfile"], plan["unknownPaths"])
        self.assertEqual([], plan["models"])
        self.assertEqual([], plan["publishMatrix"])
        self.assertIn("cannot be determined", plan["summary"])

    def test_known_no_impact_root_is_noop(self):
        plan = self.plan([PLAN.ChangedPath("api-pacs/module/inference/service.go", "M")])
        self.assertEqual("noop", plan["outcome"])
        self.assertEqual([], plan["models"])
        self.assertEqual([], plan["unknownPaths"])

    def test_plan_is_deterministic_for_identical_inputs(self):
        self.bump("inference-models/Beta", "2.0.1")
        self.bump("inference-models/Alpha", "1.0.1")
        changed = [
            PLAN.ChangedPath("inference-models/Beta/logic.py", "M"),
            PLAN.ChangedPath("inference-models/Beta/data/model_info.json", "M"),
            PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
            PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
        ]
        first = self.plan(changed)
        second = self.plan(list(reversed(changed)))
        self.assertEqual(
            json.dumps(first, sort_keys=True),
            json.dumps(second, sort_keys=True),
        )

    def test_api_only_change_does_not_select_models(self):
        plan = self.plan([PLAN.ChangedPath("api-pacs/main.go", "M")])
        self.assertEqual("noop", plan["outcome"])
        self.assertEqual([], plan["models"])

    def test_parse_name_status_supports_renames(self):
        changed = PLAN.parse_name_status_line(
            "R100\tinference-models/Old/logic.py\tinference-models/New/logic.py"
        )
        self.assertEqual("R", changed.status)
        self.assertEqual("inference-models/New/logic.py", changed.path)
        self.assertEqual("inference-models/Old/logic.py", changed.previous_path)

    def test_parse_name_status_z_supports_type_change(self):
        payload = "T\0inference-models/Alpha/logic.py\0"
        changed = PLAN.parse_name_status_z(payload)
        self.assertEqual(1, len(changed))
        self.assertEqual("T", changed[0].status)
        self.assertEqual("inference-models/Alpha/logic.py", changed[0].path)

    def test_parse_name_status_rejects_unmerged_status(self):
        with self.assertRaisesRegex(PLAN.PlanError, "Unsupported git change status U"):
            PLAN.parse_name_status_z("U\0inference-models/Alpha/logic.py\0")

    def test_inference_models_tests_tree_is_no_impact(self):
        self.assertEqual(
            "no_impact",
            PLAN.classify_changed_path(
                "inference-models/tests/test_series_uid_avi_overwrite.py"
            ),
        )
        plan = self.plan(
            [
                PLAN.ChangedPath(
                    "inference-models/tests/test_series_uid_avi_overwrite.py", "M"
                )
            ]
        )
        self.assertEqual("noop", plan["outcome"])
        self.assertEqual([], plan["models"])

    def test_file_directly_under_inference_models_is_unknown(self):
        path = "inference-models/shared_helper.py"
        self.assertEqual("unknown", PLAN.classify_changed_path(path))
        plan = self.plan([PLAN.ChangedPath(path, "M")])
        self.assertEqual("blocked", plan["outcome"])
        self.assertIn(path, plan["unknownPaths"])

    def test_unmapped_model_fallback_uses_first_directory_only(self):
        key = PLAN.model_key_for_path(
            "inference-models/NewModel/utils/helper.py",
            mapped_keys=[],
            read_base=lambda _path: None,
            read_head=lambda _path: None,
        )
        self.assertEqual("inference-models/NewModel", key)
        tests_key = PLAN.model_key_for_path(
            "inference-models/tests/test_series_uid_avi_overwrite.py",
            mapped_keys=[],
            read_base=lambda _path: None,
            read_head=lambda _path: None,
        )
        self.assertEqual("inference-models/tests", tests_key)

    def test_main_returns_blocked_status_for_missing_bump(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            plan_path = root / "plan.json"
            with (
                mock.patch.object(
                    PLAN,
                    "plan_from_git",
                    return_value=self.plan(
                        [PLAN.ChangedPath("inference-models/Alpha/logic.py", "M")]
                    ),
                ),
                mock.patch.object(PLAN.sys, "stderr", new=mock.Mock()),
            ):
                status = PLAN.main(
                    ["--base", BASE_REVISION, "--head", HEAD_REVISION, "--json", str(plan_path)]
                )
            self.assertEqual(1, status)
            payload = json.loads(plan_path.read_text(encoding="utf-8"))
            self.assertEqual("blocked", payload["outcome"])

    def test_plan_workflow_is_credential_free_and_not_on_pull_request(self):
        workflow = PLAN_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("push:", workflow)
        self.assertIn("branches: [master]", workflow)
        self.assertIn("workflow_dispatch:", workflow)
        self.assertNotIn("pull_request:", workflow)
        self.assertNotIn("pull_request_target:", workflow)
        self.assertNotIn("workflow_run:", workflow)
        self.assertIn("contents: read", workflow)
        self.assertNotIn("id-token: write", workflow)
        self.assertNotIn("pacs-backend-approved", workflow)
        self.assertIn("scripts/plan_model_releases.py", workflow)
        self.assertNotIn("--allow-auto-publish", workflow)
        self.assertNotIn("--unit-tests-verified", workflow)
        self.assertNotIn("--eligibility-evidence", workflow)
        self.assertNotIn("--fetch-ci", workflow)
        self.assertNotIn("gh workflow run", workflow)
        self.assertNotIn("secrets.", workflow)
        self.assertIn("runs-on: ubuntu-latest", workflow)
        self.assertNotIn("environment: model-release", workflow)
        self.assertNotIn("group: pacs-model-release-approved", workflow)
        self.assertFalse(
            any(
                line.lstrip().startswith("concurrency:")
                for line in workflow.splitlines()
            ),
            msg="planner must not use a shared concurrency group that drops pending ranges",
        )
        self.assertIn('git merge-base --is-ancestor "$PLANNED_HEAD" origin/master', workflow)

        action_references = [
            line.strip().removeprefix("uses: ").split(" #", maxsplit=1)[0]
            for line in workflow.splitlines()
            if line.strip().startswith("uses:")
        ]
        self.assertGreaterEqual(len(action_references), 1)
        for reference in action_references:
            revision = reference.rsplit("@", maxsplit=1)[-1]
            self.assertRegex(revision, r"^[0-9a-f]{40}$")

    def test_publish_workflow_keeps_manual_recovery_and_mapping_resolution(self):
        workflow = PUBLISH_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("workflow_dispatch:", workflow)
        self.assertIn("catalog_recovery_run_id:", workflow)
        self.assertIn("group: pacs-model-release-approved", workflow)
        self.assertIn("environment: model-release", workflow)
        self.assertIn("scripts/model_image_repository.py", workflow)
        self.assertIn("scripts/validate_catalog_recovery.py", workflow)
        self.assertNotIn("image_repository:", workflow)
        self.assertIn("github.ref == 'refs/heads/master'", workflow)
        self.assertIn("group: model-release-${{ inputs.model_directory }}", workflow)
        self.assertIn("--reuse-existing", workflow)
        self.assertIn("cancel-in-progress: false", workflow)

    def test_dockerfile_and_dependency_changes_select_the_model(self):
        self.bump("inference-models/Alpha", "1.0.1")
        self.head_files["inference-models/Alpha/Dockerfile"] = (
            "FROM python:3.12.2-slim\n"
        )
        self.head_files["inference-models/Alpha/requirements.txt"] = "torch==2.0.0\n"
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/Dockerfile", "M"),
                PLAN.ChangedPath("inference-models/Alpha/requirements.txt", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ]
        )
        self.assertEqual(
            ["inference-models/Alpha"],
            [model["modelDirectory"] for model in plan["models"]],
        )
        self.assertEqual("review_ready", plan["models"][0]["decision"])
        self.assertIn("inference-models/Alpha/Dockerfile", plan["models"][0]["changedInputs"])
        self.assertIn(
            "inference-models/Alpha/requirements.txt",
            plan["models"][0]["changedInputs"],
        )

    def test_candidate_prerelease_version_cannot_publish(self):
        payload = valid_manifest("1.0.1-rc.1")
        self.head_files["inference-models/Alpha/data/model_info.json"] = json.dumps(
            payload
        )
        self.head_files["inference-models/Alpha/logic.py"] = "print('candidate')\n"
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ]
        )
        self.assertEqual("blocked", plan["outcome"])
        self.assertEqual([], plan["publishMatrix"])
        self.assertIn(plan["models"][0]["decision"], {"blocked", "needs_version_bump"})

    def test_tracked_repo_paths_never_classify_as_unknown(self):
        tracked = subprocess.check_output(
            ["git", "-C", str(REPOSITORY_ROOT), "ls-files", "-z"],
            text=True,
        ).split("\0")
        unknown = [
            path
            for path in tracked
            if path and PLAN.classify_changed_path(path) == "unknown"
        ]
        self.assertEqual(
            [],
            unknown,
            msg="tracked paths must not classify as unknown: " + ", ".join(unknown[:20]),
        )

    def test_publish_matrix_uses_only_mapped_repository_and_pins_revision(self):
        self.bump("inference-models/Alpha", "1.0.1")
        first_head = HEAD_REVISION
        second_head = "e" * 40
        first = PLAN.build_release_plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ],
            base_revision=BASE_REVISION,
            head_revision=first_head,
            mapping=self.mapping,
            read_base=self.read_base,
            read_head=self.read_head,
            auto_publish_enabled=True,
            unit_tests_verified=True,
        )
        second = PLAN.build_release_plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
            ],
            base_revision=BASE_REVISION,
            head_revision=second_head,
            mapping=self.mapping,
            read_base=self.read_base,
            read_head=self.read_head,
            auto_publish_enabled=True,
            unit_tests_verified=True,
        )
        self.assertEqual(
            [
                {
                    "modelDirectory": "inference-models/Alpha",
                    "imageRepository": "heartwisehub/pacs-ai-alpha",
                    "version": "1.0.1",
                    "sourceRevision": first_head,
                }
            ],
            first["publishMatrix"],
        )
        # A later merge produces a new plan; it must not rewrite the earlier
        # plan object's pinned inputs.
        self.assertEqual(first_head, first["publishMatrix"][0]["sourceRevision"])
        self.assertEqual(second_head, second["publishMatrix"][0]["sourceRevision"])
        self.assertNotEqual(first["headRevision"], second["headRevision"])
        self.assertEqual(
            self.mapping["inference-models/Alpha"],
            first["publishMatrix"][0]["imageRepository"],
        )

    def test_multi_commit_range_aggregates_changed_models(self):
        # Paths as if collected across several commits in base...head.
        self.bump("inference-models/Alpha", "1.0.1")
        self.bump("inference-models/Beta", "2.0.1")
        plan = self.plan(
            [
                PLAN.ChangedPath("inference-models/Alpha/logic.py", "A"),
                PLAN.ChangedPath("docs/model-image-release.md", "M"),
                PLAN.ChangedPath("inference-models/Beta/requirements.txt", "M"),
                PLAN.ChangedPath("inference-models/Alpha/data/model_info.json", "M"),
                PLAN.ChangedPath("inference-models/Beta/data/model_info.json", "M"),
            ]
        )
        self.assertEqual(
            {"inference-models/Alpha", "inference-models/Beta"},
            {model["modelDirectory"] for model in plan["models"]},
        )
        self.assertEqual("review", plan["outcome"])

    def test_catalog_recovery_validates_saved_evidence_without_live_release(self):
        recovery_path = REPOSITORY_ROOT / "scripts" / "validate_catalog_recovery.py"
        spec = importlib.util.spec_from_file_location(
            "pacs_ai_validate_catalog_recovery_from_plan", recovery_path
        )
        self.assertIsNotNone(spec)
        self.assertIsNotNone(spec.loader)
        recovery = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(recovery)

        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            model_directory = root / "inference-models" / "Alpha"
            (model_directory / "data").mkdir(parents=True)
            (root / ".github").mkdir()
            mapping_path = root / ".github" / "model-image-repositories.json"
            mapping_path.write_text(
                json.dumps(
                    {
                        "schemaVersion": 1,
                        "repositories": {
                            "inference-models/Alpha": "heartwisehub/pacs-ai-alpha"
                        },
                    }
                ),
                encoding="utf-8",
            )
            (model_directory / "data" / "model_info.json").write_text(
                json.dumps(valid_manifest("1.0.1")), encoding="utf-8"
            )
            run_id = 424242
            run_attempt = 1
            digest = "sha256:" + "d" * 64
            evidence = {
                "status": "published",
                "automation": {
                    "repository": "HeartWise-AI/pacs-ai-backend",
                    "runId": str(run_id),
                    "runAttempt": str(run_attempt),
                },
                "model": {"id": "Example", "name": "Example", "version": "1.0.1"},
                "release": {
                    "channel": "RELEASE",
                    "baseVersion": "1.0.1",
                    "workflowRun": str(run_id),
                },
                "source": {
                    "repository": "HeartWise-AI/pacs-ai-backend",
                    "revision": HEAD_REVISION,
                },
                "weights": {
                    "repository": "heartwise/example",
                    "revision": MODEL_REVISION,
                    "path": "release/model.pt",
                    "sha256": WEIGHTS_SHA256,
                },
                "image": {
                    "reference": "heartwisehub/pacs-ai-alpha:1.0.1",
                    "immutableReference": f"heartwisehub/pacs-ai-alpha@{digest}",
                    "registryDigest": digest,
                },
            }
            evidence_path = root / "model-release-evidence.json"
            evidence_path.write_text(json.dumps(evidence), encoding="utf-8")
            run = {
                "id": run_id,
                "run_attempt": run_attempt,
                "repository": {"full_name": "HeartWise-AI/pacs-ai-backend"},
                "path": ".github/workflows/publish-model-image.yml",
                "event": "workflow_dispatch",
                "head_branch": "master",
                "head_sha": HEAD_REVISION,
                "status": "completed",
                "conclusion": "failure",
            }
            original_root = recovery.REPOSITORY_ROOT
            recovery.REPOSITORY_ROOT = root
            try:
                source_revision = recovery.validate_source_run(
                    run,
                    repository="HeartWise-AI/pacs-ai-backend",
                    run_id=run_id,
                    run_attempt=run_attempt,
                )
                recovery.validate_evidence(
                    evidence_path,
                    model_directory,
                    mapping_path=mapping_path,
                    repository="HeartWise-AI/pacs-ai-backend",
                    run_id=run_id,
                    run_attempt=run_attempt,
                    source_revision=source_revision,
                )
                # A pull_request source run must not be recoverable as a release.
                pr_run = dict(run)
                pr_run["event"] = "pull_request"
                with self.assertRaises(recovery.CatalogRecoveryValidationError):
                    recovery.validate_source_run(
                        pr_run,
                        repository="HeartWise-AI/pacs-ai-backend",
                        run_id=run_id,
                        run_attempt=run_attempt,
                    )
            finally:
                recovery.REPOSITORY_ROOT = original_root

    def test_unit_test_workflows_stay_on_separate_runner_group(self):
        reusable = UNIT_TESTS_WORKFLOW.read_text(encoding="utf-8")
        pr_entry = UNIT_TESTS_PR_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("group: pacs-backend-approved", reusable)
        self.assertIn("environment: pacs-backend-self-hosted", reusable)
        self.assertIn("pull_request:", pr_entry)
        self.assertNotIn("pacs-model-release-approved", reusable)
        self.assertNotIn("pacs-model-release-approved", pr_entry)
        self.assertNotIn("model-release", reusable)

    def test_render_summary_lists_review_and_blocks(self):
        self.head_files["inference-models/Alpha/logic.py"] = "x\n"
        plan = self.plan([PLAN.ChangedPath("inference-models/Alpha/logic.py", "M")])
        summary = PLAN.render_summary(plan)
        self.assertIn("Model release plan", summary)
        self.assertIn("needs_version_bump", summary)
        self.assertIn("inference-models/Alpha", summary)


class PlanGitHelpersTests(unittest.TestCase):
    def test_resolve_revision_rejects_all_zero_sha(self):
        with self.assertRaisesRegex(PLAN.PlanError, "absent"):
            PLAN.resolve_revision("0" * 40)

    def test_plan_from_git_refuses_non_ancestor_base(self):
        with mock.patch.object(PLAN, "resolve_revision", side_effect=lambda value, **_: value):
            with mock.patch.object(
                PLAN,
                "run_git",
                return_value=mock.Mock(returncode=1, stdout="", stderr=""),
            ):
                with self.assertRaisesRegex(PLAN.PlanError, "not an ancestor"):
                    PLAN.plan_from_git(BASE_REVISION, HEAD_REVISION)


class TempGitRepoPlanTests(unittest.TestCase):
    def _git(self, root: Path, *args: str) -> str:
        return subprocess.check_output(
            ["git", "-C", str(root), *args],
            text=True,
            stderr=subprocess.STDOUT,
        ).strip()

    def _write(self, root: Path, relative: str, content: str) -> None:
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")

    def _init_repo(self, root: Path) -> str:
        self._git(root, "init")
        self._git(root, "config", "user.email", "planner-test@example.com")
        self._git(root, "config", "user.name", "Planner Test")
        mapping = {
            "schemaVersion": 1,
            "repositories": {
                "inference-models/Alpha": "heartwisehub/pacs-ai-alpha",
                "inference-models/Beta": "heartwisehub/pacs-ai-beta",
            },
        }
        self._write(
            root,
            ".github/model-image-repositories.json",
            json.dumps(mapping, indent=2) + "\n",
        )
        for key, version in (
            ("inference-models/Alpha", "1.0.0"),
            ("inference-models/Beta", "2.0.0"),
        ):
            self._write(
                root,
                f"{key}/data/model_info.json",
                json.dumps(valid_manifest(version)) + "\n",
            )
            self._write(root, f"{key}/Dockerfile", "FROM python:3.12.1-slim\n")
            self._write(root, f"{key}/logic.py", "print('base')\n")
        self._git(root, "add", ".")
        self._git(root, "commit", "-m", "base")
        return self._git(root, "rev-parse", "HEAD")

    def test_plan_from_git_does_not_modify_worktree(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            base = self._init_repo(root)
            self._write(root, "inference-models/Alpha/logic.py", "print('changed')\n")
            self._write(
                root,
                "inference-models/Alpha/data/model_info.json",
                json.dumps(valid_manifest("1.0.1")) + "\n",
            )
            self._git(root, "add", ".")
            self._git(root, "commit", "-m", "bump alpha")
            head = self._git(root, "rev-parse", "HEAD")

            before_hashes = {
                path: hashlib.sha256(path.read_bytes()).hexdigest()
                for path in sorted(root.rglob("*"))
                if path.is_file() and ".git" not in path.parts
            }
            plan = PLAN.plan_from_git(
                base,
                head,
                repository_root=root,
                mapping_path=root / ".github" / "model-image-repositories.json",
            )
            after_hashes = {
                path: hashlib.sha256(path.read_bytes()).hexdigest()
                for path in sorted(root.rglob("*"))
                if path.is_file() and ".git" not in path.parts
            }
            self.assertEqual(before_hashes, after_hashes)
            self.assertEqual("1.0.1", plan["models"][0]["headVersion"])
            self.assertEqual(
                "1.0.1",
                json.loads(
                    (root / "inference-models/Alpha/data/model_info.json").read_text(
                        encoding="utf-8"
                    )
                )["version"],
            )

    def test_plan_from_git_multi_commit_range(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            base = self._init_repo(root)
            self._write(root, "inference-models/Alpha/logic.py", "print('a1')\n")
            self._write(
                root,
                "inference-models/Alpha/data/model_info.json",
                json.dumps(valid_manifest("1.0.1")) + "\n",
            )
            self._git(root, "add", ".")
            self._git(root, "commit", "-m", "alpha")
            self._write(root, "inference-models/Beta/logic.py", "print('b1')\n")
            self._write(
                root,
                "inference-models/Beta/data/model_info.json",
                json.dumps(valid_manifest("2.0.1")) + "\n",
            )
            self._git(root, "add", ".")
            self._git(root, "commit", "-m", "beta")
            head = self._git(root, "rev-parse", "HEAD")
            plan = PLAN.plan_from_git(
                base,
                head,
                repository_root=root,
                mapping_path=root / ".github" / "model-image-repositories.json",
            )
            self.assertEqual(
                {"inference-models/Alpha", "inference-models/Beta"},
                {model["modelDirectory"] for model in plan["models"]},
            )
            self.assertEqual("review", plan["outcome"])

    def test_plan_from_git_rename_and_delete(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            base = self._init_repo(root)
            self._git(
                root,
                "mv",
                "inference-models/Alpha",
                "inference-models/AlphaRenamed",
            )
            mapping = {
                "schemaVersion": 1,
                "repositories": {
                    "inference-models/AlphaRenamed": "heartwisehub/pacs-ai-alpha",
                    "inference-models/Beta": "heartwisehub/pacs-ai-beta",
                },
            }
            self._write(
                root,
                ".github/model-image-repositories.json",
                json.dumps(mapping, indent=2) + "\n",
            )
            self._write(
                root,
                "inference-models/AlphaRenamed/data/model_info.json",
                json.dumps(valid_manifest("1.0.1")) + "\n",
            )
            self._git(root, "rm", "-r", "inference-models/Beta")
            self._git(root, "add", "-A")
            self._git(root, "commit", "-m", "rename and delete")
            head = self._git(root, "rev-parse", "HEAD")
            plan = PLAN.plan_from_git(
                base,
                head,
                repository_root=root,
                mapping_path=root / ".github" / "model-image-repositories.json",
            )
            decisions = {
                model["modelDirectory"]: model["decision"] for model in plan["models"]
            }
            self.assertEqual("removed", decisions["inference-models/Alpha"])
            self.assertEqual("removed", decisions["inference-models/Beta"])
            self.assertEqual("review_ready", decisions["inference-models/AlphaRenamed"])

    def test_plan_from_git_type_change_selects_model(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            base = self._init_repo(root)
            target = root / "inference-models" / "Alpha" / "logic.py"
            target.unlink()
            target.symlink_to("Dockerfile")
            self._write(
                root,
                "inference-models/Alpha/data/model_info.json",
                json.dumps(valid_manifest("1.0.1")) + "\n",
            )
            self._git(root, "add", "-A")
            self._git(root, "commit", "-m", "type change")
            head = self._git(root, "rev-parse", "HEAD")
            changed = PLAN.list_changed_paths(base, head, repository_root=root)
            self.assertTrue(
                any(
                    item.status == "T" and item.path.endswith("logic.py")
                    for item in changed
                ),
                msg=f"expected type-change in {changed}",
            )
            plan = PLAN.plan_from_git(
                base,
                head,
                repository_root=root,
                mapping_path=root / ".github" / "model-image-repositories.json",
            )
            self.assertEqual(
                ["inference-models/Alpha"],
                [model["modelDirectory"] for model in plan["models"]],
            )
            self.assertEqual("review_ready", plan["models"][0]["decision"])

    def test_plan_from_git_nonexistent_base_sha_fails(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            head = self._init_repo(root)
            missing = "f" * 40
            with self.assertRaises(PLAN.PlanError):
                PLAN.resolve_revision(missing, repository_root=root)
            with self.assertRaises(PLAN.PlanError):
                PLAN.plan_from_git(
                    missing,
                    head,
                    repository_root=root,
                    mapping_path=root / ".github" / "model-image-repositories.json",
                )


if __name__ == "__main__":
    unittest.main()
