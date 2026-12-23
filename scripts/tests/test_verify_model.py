import base64
import contextlib
import importlib.util
import json
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest import mock


REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "verify-model.py"


def load_module():
    spec = importlib.util.spec_from_file_location("pacs_ai_verify_model", SCRIPT_PATH)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {SCRIPT_PATH}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


VERIFY = load_module()


class VerifyModelTests(unittest.TestCase):
    def valid_manifest(self):
        return {
            "modelId": "TestModel",
            "modelName": "Test Model",
            "version": "1.0.0",
            "dicomTargetLevel": "STUDY",
            "dicomUploadMin": 1,
            "dicomUploadMax": 4,
            "supportedDicomModalities": ["XA"],
            "supportedAdditionalMetadata": [],
            "supportedOutputModes": ["HTML", "JSON"],
            "resources": {
                "gpuRequired": True,
                "residentMemoryMiB": 100,
                "peakMemoryMiB": 150,
                "maxConcurrentInferences": 1,
                "idleTimeoutSeconds": 600,
            },
        }

    def test_manifest_contract_accepts_valid_resources(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "data").mkdir()
            (root / "data" / "model_info.json").write_text(
                json.dumps(self.valid_manifest()), encoding="utf-8"
            )
            detail = VERIFY.validate_manifest(root)
        self.assertIn("TestModel 1.0.0", detail)

    def test_manifest_contract_rejects_invalid_concurrency(self):
        manifest = self.valid_manifest()
        manifest["resources"]["maxConcurrentInferences"] = 2
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "data").mkdir()
            (root / "data" / "model_info.json").write_text(
                json.dumps(manifest), encoding="utf-8"
            )
            with self.assertRaisesRegex(VERIFY.VerificationError, "must equal 1"):
                VERIFY.validate_manifest(root)

    def test_image_reference_requires_an_immutable_digest(self):
        digest = "a" * 64
        self.assertEqual(
            ("heartwisehub/test-model", f"sha256:{digest}"),
            VERIFY.validate_image_reference(f"heartwisehub/test-model@sha256:{digest}"),
        )
        for image in ("heartwisehub/test-model:1.0.0", "heartwisehub/test-model:latest"):
            with self.subTest(image=image), self.assertRaises(VERIFY.VerificationError):
                VERIFY.validate_image_reference(image)

    def test_invalid_image_reference_never_runs_docker(self):
        model = REPOSITORY_ROOT / "inference-models" / "DeepCORO-SCAD"
        with (
            mock.patch.object(VERIFY, "git_revision", return_value="a" * 40),
            mock.patch.object(VERIFY, "run_command") as run_command,
        ):
            evidence = VERIFY.image_evidence(
                model,
                "heartwisehub/pacs-ai-deepcoro-scad:latest",
                1,
            )
        run_command.assert_not_called()
        self.assertEqual("FAIL", evidence["overall"])
        self.assertEqual("FAIL", evidence["checks"][0]["status"])

    def test_model_facts_automatic_run_labels(self):
        def check(facts):
            with tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "data").mkdir()
                (root / "data" / "model_facts.json").write_text(json.dumps(facts), encoding="utf-8")
                return VERIFY.validate_model_facts(root)

        self.assertIn("DIAGNOSTIC", check({"en": {}, "automaticRunLabels": ["DIAGNOSTIC"]}))
        self.assertIn("nothing", check({"en": {}, "automaticRunLabels": []}))
        with self.assertRaises(VERIFY.SkipCheck):
            check({"en": {}})
        for bad in ("DIAGNOSTIC", [" DIAGNOSTIC"], ["x" * 41], ["A", "a"], [1]):
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                check({"en": {}, "automaticRunLabels": bad})

    def test_angiogram_models_label_automatic_runs_diagnostic(self):
        for facts_path in sorted((REPOSITORY_ROOT / "inference-models").glob("**/data/model_facts.json")):
            facts = json.loads(facts_path.read_text(encoding="utf-8"))
            modalities = facts.get("en", {}).get("Mechanism", {}).get("Supported_DICOM_modalities")
            if modalities == "XA":
                self.assertEqual(["DIAGNOSTIC"], facts.get("automaticRunLabels"), str(facts_path))

    def test_current_scad_source_contract_has_no_failures(self):
        model = REPOSITORY_ROOT / "inference-models" / "DeepCORO-SCAD"
        result = VERIFY.source_model_result(model, VERIFY.git_revision(), False)
        self.assertNotEqual("FAIL", result["overall"])
        self.assertNotIn("FAIL", {check["status"] for check in result["checks"]})

    def test_nested_changed_path_resolves_nearest_model_contract(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            model = root / "inference-models" / "Family" / "variant"
            (model / "data").mkdir(parents=True)
            (model / "Dockerfile").write_text("FROM scratch\n", encoding="utf-8")
            (model / "data" / "model_info.json").write_text("{}\n", encoding="utf-8")
            source = model / "models" / "encoder.py"
            source.parent.mkdir()
            source.write_text("", encoding="utf-8")
            resolved = VERIFY.model_directory_for_changed_path(
                "inference-models/Family/variant/models/encoder.py", root
            )
        self.assertEqual(model.resolve(), resolved)

    def test_deleted_contract_file_still_selects_its_model(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            model = root / "inference-models" / "Deleted"
            (model / "data").mkdir(parents=True)
            (model / "data" / "model_info.json").write_text("{}\n", encoding="utf-8")
            # Dockerfile and logic.py were deleted by the change under review.
            for deleted in ("Dockerfile", "logic.py"):
                resolved = VERIFY.model_directory_for_changed_path(
                    f"inference-models/Deleted/{deleted}", root
                )
                self.assertEqual(model.resolve(), resolved)

    def test_changed_model_selection_includes_deletions(self):
        completed = mock.Mock(stdout="")
        with mock.patch.object(VERIFY, "run_command", return_value=completed) as run:
            VERIFY.changed_model_directories("base")
        self.assertIn("--diff-filter=ACMRD", run.call_args.args[0])

    def test_empty_changed_selection_is_a_successful_no_op(self):
        with tempfile.TemporaryDirectory() as directory:
            evidence_path = Path(directory) / "evidence.json"
            with mock.patch.object(VERIFY, "changed_model_directories", return_value=[]):
                status = VERIFY.main(
                    ["source", "--changed-since", "base", "--json", str(evidence_path)]
                )
            evidence = json.loads(evidence_path.read_text(encoding="utf-8"))
        self.assertEqual(0, status)
        self.assertEqual("PASS", evidence["overall"])
        self.assertEqual([], evidence["models"])

    def test_overall_status_preserves_skips_and_failures(self):
        self.assertEqual("PASS", VERIFY.overall_status([{"status": "PASS"}]))
        self.assertEqual("PASS_WITH_SKIPS", VERIFY.overall_status([{"status": "SKIP"}]))
        self.assertEqual(
            "FAIL", VERIFY.overall_status([{"status": "SKIP"}, {"status": "FAIL"}])
        )

    def _write_local_only_tree(self, root: Path, *, mapping: dict | None = None):
        model = root / "inference-models" / "LocalOnly"
        for relative in (
            "data",
            "docs",
            "tests",
            "utils",
        ):
            (model / relative).mkdir(parents=True)
        manifest = self.valid_manifest()
        manifest["releaseChannel"] = "local"
        (model / "data" / "model_info.json").write_text(
            json.dumps(manifest), encoding="utf-8"
        )
        (model / "data" / "model_facts.json").write_text(
            json.dumps({"en": {}}), encoding="utf-8"
        )
        (model / "docs" / "openapi.json").write_text(
            json.dumps({"paths": {path: {} for path in VERIFY.REQUIRED_OPENAPI_PATHS}}),
            encoding="utf-8",
        )
        for relative in (
            "Dockerfile.local",
            "logic.py",
            "main.py",
            "requirements.txt",
            "nginx.conf",
            "supervisord.conf",
        ):
            (model / relative).write_text("", encoding="utf-8")
        for relative in ("utils/model_lifecycle.py", "utils/resource_config.py"):
            (model / relative).write_bytes(
                (VERIFY.TEMPLATE_ROOT / relative).read_bytes()
            )
        mapping_path = root / "model-image-repositories.json"
        mapping_path.write_text(
            json.dumps(
                {
                    "schemaVersion": 1,
                    "repositories": mapping
                    or {"inference-models/Other": "heartwisehub/pacs-ai-other"},
                }
            ),
            encoding="utf-8",
        )
        return model, mapping_path

    def test_local_only_folder_passes_with_skips(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            model, mapping_path = self._write_local_only_tree(root)
            with (
                mock.patch.object(VERIFY, "REPOSITORY_ROOT", root),
                mock.patch.object(VERIFY, "DEFAULT_MAPPING_PATH", mapping_path),
            ):
                result = VERIFY.source_model_result(model, "a" * 40, False)
        statuses = {check["name"]: check for check in result["checks"]}
        self.assertEqual("PASS_WITH_SKIPS", result["overall"])
        self.assertEqual("PASS", statuses["required-files"]["status"])
        self.assertIn("Dockerfile.local", statuses["required-files"]["detail"])
        self.assertEqual("SKIP", statuses["image-repository"]["status"])
        self.assertIn('releaseChannel="local"', statuses["image-repository"]["detail"])
        self.assertEqual("SKIP", statuses["release-contract"]["status"])
        self.assertIn("official release Dockerfile", statuses["release-contract"]["detail"])
        self.assertNotIn("FAIL", {check["status"] for check in result["checks"]})

    def test_local_only_with_provenance_fails(self):
        manifest = self.valid_manifest()
        manifest["releaseChannel"] = "local"
        manifest["provenance"] = {
            "sourceRepository": "HeartWise-AI/pacs-ai-backend",
            "sourceRevision": None,
            "modelRepository": "heartwise/example-model",
            "modelRevision": "b" * 40,
            "weightsPath": "models/model.pt",
            "weightsSha256": "c" * 64,
        }
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "data").mkdir()
            (root / "data" / "model_info.json").write_text(
                json.dumps(manifest), encoding="utf-8"
            )
            with self.assertRaisesRegex(VERIFY.VerificationError, "must not declare provenance"):
                VERIFY.validate_manifest(root)
            with self.assertRaisesRegex(VERIFY.VerificationError, "must not declare provenance"):
                VERIFY.validate_release_contract(root, "a" * 40)

    def test_local_only_in_mapping_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            model, mapping_path = self._write_local_only_tree(
                root,
                mapping={"inference-models/LocalOnly": "heartwisehub/pacs-ai-local-only"},
            )
            with (
                mock.patch.object(VERIFY, "REPOSITORY_ROOT", root),
                mock.patch.object(VERIFY, "DEFAULT_MAPPING_PATH", mapping_path),
                self.assertRaisesRegex(
                    VERIFY.VerificationError, "must not appear in the image publication mapping"
                ),
            ):
                VERIFY.validate_repository_mapping(model)

    def test_local_only_changed_path_resolves_with_dockerfile_local(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            model = root / "inference-models" / "Family" / "local-variant"
            (model / "data").mkdir(parents=True)
            (model / "Dockerfile.local").write_text("FROM scratch\n", encoding="utf-8")
            (model / "data" / "model_info.json").write_text("{}\n", encoding="utf-8")
            source = model / "logic.py"
            source.write_text("", encoding="utf-8")
            resolved = VERIFY.model_directory_for_changed_path(
                "inference-models/Family/local-variant/logic.py", root
            )
        self.assertEqual(model.resolve(), resolved)

    def test_normal_model_source_contract_unchanged(self):
        model = REPOSITORY_ROOT / "inference-models" / "DeepCORO-SCAD"
        result = VERIFY.source_model_result(model, VERIFY.git_revision(), False)
        statuses = {check["name"]: check["status"] for check in result["checks"]}
        self.assertNotEqual("FAIL", result["overall"])
        self.assertEqual("PASS", statuses["required-files"])
        self.assertEqual("PASS", statuses["image-repository"])
        self.assertNotEqual("FAIL", statuses["release-contract"])


@contextlib.contextmanager
def served_model(directory: Path, *, info_changes=None, accepted_keys=None):
    """A model container: its manifest with a source revision, and a report endpoint that refuses other keys."""
    info = json.loads((directory / "data" / "model_info.json").read_text(encoding="utf-8"))
    info["provenance"]["sourceRevision"] = "a" * 40
    for path, value in (info_changes or {}).items():
        node = info
        *parents, last = path.split(".")
        for key in parents:
            node = node[key]
        node[last] = value

    class Handler(BaseHTTPRequestHandler):
        def answer(self, status, body):
            raw = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            self.answer(200, {"success": True, "data": info})

        def do_POST(self):
            result = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["result"]
            if set(result) != set(accepted_keys or ("diagnosis", "predictions", "modelRecommendations")):
                self.answer(422, {"success": False, "message": "result: must have exactly the keys"})
                return
            html = base64.b64encode(b"<h1>Report</h1>").decode()
            self.answer(200, {"success": True, "data": {"htmlBase64": html}})

        def log_message(self, *_args):
            pass

    server = HTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}/api"
    finally:
        server.shutdown()
        server.server_close()


class ServedModelTests(unittest.TestCase):
    model = REPOSITORY_ROOT / "inference-models" / "DeepRV-CLIP"

    def checks(self, **served):
        with served_model(self.model, **served) as url:
            return {check["name"]: check for check in VERIFY.served_model_checks(self.model, url)}

    def test_a_strict_model_passes_through_the_api_filter(self):
        checks = self.checks()
        self.assertEqual({"PASS"}, {check["status"] for check in checks.values()}, checks)
        self.assertEqual({"runtime-identity", "runtime-resources", "report-chain"}, set(checks))

    def test_a_platform_key_that_reaches_a_strict_model_fails(self):
        with mock.patch.object(VERIFY.report_chain, "sent_to_model", side_effect=lambda stored: stored):
            check = self.checks()["report-chain"]
        self.assertEqual("FAIL", check["status"])
        self.assertIn("422", check["detail"])

    def test_a_report_that_refuses_the_own_result_fails(self):
        self.assertEqual("FAIL", self.checks(accepted_keys=("predictions",))["report-chain"]["status"])

    def test_model_info_must_carry_version_source_and_weights(self):
        for path in ("version", "provenance.sourceRevision", "provenance.weightsSha256"):
            with self.subTest(path):
                check = self.checks(info_changes={path: None})["runtime-identity"]
                self.assertEqual("FAIL", check["status"])
                self.assertIn(path, check["detail"])

    def test_model_info_must_carry_the_idle_timeout_and_resources(self):
        for changes in ({"resources": None}, {"resources.idleTimeoutSeconds": 0}, {"resources.peakMemoryMiB": 1}):
            with self.subTest(changes):
                self.assertEqual("FAIL", self.checks(info_changes=changes)["runtime-resources"]["status"])

    def test_the_wrong_model_and_an_undeclared_report_fail(self):
        checks = self.checks(info_changes={"modelId": "Other", "capabilities": {}})
        self.assertEqual("FAIL", checks["runtime-identity"]["status"])
        self.assertEqual("FAIL", checks["report-chain"]["status"])

    def test_a_container_that_does_not_answer_fails(self):
        checks = VERIFY.served_model_checks(self.model, "http://127.0.0.1:9/api")
        self.assertEqual({"FAIL"}, {check["status"] for check in checks})

    def test_image_mode_reports_the_served_checks_without_a_container(self):
        with (
            mock.patch.object(VERIFY, "git_revision", return_value="a" * 40),
            mock.patch.object(VERIFY, "run_command"),
        ):
            evidence = VERIFY.image_evidence(self.model, "heartwisehub/deeprv-clip:latest", 1)
        statuses = {check["name"]: check["status"] for check in evidence["checks"]}
        self.assertEqual("FAIL", statuses["report-chain"])

    def test_release_refuses_an_image_whose_report_fails(self):
        probe = VERIFY.RELEASE.report_probe(self.model)
        with served_model(self.model) as url:
            probe(url)
        with served_model(self.model, accepted_keys=("predictions",)) as url:
            with self.assertRaises(VERIFY.RELEASE.ReleaseError):
                probe(url)

    def test_every_report_model_meets_the_static_report_contract(self):
        for directory in VERIFY.report_chain.report_models():
            with self.subTest(directory.name):
                self.assertIn("predictions", VERIFY.validate_report_contract(directory))


if __name__ == "__main__":
    unittest.main()
