import argparse
import contextlib
import importlib.util
import io
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "release-model.py"
WORKFLOW_PATH = REPOSITORY_ROOT / ".github" / "workflows" / "publish-model-image.yml"
DEEPCORO_SYNTAX_PATH = REPOSITORY_ROOT / "inference-models" / "DeepCORO-SYNTAX"


def load_release_module():
    spec = importlib.util.spec_from_file_location("pacs_ai_release_model", SCRIPT_PATH)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {SCRIPT_PATH}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


RELEASE = load_release_module()
SOURCE_REVISION = "a" * 40
MODEL_REVISION = "b" * 40
WEIGHTS_SHA256 = "c" * 64


class ReleaseModelTests(unittest.TestCase):
    def setUp(self):
        self.temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp_dir.cleanup)
        self.root = Path(self.temp_dir.name)
        self.model_dir = self.root / "inference-models" / "Example"
        (self.model_dir / "data").mkdir(parents=True)
        self.repository_map = self.root / "model-image-repositories.json"
        self.repository_map.write_text(
            json.dumps(
                {
                    "schemaVersion": 1,
                    "repositories": {
                        "inference-models/Example": "heartwisehub/pacs-ai-example"
                    },
                }
            ),
            encoding="utf-8",
        )
        self.manifest = {
            "modelId": "Example",
            "modelName": "Example Model",
            "version": "1.2.3",
            "provenance": {
                "sourceRepository": "HeartWise-AI/pacs-ai-backend",
                "sourceRevision": None,
                "modelRepository": "heartwise/example-model",
                "modelRevision": MODEL_REVISION,
                "weightsPath": "release/models/model.pt",
                "weightsSha256": WEIGHTS_SHA256,
            },
        }
        self.write_manifest()

    def write_manifest(self):
        (self.model_dir / "data" / "model_info.json").write_text(
            json.dumps(self.manifest), encoding="utf-8"
        )

    def write_dockerfile(self, *, credential_arg=False, dockerignore=True):
        arguments = "\n".join(
            f"ARG {argument}" for argument in sorted(RELEASE.PROVENANCE_BUILD_ARGS)
        )
        credential = "\nARG HF_TOKEN" if credential_arg else ""
        (self.model_dir / "Dockerfile").write_text(
            f"FROM python:3.12-slim\n{arguments}{credential}\n"
            'ENV PACS_AI_SOURCE_REVISION="${PACS_AI_SOURCE_REVISION}"\n'
            'ENV PACS_AI_MODEL_VERSION="${PACS_AI_MODEL_VERSION}"\n'
            "COPY download_model.py .\n"
            "RUN --mount=type=secret,id=hf_token python download_model.py "
            '--repository "${PACS_AI_MODEL_REPOSITORY}" '
            '--revision "${PACS_AI_MODEL_REVISION}" '
            '--weights-path "${PACS_AI_WEIGHTS_PATH}" '
            '--weights-sha256 "${PACS_AI_WEIGHTS_SHA256}"\n',
            encoding="utf-8",
        )
        if dockerignore:
            (self.model_dir / ".dockerignore").write_text(
                "hf_token.txt\n**/hf_token.txt\n", encoding="utf-8"
            )

    def metadata(self):
        return RELEASE.load_release_metadata(self.model_dir, SOURCE_REVISION)

    def test_command_runner_allows_only_git_and_docker_without_a_shell(self):
        completed = subprocess.CompletedProcess(["git", "status"], 0, "", "")
        with mock.patch.object(RELEASE.subprocess, "run", return_value=completed) as run:
            RELEASE.run_command(("git", "status"))

        self.assertFalse(run.call_args.kwargs["shell"])

        for command in ((), ("curl", "https://example.invalid")):
            with (
                self.subTest(command=command),
                self.assertRaisesRegex(RELEASE.ReleaseError, "cannot execute"),
            ):
                RELEASE.run_command(command)

        self.assertEqual(1, run.call_count)

    def test_valid_manifest_becomes_build_args_labels_and_runtime_provenance(self):
        metadata = self.metadata()

        self.assertEqual("1.2.3", metadata.version)
        self.assertEqual(SOURCE_REVISION, metadata.source_revision)
        self.assertEqual(SOURCE_REVISION, metadata.provenance["sourceRevision"])
        self.assertEqual(SOURCE_REVISION, metadata.build_args["PACS_AI_SOURCE_REVISION"])
        self.assertEqual(
            MODEL_REVISION,
            metadata.labels["ai.heartwise.model.revision"],
        )

    def test_deepcoro_syntax_adopts_the_generic_release_contract(self):
        metadata = RELEASE.load_release_metadata(DEEPCORO_SYNTAX_PATH, SOURCE_REVISION)
        dockerfile, uses_secret = RELEASE.validate_dockerfile_contract(DEEPCORO_SYNTAX_PATH)

        self.assertEqual("DeepCORO-SYNTAX", metadata.model_name)
        self.assertEqual("6.2.0", metadata.version)
        self.assertEqual(DEEPCORO_SYNTAX_PATH / "Dockerfile", dockerfile)
        self.assertTrue(uses_secret)

    def test_deepcoro_syntax_states_the_figures_of_its_test_set(self):
        """Every figure of the test set in models/class_mapping.json, derived from the committed counts and sums over groups
        of studies. The report, the model facts and the README are tied to that block by the tests of the model."""
        mapping = json.loads((DEEPCORO_SYNTAX_PATH / "models" / "class_mapping.json").read_text(encoding="utf-8"))
        stated = mapping["syntax_category"]["screening_left_plus_right"]["testSet"]
        groups = json.loads((DEEPCORO_SYNTAX_PATH / "tests" / "fixtures" / "test_set_aggregate.json").read_text(encoding="utf-8"))["cohorts"]
        self.assertEqual({"cardiosyntax", "mhi"}, set(groups))
        self.assertEqual(set(groups), set(stated["cohorts"]))
        for cohort in groups:
            self.assert_figures(stated["cohorts"][cohort], [groups[cohort]], cohort)
        self.assert_figures(stated, list(groups.values()), "both cohorts")
        zero = stated["resultsUnderHalfAPoint"]
        for name in ("results", "referenceAbove0"):
            self.assertEqual(sum(group["resultsUnderHalfAPoint"][name] for group in groups.values()), zero[name])

    def assert_figures(self, stated, groups, where):
        references = ("reference0", "reference1To22", "reference23To32", "reference33OrMore")
        results = ("under23", "from23To32", "from33")

        def count(some_references, some_results):
            return sum(group["studiesByReferenceAndResult"][a][b] for group in groups for a in some_references for b in some_results)

        def close(total, among, figure, decimals, name, terms=1):
            # within half a unit of the last decimal, and the rounding (to 0.1) of each sum added
            self.assertAlmostEqual(total / among, figure, delta=0.5 * 10 ** -decimals + 0.051 * len(groups) * terms / among, msg=f"{where}: {name}")

        studies = count(references, results)
        self.assertEqual(studies, stated["studies"], where)
        for cut, sick, called in (("intermediate_or_higher", references[2:], results[1:]), ("high", references[3:], results[2:])):
            well, clear = (tuple(x for x in names if x not in some) for names, some in ((references, sick), (results, called)))
            self.assertEqual({
                "sensitivity": [count(sick, called), count(sick, results)], "specificity": [count(well, clear), count(well, results)],
                "npv": [count(well, clear), count(references, clear)], "ppv": [count(sick, called), count(references, called)],
            }, stated[cut], f"{where}: {cut}")
        self.assertEqual([count(references[2:], results[1:2]), count(references, results[1:2])],
                         stated["betweenTheCutoffs"]["reference23OrMore"], where)
        for scale, figures in (("modelSum", stated), ("shownScore", stated["shownScore"])):
            errors = [sum(group["sumOfErrorsByReference"][name][scale] for group in groups) for name in references]
            close(sum(group["sumOfAbsoluteErrors"][scale] for group in groups), studies, figures["mae"], 2, f"{scale} mae")
            close(sum(errors), studies, figures["bias"], 2, f"{scale} bias", len(references))
            if "biasByReference" in figures:
                for name, error in zip(references, errors):
                    close(error, count((name,), results), figures["biasByReference"][name], 1, f"{scale} {name}")
        for name in results:
            close(sum(group["sumOfErrorsByResult"][name]["shownScore"] for group in groups), count(references, (name,)),
                  stated["shownScore"]["biasByResult"][name], 1, f"shown {name}")

    def test_every_provenance_aware_model_adopts_the_release_contract(self):
        provenance_models = []
        for manifest_path in sorted(
            (REPOSITORY_ROOT / "inference-models").glob("**/data/model_info.json")
        ):
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            if "provenance" not in manifest:
                continue
            model_dir = manifest_path.parent.parent
            provenance_models.append(model_dir)
            with self.subTest(model=str(model_dir.relative_to(REPOSITORY_ROOT))):
                self.assertIsNone(manifest["provenance"]["sourceRevision"])
                RELEASE.load_release_metadata(model_dir, SOURCE_REVISION)
                RELEASE.validate_dockerfile_contract(model_dir)

        self.assertGreaterEqual(len(provenance_models), 1)

    def test_dirty_worktree_is_rejected_before_source_stamping(self):
        with (
            mock.patch.object(
                RELEASE, "git_output", return_value=" M inference-models/Example/logic.py"
            ),
            self.assertRaisesRegex(RELEASE.ReleaseError, "dirty Git worktree"),
        ):
            RELEASE.require_clean_worktree()

    def test_publish_source_must_be_reachable_from_main(self):
        failed = subprocess.CompletedProcess(["git", "merge-base"], 1, "", "not an ancestor")
        with (
            mock.patch.object(RELEASE, "run_command", return_value=failed),
            self.assertRaisesRegex(RELEASE.ReleaseError, "origin/master"),
        ):
            RELEASE.require_merged_source(SOURCE_REVISION)

    def test_source_repository_is_resolved_from_supported_github_remotes(self):
        for remote in (
            "https://github.com/HeartWise-AI/pacs-ai-backend.git",
            "ssh://git@github.com/HeartWise-AI/pacs-ai-backend.git",
            "git@github.com:HeartWise-AI/pacs-ai-backend.git",
        ):
            with (
                self.subTest(remote=remote),
                mock.patch.object(RELEASE, "git_output", return_value=remote),
            ):
                self.assertEqual(
                    "HeartWise-AI/pacs-ai-backend",
                    RELEASE.resolve_source_repository(),
                )

    def test_legacy_partial_and_unknown_provenance_are_rejected(self):
        cases = {
            "legacy": None,
            "partial": {"sourceRepository": "HeartWise-AI/pacs-ai-backend"},
            "unknown": {**self.manifest["provenance"], "branch": "main"},
        }
        for name, provenance in cases.items():
            with self.subTest(name=name):
                self.manifest["provenance"] = provenance
                self.write_manifest()
                with self.assertRaises(RELEASE.ReleaseError):
                    self.metadata()

    def test_same_outputs_block_is_kept_and_a_stale_or_malformed_one_is_refused(self):
        block = {"version": "1.2.0", "checkedFor": "1.2.3"}
        self.assertNotIn("sameOutputsAs", self.metadata().provenance)
        self.manifest["provenance"]["sameOutputsAs"] = block
        self.write_manifest()
        self.assertEqual(block, self.metadata().provenance["sameOutputsAs"])
        candidate = RELEASE.prepare_release_metadata(
            self.metadata(), channel="candidate", source_branch="b", pull_request=1, workflow_run="1")
        self.assertEqual(block, candidate.provenance["sameOutputsAs"])

        for wrong, message in (
            ({"version": "1.2.0", "checkedFor": "1.2.2"}, "checkedFor is 1.2.2, but this release is 1.2.3"),
            ({"version": "1.2.3", "checkedFor": "1.2.3"}, "earlier release"),
            ({"version": "1.10.0", "checkedFor": "1.2.3"}, "not earlier"),
            ({"version": "latest", "checkedFor": "1.2.3"}, "must be"),
            ({"version": "1.2.0"}, "must be"),
            ({**block, "by": "me"}, "must be"),
            (None, "must be"),
        ):
            with self.subTest(wrong):
                self.manifest["provenance"]["sameOutputsAs"] = wrong
                self.write_manifest()
                with self.assertRaisesRegex(RELEASE.ReleaseError, message):
                    self.metadata()

    def test_release_with_different_outputs_is_never_published(self):
        self.manifest["provenance"]["sameOutputsAs"] = {"version": "1.2.0", "checkedFor": "1.2.3"}
        self.write_manifest()
        self.write_dockerfile()
        token_file = self.root / "hf_token"
        token_file.write_text("x", encoding="utf-8")
        args = argparse.Namespace(
            model_dir=str(self.model_dir), channel="release", publish=True, publish_latest=False,
            reuse_existing=False, image_repository=None, repository_map=str(self.repository_map),
            allowed_namespace="heartwisehub", hf_token_file=str(token_file),
            evidence=str(self.root / "evidence.json"), runtime_timeout_seconds=1, workflow_run="1")
        metadata = RELEASE.prepare_release_metadata(
            self.metadata(), channel="release", source_branch=None, pull_request=None, workflow_run="1")
        for existing in (False, True):
            args.reuse_existing = existing
            with (
                self.subTest(existing=existing),
                mock.patch.multiple(
                    RELEASE, REPOSITORY_ROOT=self.root, require_clean_worktree=mock.DEFAULT,
                    require_merged_source=mock.DEFAULT, build_image=mock.DEFAULT, verify_packaged_weights=mock.DEFAULT,
                    verify_runtime_image=mock.DEFAULT, publish_image=mock.DEFAULT,
                    resolve_source_revision=lambda: SOURCE_REVISION,
                    resolve_source_repository=lambda: "HeartWise-AI/pacs-ai-backend",
                    remote_version_exists=lambda _image: existing,
                    pull_existing_image=lambda *_args: ("sha256:" + "d" * 64, metadata.labels, "sha256:" + "e" * 64),
                    inspect_image=lambda _image: ("sha256:" + "d" * 64, metadata.labels, []),
                ) as mocks,
                mock.patch.object(RELEASE.same_outputs, "verify",
                                  side_effect=RELEASE.same_outputs.SameOutputsError("predictions differ")) as verify,
            ):
                with self.assertRaisesRegex(RELEASE.ReleaseError, "predictions differ"):
                    RELEASE.release(args)
                self.assertEqual("heartwisehub/pacs-ai-example:1.2.3", verify.call_args.args[1])
                mocks["publish_image"].assert_not_called()
                self.assertFalse(Path(args.evidence).exists())

                verify.side_effect, verify.return_value = None, "equal"
                mocks["publish_image"].return_value = ("sha256:" + "e" * 64, [])
                evidence = RELEASE.release(args)
                self.assertEqual(metadata.same_outputs_as, evidence["sameOutputsAs"])
                self.assertEqual("equal", evidence["sameOutputsCheck"])
                Path(args.evidence).unlink()

    def test_release_without_the_block_compares_nothing(self):
        with mock.patch.object(RELEASE.same_outputs, "verify") as verify:
            self.assertIsNone(RELEASE.verify_same_outputs(self.model_dir, "image", "repository", self.metadata()))
        verify.assert_not_called()

    def test_a_deprecated_model_is_not_released_unless_forced(self):
        self.write_manifest()
        self.assertIsNone(RELEASE.refuse_deprecated_model(self.model_dir))
        self.manifest["deprecated"] = {"since": "2026-12-29", "replacedBy": "Other", "reason": "Replaced."}
        self.write_manifest()
        with self.assertRaisesRegex(RELEASE.ReleaseError, "deprecated since 2026-12-29, replaced by Other.*--allow-deprecated"):
            RELEASE.refuse_deprecated_model(self.model_dir)
        self.assertIn("released anyway", RELEASE.refuse_deprecated_model(self.model_dir, allow_deprecated=True))
        self.metadata()  # verification still reads the manifest of a deprecated model
        # release() refuses before it touches git or docker, and the flag exists.
        arguments = RELEASE.parse_args([str(self.model_dir)])
        self.assertFalse(arguments.allow_deprecated)
        self.assertTrue(RELEASE.parse_args([str(self.model_dir), "--allow-deprecated"]).allow_deprecated)
        with mock.patch.object(RELEASE, "REPOSITORY_ROOT", self.root), \
                mock.patch.object(RELEASE, "require_clean_worktree") as clean, \
                mock.patch.object(RELEASE, "run_command") as run:
            with self.assertRaisesRegex(RELEASE.ReleaseError, "deprecated"):
                RELEASE.release(arguments)
        clean.assert_not_called()
        run.assert_not_called()

    def test_a_null_or_malformed_deprecation_is_never_a_current_model(self):
        """Not without the flag, and not with it: forcing a release does not publish a malformed entry."""
        good = {"since": "2026-12-29", "replacedBy": "Other", "reason": "Replaced."}
        for entry in (None, True, False, "yes", [], {}, {**good, "since": None}, {**good, "since": "2026-02-30"},
                      {**good, "replacedBy": ""}, {**good, "replacedBy": "Example"}, {**good, "replacedBy": "Example Model"},
                      {**good, "reason": 3}, {**good, "extra": 1}):
            for allow in (False, True):
                with self.subTest(entry=entry, allow=allow):
                    self.manifest["deprecated"] = entry
                    self.write_manifest()
                    with self.assertRaises(RELEASE.ReleaseError) as raised:
                        RELEASE.refuse_deprecated_model(self.model_dir, allow_deprecated=allow)
                    self.assertNotIn("released anyway", str(raised.exception))
                    self.assertNotIn("--allow-deprecated", str(raised.exception))
        del self.manifest["deprecated"]
        self.manifest["Deprecated"] = good
        self.write_manifest()
        for allow in (False, True):
            with self.assertRaisesRegex(RELEASE.ReleaseError, "not a manifest key"):
                RELEASE.refuse_deprecated_model(self.model_dir, allow_deprecated=allow)
        del self.manifest["Deprecated"]
        self.manifest["deprecated"] = None
        self.write_manifest()
        arguments = RELEASE.parse_args([str(self.model_dir), "--allow-deprecated"])
        with mock.patch.object(RELEASE, "REPOSITORY_ROOT", self.root), \
                mock.patch.object(RELEASE, "require_clean_worktree") as clean, \
                mock.patch.object(RELEASE, "run_command") as run:
            with self.assertRaisesRegex(RELEASE.ReleaseError, "leave it out"):
                RELEASE.release(arguments)
        clean.assert_not_called()
        run.assert_not_called()

    def test_cardiosyntax_and_deepcoro_clip_generic_are_deprecated_and_their_neighbours_are_not(self):
        models = RELEASE.REPOSITORY_ROOT / "inference-models"
        for folder, new in (("cardio_syntax", "DeepCORO-SYNTAX"), ("generic", "DeepCORO-JEPA")):
            with self.assertRaisesRegex(RELEASE.ReleaseError, f"is deprecated since 2026-12-30, replaced by {new}"):
                RELEASE.refuse_deprecated_model(models / "DeepCoro_CLIP" / folder)
        for current in ("DeepCORO-SYNTAX", "DeepCORO-JEPA", "CathEF-CLIP", "DeepRV-CLIP"):
            self.assertIsNone(RELEASE.refuse_deprecated_model(models / current))

    def test_the_legacy_cathef_is_deprecated_and_cathef_clip_is_not(self):
        models = RELEASE.REPOSITORY_ROOT / "inference-models"
        with self.assertRaisesRegex(RELEASE.ReleaseError, "CathEF is deprecated since 2026-12-29, replaced by CathEF-CLIP"):
            RELEASE.refuse_deprecated_model(models / "CATH-EF")
        self.assertIsNone(RELEASE.refuse_deprecated_model(models / "CathEF-CLIP"))

    def test_local_only_manifest_is_refused_before_release(self):
        self.manifest["releaseChannel"] = "local"
        self.write_manifest()
        with self.assertRaisesRegex(RELEASE.ReleaseError, "Local-only model"):
            self.metadata()

    def test_mutable_revisions_invalid_hashes_and_unsafe_paths_are_rejected(self):
        cases = {
            "mutable model revision": {"modelRevision": "main"},
            "uppercase hash": {"weightsSha256": "C" * 64},
            "parent path": {"weightsPath": "release/../model.pt"},
            "stale source": {"sourceRevision": "d" * 40},
        }
        original = dict(self.manifest["provenance"])
        for name, overrides in cases.items():
            with self.subTest(name=name):
                self.manifest["provenance"] = {**original, **overrides}
                self.write_manifest()
                with self.assertRaises(RELEASE.ReleaseError):
                    self.metadata()

    def test_semantic_version_is_required(self):
        self.manifest["version"] = "latest"
        self.write_manifest()

        with self.assertRaisesRegex(RELEASE.ReleaseError, "semantic version"):
            self.metadata()

    def test_semver_build_metadata_is_rejected_before_forming_the_docker_tag(self):
        self.manifest["version"] = "1.2.3+cuda"
        self.write_manifest()

        with self.assertRaisesRegex(RELEASE.ReleaseError, "build metadata"):
            self.metadata()

        self.manifest["version"] = "1.2.3-rc.1"
        self.write_manifest()
        self.assertEqual("1.2.3-rc.1", self.metadata().version)

    def test_candidate_identity_is_derived_from_manifest_pr_and_source_commit(self):
        metadata = RELEASE.prepare_release_metadata(
            self.metadata(),
            channel="candidate",
            source_branch="issue-365-transactional-model-upgrades",
            pull_request=366,
            workflow_run="123456",
        )

        self.assertEqual("1.2.3-rc.366.aaaaaaaaaaaa", metadata.version)
        self.assertEqual("1.2.3", metadata.base_version)
        self.assertEqual("candidate", metadata.channel)
        self.assertEqual(
            "issue-365-transactional-model-upgrades",
            metadata.labels["ai.heartwise.source.branch"],
        )
        self.assertEqual("366", metadata.labels["ai.heartwise.source.pull-request"])

    def test_candidate_identity_requires_stable_manifest_and_complete_context(self):
        cases = (
            {"source_branch": None, "pull_request": 366, "workflow_run": "123"},
            {"source_branch": "feature/test", "pull_request": 0, "workflow_run": "123"},
            {"source_branch": "../unsafe", "pull_request": 366, "workflow_run": "123"},
            {"source_branch": "feature/test", "pull_request": 366, "workflow_run": None},
        )
        for context in cases:
            with self.subTest(context=context), self.assertRaises(RELEASE.ReleaseError):
                RELEASE.prepare_release_metadata(
                    self.metadata(),
                    channel="candidate",
                    **context,
                )

        self.manifest["version"] = "1.2.3-rc.1"
        self.write_manifest()
        with self.assertRaisesRegex(RELEASE.ReleaseError, "intended stable version"):
            RELEASE.prepare_release_metadata(
                self.metadata(),
                channel="candidate",
                source_branch="feature/test",
                pull_request=366,
                workflow_run="123",
            )

    def test_image_repository_is_restricted_and_cannot_include_a_tag(self):
        RELEASE.validate_image_repository("heartwisehub/pacs-ai-example", "heartwisehub")
        for repository in (
            "other/pacs-ai-example",
            "heartwisehub/PACS-AI-example",
            "heartwisehub/pacs-ai-example:1.0.0",
            "heartwisehub/pacs-ai-example@sha256:abc",
        ):
            with self.subTest(repository=repository), self.assertRaises(RELEASE.ReleaseError):
                RELEASE.validate_image_repository(repository, "heartwisehub")

    def test_dockerfile_requires_build_args_secret_mount_and_token_ignore(self):
        self.write_dockerfile()
        dockerfile, uses_secret = RELEASE.validate_dockerfile_contract(self.model_dir)
        self.assertEqual(self.model_dir / "Dockerfile", dockerfile)
        self.assertTrue(uses_secret)

        (self.model_dir / ".dockerignore").unlink()
        with self.assertRaisesRegex(RELEASE.ReleaseError, "dockerignore"):
            RELEASE.validate_dockerfile_contract(self.model_dir)

    def test_dockerfile_rejects_credentials_in_arg_or_env(self):
        self.write_dockerfile(credential_arg=True)

        with self.assertRaisesRegex(RELEASE.ReleaseError, "BuildKit secret"):
            RELEASE.validate_dockerfile_contract(self.model_dir)

    def test_dockerfile_must_feed_release_metadata_to_the_downloader(self):
        self.write_dockerfile()
        dockerfile = self.model_dir / "Dockerfile"
        dockerfile.write_text(
            dockerfile.read_text(encoding="utf-8").replace(
                '--revision "${PACS_AI_MODEL_REVISION}"', "--revision main"
            ),
            encoding="utf-8",
        )

        with self.assertRaisesRegex(RELEASE.ReleaseError, "--revision"):
            RELEASE.validate_dockerfile_contract(self.model_dir)

    def test_build_passes_identifiers_and_secret_file_without_reading_token(self):
        self.write_dockerfile()
        token_file = self.root / "hf_token.txt"
        token_file.write_text("super-secret-token", encoding="utf-8")
        commands = []

        def capture(command, **_kwargs):
            commands.append(list(command))
            return subprocess.CompletedProcess(command, 0, "", "")

        with mock.patch.object(RELEASE, "run_command", side_effect=capture):
            RELEASE.build_image(
                self.model_dir,
                self.model_dir / "Dockerfile",
                "heartwisehub/pacs-ai-example:1.2.3",
                self.metadata(),
                token_file,
            )

        flattened = json.dumps(commands)
        self.assertIn(f"id=hf_token,src={token_file}", flattened)
        self.assertIn(f"PACS_AI_MODEL_REVISION={MODEL_REVISION}", flattened)
        self.assertNotIn("super-secret-token", flattened)
        self.assertNotIn(":latest", flattened)

    def test_build_retries_once_without_cache_after_clearing_the_build_cache(self):
        self.write_dockerfile()
        commands = []

        def flaky(command, **kwargs):
            commands.append(list(command))
            if list(command[:2]) == ["docker", "build"] and "--no-cache" not in command:
                raise RELEASE.ReleaseError("Command failed with exit code 1")
            return subprocess.CompletedProcess(command, 0, "", "")

        with mock.patch.object(RELEASE, "run_command", side_effect=flaky):
            RELEASE.build_image(
                self.model_dir,
                self.model_dir / "Dockerfile",
                "heartwisehub/pacs-ai-example:1.2.3",
                self.metadata(),
                None,
            )

        self.assertEqual(commands[1], ["docker", "builder", "prune", "--all", "--force"])
        self.assertEqual(commands[2][:3], ["docker", "build", "--no-cache"])
        self.assertEqual(len(commands), 3)

    def test_build_failure_after_retry_is_reported(self):
        self.write_dockerfile()

        def failing(command, **kwargs):
            if list(command[:2]) == ["docker", "build"]:
                raise RELEASE.ReleaseError("Command failed with exit code 1")
            return subprocess.CompletedProcess(command, 0, "", "")

        with mock.patch.object(RELEASE, "run_command", side_effect=failing):
            with self.assertRaises(RELEASE.ReleaseError):
                RELEASE.build_image(
                    self.model_dir,
                    self.model_dir / "Dockerfile",
                    "heartwisehub/pacs-ai-example:1.2.3",
                    self.metadata(),
                    None,
                )

    def test_label_and_runtime_mismatches_are_rejected(self):
        metadata = self.metadata()
        RELEASE.verify_image_labels(metadata.labels, metadata)
        RELEASE.verify_runtime_payload(
            {
                "modelId": metadata.model_id,
                "modelName": metadata.model_name,
                "version": metadata.version,
                "provenance": metadata.provenance,
            },
            metadata,
        )

        with self.assertRaisesRegex(RELEASE.ReleaseError, "label verification"):
            RELEASE.verify_image_labels({}, metadata)
        with self.assertRaisesRegex(RELEASE.ReleaseError, "Runtime modelName"):
            RELEASE.verify_runtime_payload(
                {
                    "modelId": metadata.model_id,
                    "modelName": "Other",
                    "version": metadata.version,
                    "provenance": metadata.provenance,
                },
                metadata,
            )
        with self.assertRaisesRegex(RELEASE.ReleaseError, "Runtime provenance"):
            RELEASE.verify_runtime_payload(
                {
                    "modelId": metadata.model_id,
                    "modelName": metadata.model_name,
                    "version": metadata.version,
                    "provenance": {**metadata.provenance, "weightsSha256": "d" * 64},
                },
                metadata,
            )

    def test_packaged_weight_verification_uses_declared_identity_without_a_token(self):
        commands = []

        def capture(command, **_kwargs):
            commands.append(list(command))
            return subprocess.CompletedProcess(command, 0, "", "")

        with mock.patch.object(RELEASE, "run_command", side_effect=capture):
            RELEASE.verify_packaged_weights("heartwisehub/pacs-ai-example:1.2.3", self.metadata())

        command = commands[0]
        self.assertIn("--verify-only", command)
        self.assertIn(MODEL_REVISION, command)
        self.assertIn(WEIGHTS_SHA256, command)
        self.assertNotIn("--token", command)
        self.assertNotIn("--token-file", command)

    def test_runtime_verification_retries_an_early_connection_reset(self):
        metadata = self.metadata()
        payload = {
            "modelId": metadata.model_id,
            "modelName": metadata.model_name,
            "version": metadata.version,
            "provenance": metadata.provenance,
        }

        def docker_command(command, **_kwargs):
            stdout = "127.0.0.1:49152\n" if command[1] == "port" else ""
            return subprocess.CompletedProcess(command, 0, stdout, "")

        with (
            mock.patch.object(RELEASE, "run_command", side_effect=docker_command),
            mock.patch.object(
                RELEASE,
                "fetch_runtime_model_info",
                side_effect=[ConnectionResetError("starting"), payload],
            ) as fetch,
            mock.patch.object(RELEASE.time, "sleep"),
        ):
            RELEASE.verify_runtime_image(
                "heartwisehub/pacs-ai-example:1.2.3",
                metadata,
                timeout_seconds=10,
            )

        self.assertEqual(2, fetch.call_count)

    def test_registry_digest_is_resolved_from_push_or_inspection(self):
        digest = "sha256:" + "d" * 64
        self.assertEqual(
            digest,
            RELEASE.resolve_pushed_digest(
                "heartwisehub/pacs-ai-example",
                f"latest: digest: {digest} size: 1234",
                [],
            ),
        )
        self.assertEqual(
            digest,
            RELEASE.resolve_pushed_digest(
                "heartwisehub/pacs-ai-example",
                "push complete",
                [f"heartwisehub/pacs-ai-example@{digest}"],
            ),
        )

    def test_release_evidence_contains_immutable_identity_and_no_credentials(self):
        digest = "sha256:" + "d" * 64
        evidence = RELEASE.build_evidence(
            metadata=self.metadata(),
            image="heartwisehub/pacs-ai-example:1.2.3",
            image_id="sha256:" + "e" * 64,
            digest=digest,
            aliases=[],
        )

        self.assertEqual("published", evidence["status"])
        self.assertEqual(digest, evidence["image"]["registryDigest"])
        self.assertEqual(
            f"heartwisehub/pacs-ai-example@{digest}",
            evidence["image"]["immutableReference"],
        )
        serialized = json.dumps(evidence).lower()
        self.assertNotIn("token", serialized)
        self.assertNotIn("password", serialized)

    def test_publish_refuses_an_existing_version_before_build(self):
        self.write_dockerfile()
        token_file = self.root / "hf_token.txt"
        token_file.write_text("secret", encoding="utf-8")
        args = argparse.Namespace(
            model_dir=str(self.model_dir),
            repository_map=str(self.repository_map),
            image_repository="heartwisehub/pacs-ai-example",
            allowed_namespace="heartwisehub",
            hf_token_file=str(token_file),
            publish=True,
            publish_latest=False,
            evidence=str(self.root / "evidence.json"),
            runtime_timeout_seconds=1,
        )

        with (
            mock.patch.object(RELEASE, "REPOSITORY_ROOT", self.root),
            mock.patch.object(RELEASE, "require_clean_worktree"),
            mock.patch.object(RELEASE, "resolve_source_revision", return_value=SOURCE_REVISION),
            mock.patch.object(RELEASE, "require_merged_source"),
            mock.patch.object(RELEASE, "remote_version_exists", return_value=True),
            mock.patch.object(RELEASE, "build_image") as build,
            self.assertRaisesRegex(RELEASE.ReleaseError, "Refusing to overwrite"),
        ):
            RELEASE.release(args)
        build.assert_not_called()

    def test_release_rejects_repository_that_disagrees_with_mapping(self):
        args = argparse.Namespace(
            model_dir=str(self.model_dir),
            repository_map=str(self.repository_map),
            image_repository="heartwisehub/wrong-repository",
            allowed_namespace="heartwisehub",
            hf_token_file=None,
            publish=False,
            publish_latest=False,
            evidence=str(self.root / "evidence.json"),
            runtime_timeout_seconds=1,
        )

        with (
            mock.patch.object(RELEASE, "REPOSITORY_ROOT", self.root),
            mock.patch.object(RELEASE, "require_clean_worktree"),
            mock.patch.object(RELEASE, "resolve_source_revision", return_value=SOURCE_REVISION),
            mock.patch.object(
                RELEASE, "resolve_source_repository", return_value="HeartWise-AI/pacs-ai-backend"
            ),
            self.assertRaisesRegex(RELEASE.ReleaseError, "approved model repository mapping"),
        ):
            RELEASE.release(args)

    def test_publish_can_verify_and_reuse_an_identical_existing_version(self):
        self.write_dockerfile()
        token_file = self.root / "hf_token.txt"
        token_file.write_text("secret", encoding="utf-8")
        evidence_path = self.root / "evidence.json"
        args = argparse.Namespace(
            model_dir=str(self.model_dir),
            repository_map=str(self.repository_map),
            channel="candidate",
            source_branch="feature/model",
            pull_request=42,
            workflow_run="123456",
            reuse_existing=True,
            image_repository="heartwisehub/pacs-ai-example",
            allowed_namespace="heartwisehub",
            hf_token_file=str(token_file),
            publish=True,
            publish_latest=False,
            evidence=str(evidence_path),
            runtime_timeout_seconds=1,
        )
        candidate = RELEASE.prepare_release_metadata(
            self.metadata(),
            channel="candidate",
            source_branch="feature/model",
            pull_request=42,
            workflow_run="123456",
        )
        digest = "sha256:" + "d" * 64
        image_id = "sha256:" + "e" * 64

        with (
            mock.patch.object(RELEASE, "REPOSITORY_ROOT", self.root),
            mock.patch.object(RELEASE, "require_clean_worktree"),
            mock.patch.object(RELEASE, "resolve_source_revision", return_value=SOURCE_REVISION),
            mock.patch.object(
                RELEASE, "resolve_source_repository", return_value="HeartWise-AI/pacs-ai-backend"
            ),
            mock.patch.object(RELEASE, "require_merged_source") as require_merged,
            mock.patch.object(RELEASE, "remote_version_exists", return_value=True),
            mock.patch.object(
                RELEASE,
                "pull_existing_image",
                return_value=(image_id, candidate.labels, digest),
            ),
            mock.patch.object(RELEASE, "build_image") as build,
            mock.patch.object(RELEASE, "verify_packaged_weights"),
            mock.patch.object(RELEASE, "verify_runtime_image"),
        ):
            evidence = RELEASE.release(args)

        require_merged.assert_not_called()
        build.assert_not_called()
        self.assertTrue(evidence["release"]["reusedExisting"])
        self.assertEqual("CANDIDATE", evidence["release"]["channel"])
        self.assertEqual("1.2.3-rc.42.aaaaaaaaaaaa", evidence["model"]["version"])
        self.assertEqual(digest, evidence["image"]["registryDigest"])

    def test_release_verifies_runtime_before_publishing_and_writes_digest_evidence(self):
        self.write_dockerfile()
        token_file = self.root / "hf_token.txt"
        token_file.write_text("secret", encoding="utf-8")
        evidence_path = self.root / "evidence.json"
        args = argparse.Namespace(
            model_dir=str(self.model_dir),
            repository_map=str(self.repository_map),
            image_repository="heartwisehub/pacs-ai-example",
            allowed_namespace="heartwisehub",
            hf_token_file=str(token_file),
            publish=True,
            publish_latest=False,
            evidence=str(evidence_path),
            runtime_timeout_seconds=1,
        )
        digest = "sha256:" + "d" * 64
        image_id = "sha256:" + "e" * 64
        events = []

        with (
            mock.patch.object(RELEASE, "REPOSITORY_ROOT", self.root),
            mock.patch.object(RELEASE, "require_clean_worktree"),
            mock.patch.object(RELEASE, "resolve_source_revision", return_value=SOURCE_REVISION),
            mock.patch.object(
                RELEASE, "resolve_source_repository", return_value="HeartWise-AI/pacs-ai-backend"
            ),
            mock.patch.object(RELEASE, "require_merged_source"),
            mock.patch.object(RELEASE, "remote_version_exists", return_value=False),
            mock.patch.object(
                RELEASE,
                "build_image",
                side_effect=lambda *_args: events.append("build"),
            ),
            mock.patch.object(
                RELEASE,
                "inspect_image",
                return_value=(image_id, self.metadata().labels, []),
            ),
            mock.patch.object(
                RELEASE,
                "verify_packaged_weights",
                side_effect=lambda *_args: events.append("weights"),
            ),
            mock.patch.object(
                RELEASE,
                "verify_runtime_image",
                side_effect=lambda *_args: events.append("runtime"),
            ),
            mock.patch.object(
                RELEASE,
                "publish_image",
                side_effect=lambda *_args: (events.append("publish") or (digest, [])),
            ),
        ):
            evidence = RELEASE.release(args)

        self.assertEqual(["build", "weights", "runtime", "publish"], events)
        self.assertEqual(digest, evidence["image"]["registryDigest"])
        self.assertEqual(evidence, json.loads(evidence_path.read_text(encoding="utf-8")))

    def test_publish_latest_requires_an_explicit_publish(self):
        with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
            RELEASE.parse_args(
                [
                    str(self.model_dir),
                    "--image-repository",
                    "heartwisehub/pacs-ai-example",
                    "--publish-latest",
                ]
            )

    def test_release_workflow_uses_protected_self_hosted_credentials(self):
        workflow = WORKFLOW_PATH.read_text(encoding="utf-8")

        self.assertIn("workflow_dispatch:", workflow)
        self.assertIn("catalog_recovery_run_id:", workflow)
        # A deprecated model is refused before the registry login, on the recovery path too, and nothing forces it.
        self.assertNotIn("allow-deprecated", workflow)
        guard = 'python3 scripts/model_deprecation.py "$MODEL_DIRECTORY" --refuse-deprecated'
        self.assertEqual(1, workflow.count(guard))
        self.assertNotIn('"deprecated" in manifest', workflow)  # no second implementation of the check
        for later in ("docker login", "Validate existing release evidence", "Validate catalog credentials"):
            self.assertLess(workflow.index(guard), workflow.index(later), later)
        self.assertIn("catalog_recovery_run_attempt:", workflow)
        self.assertIn("actions: read", workflow)
        self.assertIn("group: pacs-model-release-approved", workflow)
        self.assertIn(
            "labels: [self-hosted, linux, x64, sd4health, pacs-ai-release]",
            workflow,
        )
        self.assertIn("environment: model-release", workflow)
        self.assertIn("github.ref == 'refs/heads/master'", workflow)
        self.assertIn("/etc/pacs-ai-release/secrets/hf_token", workflow)
        self.assertIn("/etc/pacs-ai-release/secrets/firebase_superuser_key", workflow)
        self.assertIn("vars.PACS_AI_CATALOG_API_URL", workflow)
        self.assertIn("--password-stdin", workflow)
        self.assertIn("scripts/release-model.py", workflow)
        self.assertIn("scripts/model_image_repository.py", workflow)
        self.assertIn('releaseChannel") == "local"', workflow)
        self.assertIn("scripts/register-model-release.py", workflow)
        self.assertIn("scripts/validate_catalog_recovery.py", workflow)
        self.assertIn("actions/download-artifact@d3f86a106a0bac45b974a628896c90dbdf5c8093", workflow)
        self.assertIn("--channel release", workflow)
        self.assertIn("--repository-map .github/model-image-repositories.json", workflow)
        self.assertIn("--publish", workflow)
        self.assertIn("--reuse-existing", workflow)
        self.assertNotIn("image_repository:", workflow)
        self.assertNotIn("secrets.HF_TOKEN", workflow)
        self.assertNotIn("secrets.DOCKER", workflow)

        action_references = [
            line.strip().removeprefix("uses: ").split(" #", maxsplit=1)[0]
            for line in workflow.splitlines()
            if line.strip().startswith("uses:")
        ]
        self.assertGreaterEqual(len(action_references), 2)
        for reference in action_references:
            revision = reference.rsplit("@", maxsplit=1)[-1]
            self.assertRegex(revision, r"^[0-9a-f]{40}$")


if __name__ == "__main__":
    unittest.main()
