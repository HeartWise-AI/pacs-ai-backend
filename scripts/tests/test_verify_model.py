import base64
import contextlib
import copy
import importlib.util
import json
import shutil
import subprocess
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

    def test_manifest_deprecation(self):
        """deprecated = {since, replacedBy, reason}: accepted and reported; absent means current."""
        old = {"entry": {"since": "2026-01-01", "replacedBy": "Newer", "reason": "Replaced."}}
        known = {"Test Model": None, "Newer": None, "Older": old}

        def check(entry, known=known):
            return VERIFY.validate_deprecation({**self.valid_manifest(), "deprecated": entry}, known=known)

        self.assertEqual("", VERIFY.validate_deprecation(self.valid_manifest(), known=known))
        good = {"since": "2026-12-29", "replacedBy": "Newer", "reason": "Replaced by Newer."}
        self.assertEqual("DEPRECATED since 2026-12-29, replaced by Newer: not for new deployments", check(good))
        for bad in (None, True, "yes", [], {}, {**good, "until": "2027-01-01"}, {**good, "since": "29/12/2026"},
                    {**good, "since": "2026-13-01"}, {**good, "since": 20261229},
                    {**good, "since": "\u0662\u0660\u0662\u0666-\u0661\u0662-\u0662\u0669"},  # digits of another script
                    {**good, "since": "2026-12-29 "}, {**good, "replacedBy": ""},
                    {**good, "replacedBy": "Unknown"}, {**good, "replacedBy": "Older"}, {**good, "replacedBy": "TestModel"},
                    {**good, "replacedBy": "Test Model"},
                    {**good, "reason": " "}, {"since": "2026-12-29", "replacedBy": "Newer"}):
            with self.subTest(bad), self.assertRaises(VERIFY.VerificationError):
                check(bad)
        # A misspelled key would read as "current".
        for key in ("Deprecated", "deprecate", "isDeprecated", "deprecation"):
            with self.subTest(key), self.assertRaisesRegex(VERIFY.VerificationError, "not a manifest key"):
                VERIFY.validate_deprecation({**self.valid_manifest(), key: good}, known=known)
        # A deprecated model must not be the replacement of another one: caught from this end too.
        replaces = {**known, "Legacy": {"entry": {"since": "2026-01-01", "replacedBy": "Test Model", "reason": "Replaced."}}}
        with self.assertRaisesRegex(VERIFY.VerificationError, "replaces Legacy"):
            check(good, known=replaces)

    def deprecation_repository(self, root: Path, **models) -> Path:
        """An inference-models folder with one model per keyword: its manifest additions."""
        for folder, changes in models.items():
            data = root / "inference-models" / folder / "data"
            data.mkdir(parents=True)
            manifest = {**self.valid_manifest(), "modelId": folder, "modelName": folder, **changes}
            (data / "model_info.json").write_text(json.dumps(manifest), encoding="utf-8")
        return root / "inference-models"

    def test_validate_manifest_looks_the_replacement_up_in_the_repository(self):
        entry = {"since": "2026-12-29", "replacedBy": "Newer", "reason": "Replaced by Newer."}
        cases = (
            ({"Old": {"deprecated": entry}, "Newer": {}}, None),
            ({"Old": {"deprecated": entry}}, "not the modelName of a model"),
            ({"Old": {"deprecated": entry}, "Newer": {"deprecated": {**entry, "replacedBy": "Third"}}, "Third": {}},
             "itself deprecated"),
            ({"Old": {"deprecated": entry}, "Newer": {"deprecated": None}}, "itself deprecated"),
            ({"Old": {"deprecated": entry}, "Newer": {}, "Twin": {"modelName": "Newer"}}, "Two models are named"),
            ({"Old": {"deprecated": None}, "Newer": {}}, "leave it out"),
        )
        for models, message in cases:
            with self.subTest(models=models), tempfile.TemporaryDirectory() as directory:
                root = Path(directory).resolve()
                models_root = self.deprecation_repository(root, **models)
                with mock.patch.object(VERIFY, "REPOSITORY_ROOT", root):
                    if message is None:
                        self.assertIn("DEPRECATED since 2026-12-29, replaced by Newer", VERIFY.validate_manifest(models_root / "Old"))
                        self.assertNotIn("DEPRECATED", VERIFY.validate_manifest(models_root / "Newer"))
                    else:
                        with self.assertRaisesRegex(VERIFY.VerificationError, message):
                            VERIFY.validate_manifest(models_root / "Old")

    def test_the_repository_lookup_follows_a_symlinked_root(self):
        """The lookup is not skipped when the repository is reached through a link."""
        entry = {"since": "2026-12-29", "replacedBy": "Missing", "reason": "Replaced."}
        with tempfile.TemporaryDirectory() as directory:
            real = Path(directory).resolve() / "real"
            real.mkdir()
            models_root = self.deprecation_repository(real, Old={"deprecated": entry})
            link = Path(directory).resolve() / "link"
            link.symlink_to(real, target_is_directory=True)
            with mock.patch.object(VERIFY, "REPOSITORY_ROOT", link):
                for path in (models_root / "Old", link / "inference-models" / "Old"):
                    with self.subTest(path), self.assertRaisesRegex(VERIFY.VerificationError, "not the modelName"):
                        VERIFY.validate_manifest(path)
            # Outside the repository there is nothing to look up: the form of the entry is still checked.
            with mock.patch.object(VERIFY, "REPOSITORY_ROOT", Path(directory).resolve() / "elsewhere"):
                self.assertIn("replaced by Missing", VERIFY.validate_manifest(models_root / "Old"))

    def test_the_deprecated_models_of_the_repository(self):
        """The owner's decisions of 2026-12-29 (CathEF) and 2026-12-30 (CardioSyntax, DeepCoro_CLIP_generic); no other model is."""
        models = REPOSITORY_ROOT / "inference-models"
        expected = {"CathEF": ("CATH-EF", "2026-12-29", "CathEF-CLIP"),
                    "CardioSyntax": ("DeepCoro_CLIP/cardio_syntax", "2026-12-30", "DeepCORO-SYNTAX"),
                    "DeepCoro_CLIP_generic": ("DeepCoro_CLIP/generic", "2026-12-30", "DeepCORO-JEPA")}
        self.assertEqual(set(expected), {name for name, deprecated in VERIFY.model_names(models).items() if deprecated})
        table = (models / "README.md").read_text(encoding="utf-8")
        for name, (folder, since, new) in expected.items():
            with self.subTest(name):
                self.assertIn(f"DEPRECATED since {since}, replaced by {new}", VERIFY.validate_manifest(models / folder))
                self.assertNotIn("DEPRECATED", VERIFY.validate_manifest(models / new))
                readme = (models / folder / "README.md").read_text(encoding="utf-8")
                self.assertTrue(readme.startswith(f"> **Deprecated since {since}: use [{new}]"))
                self.assertIn(f"| {name} (`{folder}`) | {since} | {new} |", table)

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

    def test_model_facts_partial_exam(self):
        """input_requirements.partial_exam: optional; minimum_series is required in it, a whole number from 1 to 50."""
        def check(rule):
            return VERIFY.validate_partial_exam({"en": {}, "input_requirements": {"partial_exam": rule}})

        self.assertIn("whole exam", VERIFY.validate_partial_exam({"en": {}}))
        for good in (1, 2, 4, 50):
            self.assertIn(f"once {good} series", check({"minimum_series": good}))
        for bad in (0, -1, 51, 2.0, 2.5, "2", True, False, None, [2], {"min": 2}):
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                check({"minimum_series": bad})
        # A misspelled or missing key would silently mean "the whole exam": refused.
        for bad in ({}, {"minimumSeries": 2}, {"minimum_series": 2, "minimum_views": 2}, {"eligible_views": ["LV"]},
                    {"timeout_seconds": 300, "minimum_series_after_timeout": 1}, [], 2, None):
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                check(bad)
        for bad in ({}, {"minimum_series": 2}, {"partial_exam": {"minimum_series": 2}, "minimum_series": 2},
                    {"partial_exam": {"minimum_series": 2}, "partialExam": {}}, [], 2, None):
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                VERIFY.validate_partial_exam({"en": {}, "input_requirements": bad})

    def test_a_misspelled_or_misplaced_block_is_not_read_as_the_whole_exam(self):
        block = {"partial_exam": {"minimum_series": 2}}
        for key, value in (("inputRequirements", block), ("InputRequirements", block), ("input-requirements", block),
                           ("inputrequirements", block), ("input_requirement", block), ("input_requirments", block),
                           ("input_requirements ", block), ("partial_exam", block["partial_exam"]),
                           ("partial_exams", block["partial_exam"]), ("partialExam", block["partial_exam"]),
                           ("minimum_series", 2), ("min_series", 2), ("minimumSeries", 2),
                           ("eligible_views", ["Left Coronary"]), ("timeout_seconds", 300),
                           ("minimumSeriesAfterTimeout", 1), ("requiredInferenceViewLabels", []), ("EN", {}), (1, {})):
            with self.subTest(key), self.assertRaisesRegex(VERIFY.VerificationError, "not a facts key"):
                VERIFY.validate_partial_exam({"en": {}, key: value})
        VERIFY.validate_partial_exam({"en": {}, "fr": {}, "es": {}, "automaticRunLabels": [], "qc": {}})

    def test_every_model_uses_known_facts_keys_only(self):
        for facts_path in sorted((REPOSITORY_ROOT / "inference-models").glob("**/data/model_facts.json")):
            with self.subTest(facts_path.parent.parent.name):
                self.assertEqual([], VERIFY._unknown_facts_keys(json.loads(facts_path.read_text(encoding="utf-8"))))

    def test_partial_exam_eligible_views_are_labels_of_one_view_classifier(self):
        def check(views):
            return VERIFY.validate_partial_exam(
                {"input_requirements": {"partial_exam": {"minimum_series": 4, "eligible_views": views}}})

        labels = VERIFY.view_labels()
        self.assertEqual(
            ("Left Coronary", "Right Coronary", "Other", "Graft", "Catheter", "Femoral", "LV", "TAVR", "Aorta",
             "Radial", "TEE probe", "Pigtail"), labels["angiogram"])
        self.assertEqual(20, len(labels["echocardiogram"]))
        self.assertTrue({"A4C", "A2C", "PLAX", "PSAX"} <= set(labels["echocardiogram"]))
        self.assertIn("Left Coronary, Right Coronary", check(["Left Coronary", "Right Coronary"]))
        check(["Left Coronary"])
        check(["A4C", "PLAX"])
        for bad in ([], "Left Coronary", ["left coronary"], ["Left Coronary", "LCA"], ["Left Coronary", "Left Coronary"],
                    ["Left Coronary", "A4C"], [1], [None], [True], {"Left Coronary": True}, None):
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                check(bad)

    def test_partial_exam_timeout(self):
        """timeout_seconds and minimum_series_after_timeout come together, and the second is below minimum_series."""
        def check(minimum=4, **rule):
            return VERIFY.validate_partial_exam({"input_requirements": {"partial_exam": {"minimum_series": minimum, **rule}}})

        self.assertIn("or 1 after 300 seconds", check(timeout_seconds=300, minimum_series_after_timeout=1))
        check(timeout_seconds=60, minimum_series_after_timeout=3)
        check(timeout_seconds=3600, minimum_series_after_timeout=1, minimum=2)
        for bad in (59, 3601, 0, -300, 300.0, "300", True, None):
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                check(timeout_seconds=bad, minimum_series_after_timeout=1)
        for bad in (0, -1, 4, 5, 51, 1.0, "1", True, None):  # 4 = minimum_series: the wait would change nothing
            with self.assertRaises(VERIFY.VerificationError, msg=repr(bad)):
                check(timeout_seconds=300, minimum_series_after_timeout=bad)
        with self.assertRaisesRegex(VERIFY.VerificationError, "go together"):  # the smaller number needs the wait
            check(minimum_series_after_timeout=1)
        with self.assertRaisesRegex(VERIFY.VerificationError, "go together"):  # a wait alone says nothing
            check(timeout_seconds=300)
        with self.assertRaises(VERIFY.VerificationError):  # nothing is below a minimum of 1
            check(minimum=1, timeout_seconds=300, minimum_series_after_timeout=1)

    def test_partial_exam_agrees_with_what_the_model_reads(self):
        """Against data/model_info.json and the qc policy of the facts."""
        def check(rule, manifest=None, qc=None):
            facts = {"input_requirements": {"partial_exam": rule}, **({"qc": qc} if qc is not None else {})}
            return VERIFY.validate_partial_exam(facts, {"supportedDicomModalities": ["XA"], "dicomUploadMax": 4, **(manifest or {})})

        left, both = ["Left Coronary"], ["Left Coronary", "Right Coronary"]
        check({"minimum_series": 2})
        check({"minimum_series": 4, "eligible_views": both})
        check({"minimum_series": 2, "eligible_views": left}, qc={"requiredViews": left, "maxSeries": 4})
        check({"minimum_series": 2, "eligible_views": left}, qc={"requiredViews": both})
        check({"minimum_series": 2, "eligible_views": ["A4C"]}, {"supportedDicomModalities": ["US"]})
        check({"minimum_series": 3}, {"dicomUploadMin": 3, "dicomUploadMax": 6})
        check({"minimum_series": 4, "timeout_seconds": 300, "minimum_series_after_timeout": 3}, {"dicomUploadMin": 3})
        check({"minimum_series": 2}, {"dicomUploadMin": True})  # not a number: nothing to compare
        refused = (
            ({"minimum_series": 2, "eligible_views": ["A4C", "PLAX"]}, None, None, "no series of the model"),  # echo labels, XA model
            ({"minimum_series": 2, "eligible_views": left}, {"supportedDicomModalities": ["US"]}, None, "no series of the model"),
            ({"minimum_series": 2, "eligible_views": left}, {"supportedDicomModalities": ["ECG"]}, None, "no series of the model"),
            ({"minimum_series": 5}, None, None, "dicomUploadMax"),
            ({"minimum_series": 4, "eligible_views": left}, None, {"requiredViews": left, "maxSeries": 3}, "qc.maxSeries"),
            ({"minimum_series": 2}, {"dicomUploadMin": 3, "dicomUploadMax": 6}, None, "dicomUploadMin"),
            ({"minimum_series": 4, "timeout_seconds": 300, "minimum_series_after_timeout": 1},
             {"dicomUploadMin": 3, "dicomUploadMax": 6}, None, "dicomUploadMin"),
            ({"minimum_series": 2}, None, {"requiredViews": left}, "qc.requiredViews"),               # views left out
            ({"minimum_series": 2, "eligible_views": both}, None, {"requiredViews": left}, "qc.requiredViews"),  # wider than the QC
            ({"minimum_series": 2, "eligible_views": ["Right Coronary"]}, None, {"requiredViews": left}, "qc.requiredViews"),
        )
        for rule, manifest, qc, message in refused:
            with self.subTest(rule=rule, manifest=manifest, qc=qc), self.assertRaisesRegex(VERIFY.VerificationError, message):
                check(rule, manifest, qc)

    def test_model_facts_reports_both_optional_keys(self):
        def check(facts, manifest=None):
            with tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "data").mkdir()
                (root / "data" / "model_facts.json").write_text(json.dumps(facts), encoding="utf-8")
                if manifest is not None:
                    (root / "data" / "model_info.json").write_text(json.dumps(manifest), encoding="utf-8")
                return VERIFY.validate_model_facts(root)

        def partial(minimum):
            return {"partial_exam": {"minimum_series": minimum}}

        both = check({"en": {}, "automaticRunLabels": ["DIAGNOSTIC"], "input_requirements": partial(4)})
        self.assertIn("DIAGNOSTIC", both)
        self.assertIn("once 4 series", both)
        self.assertIn("once 2 series", check({"en": {}, "input_requirements": partial(2)}))
        with self.assertRaises(VERIFY.VerificationError):
            check({"en": {}, "automaticRunLabels": ["DIAGNOSTIC"], "input_requirements": partial(0)})
        with self.assertRaises(VERIFY.VerificationError):
            check({"en": {}, "input_requirements": partial(0)})
        with self.assertRaises(VERIFY.VerificationError):
            check({"en": {}, "input_requirements": None})
        with self.assertRaisesRegex(VERIFY.VerificationError, "not a facts key"):
            check({"en": {}, "automaticRunLabels": [], "inputRequirements": partial(2)})
        # The source check reads the manifest of the model too.
        with self.assertRaisesRegex(VERIFY.VerificationError, "dicomUploadMax"):
            check({"en": {}, "input_requirements": partial(4)}, {"supportedDicomModalities": ["XA"], "dicomUploadMax": 3})

    def test_the_models_with_a_partial_exam_give_one_version_everywhere(self):
        """A release that changes the facts only changes the version in every file that shows it. The version is read
        from the manifest: a later bump that is consistent passes without touching this test."""
        root = REPOSITORY_ROOT / "inference-models"
        checked = []
        for facts_path in sorted(root.glob("**/data/model_facts.json")):
            facts = json.loads(facts_path.read_text(encoding="utf-8"))
            if "input_requirements" not in facts:
                continue
            folder = facts_path.parent.parent
            with self.subTest(folder.name):
                version = json.loads((folder / "data" / "model_info.json").read_text(encoding="utf-8"))["version"]
                manifest = json.loads((folder / "data" / "model_info.json").read_text(encoding="utf-8"))
                schemas = json.loads((folder / "docs" / "openapi.json").read_text(encoding="utf-8"))["components"]["schemas"]
                info = schemas["GetModelInfoResponse"]["properties"]
                self.assertRegex(version, r"^\d+\.\d+\.\d+$")
                self.assertEqual(version, facts["en"]["Summary"]["Version"].split()[0])
                self.assertEqual(version, info["version"]["example"])
                self.assertEqual(manifest["modelName"], info["modelName"]["example"])
                rendered = schemas.get("RenderReportResponse", {}).get("properties", {}).get("modelVersion")
                if rendered is not None:
                    self.assertEqual(version, rendered["example"])
                local = folder / "Dockerfile.local"
                if local.exists():
                    self.assertIn(f'ARG PACS_AI_MODEL_VERSION="{version}"', local.read_text(encoding="utf-8"))
                self.assertIn(f"- {version}:", (folder / "README.md").read_text(encoding="utf-8"))
                checked.append(folder.name)
        self.assertLessEqual({"CATH-EF", "CathEF-CLIP"}, set(checked))

    def test_partial_exam_of_the_models(self):
        """The owner's values (2026-12-29): CathEF models start on 2 left coronary series. Every other model waits
        for the whole exam. The DeepCORO models that score both coronary arteries without checking that both were
        filmed (CLIP generic, SYNTAX, SCAD) have no block on purpose. DeepCORO-JEPA gets the block below with its
        own release (2.3.1): until then it has none, and no other block is accepted for it."""
        cathef = {"minimum_series": 2, "eligible_views": ["Left Coronary"]}
        expected = {"CATH-EF": cathef, "CathEF-CLIP": cathef}
        jepa = {"minimum_series": 4, "eligible_views": ["Left Coronary", "Right Coronary"],
                "timeout_seconds": 300, "minimum_series_after_timeout": 1}
        declared = {}
        for facts_path in sorted((REPOSITORY_ROOT / "inference-models").glob("**/data/model_facts.json")):
            facts = json.loads(facts_path.read_text(encoding="utf-8"))
            manifest = json.loads((facts_path.parent / "model_info.json").read_text(encoding="utf-8"))
            VERIFY.validate_partial_exam(facts, manifest)
            if "input_requirements" in facts:
                model = facts_path.parent.parent.relative_to(REPOSITORY_ROOT / "inference-models").as_posix()
                declared[model] = facts["input_requirements"]["partial_exam"]
        if "DeepCORO-JEPA" in declared:
            self.assertEqual(jepa, declared.pop("DeepCORO-JEPA"))
        self.assertEqual(expected, declared)
        VERIFY.validate_partial_exam({"input_requirements": {"partial_exam": jepa}},
                                     {"supportedDicomModalities": ["XA"], "dicomUploadMax": 12})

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

    def test_a_changed_copy_of_the_log_guard_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            model, _ = self._write_local_only_tree(Path(directory))
            VERIFY.validate_shared_helpers(model)  # a model without it
            guard = model / "utils/private_log.py"
            guard.write_bytes((VERIFY.TEMPLATE_ROOT / "utils/private_log.py").read_bytes())
            VERIFY.validate_shared_helpers(model)
            guard.write_bytes(guard.read_bytes() + b"\n")
            with self.assertRaisesRegex(VERIFY.VerificationError, "private_log.py differs"):
                VERIFY.validate_shared_helpers(model)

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


ABSENT = object()


@contextlib.contextmanager
def served_model(directory: Path, *, info_changes=None, accepted_keys=None, follows_language=True, facts_changes=None):
    """A model container: its manifest with a source revision, its facts, and a report endpoint that refuses other
    keys and follows ?language=. `facts_changes`: top-level facts keys to set (None is served as null), or to drop
    when the value is ABSENT."""
    info = json.loads((directory / "data" / "model_info.json").read_text(encoding="utf-8"))
    facts = json.loads((directory / "data" / "model_facts.json").read_text(encoding="utf-8"))
    for key, value in (facts_changes or {}).items():
        facts.pop(key, None)
        if value is not ABSENT:
            facts[key] = value
    if "provenance" in info:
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
            self.answer(200, {"success": True, "data": facts if self.path.endswith("/model-facts") else info})

        def do_POST(self):
            result = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["result"]
            if set(result) != set(accepted_keys or ("diagnosis", "predictions", "modelRecommendations")):
                self.answer(422, {"success": False, "message": "result: must have exactly the keys"})
                return
            query = self.path.partition("?")[2] if follows_language else ""
            html = base64.b64encode(f"<h1>Report {query}</h1>".encode()).decode()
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


REVISION = "a" * 40


def catalog_entry(directory: Path, **changes):
    """An entry of GET .../model/<id>/versions for the release of this checkout."""
    manifest = json.loads((directory / "data" / "model_info.json").read_text(encoding="utf-8"))
    provenance = {**manifest["provenance"], "sourceRevision": REVISION, **changes.pop("provenance", {})}
    return {"version": manifest["version"], "baseVersion": manifest["version"], "provenance": provenance, **changes}


class ServedModelTests(unittest.TestCase):
    model = REPOSITORY_ROOT / "inference-models" / "DeepRV-CLIP"

    def checks(self, model=None, entry=None, source_revision=None, **served):
        model = model or self.model
        if entry is None and source_revision is None and model == self.model:
            entry = catalog_entry(model)
        with (
            served_model(model, **served) as url,
            mock.patch.object(VERIFY, "git_revision", return_value=REVISION),
            mock.patch.object(VERIFY, "source_at_revision", side_effect=lambda directory, *_: directory),
        ):
            evidence = VERIFY.container_evidence(model, url, entry, source_revision)
        return {check["name"]: check for check in evidence["checks"]}

    def test_a_strict_model_passes_through_the_api_filter(self):
        for expected in ({"entry": catalog_entry(self.model)}, {"source_revision": REVISION}):
            checks = self.checks(**expected)
            self.assertEqual({"PASS"}, {check["status"] for check in checks.values()}, checks)
            self.assertEqual(
                {"runtime-identity", "runtime-provenance", "runtime-resources", "runtime-input-requirements",
                 "report-chain"}, set(checks))

    def test_the_container_serves_the_start_rule_of_its_source(self):
        """input_requirements.partial_exam: a container that lost, gained or changed it is not the release."""
        name = "runtime-input-requirements"
        clip = REPOSITORY_ROOT / "inference-models" / "CathEF-CLIP"  # 2 left coronary series
        waits = self.model                                            # DeepRV-CLIP declares none: the whole exam
        self.assertIn("minimum_series", self.checks(model=clip, entry=catalog_entry(clip))[name]["detail"])
        self.assertIn("whole exam", self.checks()[name]["detail"])
        left = ["Left Coronary"]
        for model, served in (
                (clip, ABSENT), (clip, None), (clip, {"partial_exam": None}),
                (clip, {"partial_exam": {"minimum_series": 1, "eligible_views": left}}),
                (clip, {"partial_exam": {"minimum_series": 3, "eligible_views": left}}),
                (clip, {"partial_exam": {"minimum_series": 2.0, "eligible_views": left}}),
                (clip, {"partial_exam": {"minimum_series": 2}}),
                (clip, {"partial_exam": {"minimum_series": 2, "eligible_views": ["Left Coronary", "Right Coronary"]}}),
                (waits, {"partial_exam": {"minimum_series": 2}}),
                (waits, None)):  # null is not "left out": the validator refuses it, so the container must not serve it
            with self.subTest(model=model.name, served=served):
                checks = self.checks(model=model, entry=catalog_entry(model), facts_changes={"input_requirements": served})
                self.assertEqual("FAIL", checks[name]["status"], checks)

    def test_a_platform_key_that_reaches_a_strict_model_fails(self):
        with mock.patch.object(VERIFY.report_chain, "sent_to_model", side_effect=lambda stored: stored):
            check = self.checks()["report-chain"]
        self.assertEqual("FAIL", check["status"])
        self.assertIn("422", check["detail"])

    def test_a_report_that_refuses_the_own_result_fails(self):
        self.assertEqual("FAIL", self.checks(accepted_keys=("predictions",))["report-chain"]["status"])

    def test_a_report_that_ignores_or_does_not_document_the_language_fails(self):
        check = self.checks(follows_language=False)["report-chain"]
        self.assertEqual("FAIL", check["status"])
        self.assertIn("English and French", check["detail"])
        with mock.patch.object(VERIFY.report_chain, "takes_language", return_value=False):
            self.assertEqual("FAIL", self.checks()["report-chain"]["status"])
            self.assertEqual("PASS", self.checks(follows_language=False)["report-chain"]["status"])

    def test_a_container_of_another_build_fails(self):
        """Values of the right form that are not the expected ones, and missing ones."""
        for path, stale in (
            ("modelId", "Other"), ("modelName", "DeepRV_CLIP"), ("version", "0.9.0"),
            ("provenance.sourceRevision", "b" * 40), ("provenance.weightsSha256", "c" * 64),
            ("provenance.modelRevision", "d" * 40), ("provenance.weightsPath", "other.pt"),
        ):
            for value in (stale, None, "  "):
                for expected in ({"entry": catalog_entry(self.model)}, {"source_revision": REVISION}):
                    with self.subTest(path=path, value=value, expected=list(expected)):
                        checks = self.checks(info_changes={path: value}, **expected)
                        self.assertEqual("FAIL", checks["runtime-identity"]["status"])
                        self.assertEqual("FAIL", checks["runtime-provenance"]["status"])
                        self.assertIn(path, checks["runtime-identity"]["detail"])

    def test_the_container_must_be_the_catalog_version_that_was_deployed(self):
        for entry in (
            catalog_entry(self.model, provenance={"sourceRevision": "b" * 40}),
            catalog_entry(self.model, provenance={"weightsSha256": "b" * 64}),   # another checkout
            catalog_entry(self.model, version="0.9.0", baseVersion="0.9.0"),
            catalog_entry(self.model, provenance={"sourceRevision": None}),
            {"version": "1.0.0"},
        ):
            with self.subTest(entry):
                self.assertEqual("FAIL", self.checks(entry=entry)["runtime-identity"]["status"])

    def test_a_candidate_version_is_compared_with_its_catalog_entry(self):
        version = catalog_entry(self.model)["version"] + "-rc.1.abc"
        checks = self.checks(entry=catalog_entry(self.model, version=version), info_changes={"version": version})
        self.assertEqual("PASS", checks["runtime-identity"]["status"], checks)

    def test_an_unknown_expected_build_is_a_failure_not_a_skip(self):
        with served_model(self.model) as url, mock.patch.object(VERIFY, "git_revision", return_value=REVISION):
            evidence = VERIFY.container_evidence(self.model, url)
        self.assertEqual("FAIL", evidence["overall"])
        self.assertIn("--catalog-entry", evidence["checks"][0]["detail"])

    def test_a_local_only_model_is_compared_by_name_and_version(self):
        model = REPOSITORY_ROOT / "inference-models" / "VentricAI" / "clinical"
        checks = self.checks(model=model)
        self.assertEqual("PASS", checks["runtime-identity"]["status"], checks)
        self.assertEqual("SKIP", checks["runtime-provenance"]["status"])
        self.assertIn("image ID", checks["runtime-provenance"]["detail"])
        for changes in ({"version": "0.0.1"}, {"version": "  "}, {"version": None}, {"modelName": "Other"},
                        {"provenance": {"sourceRevision": REVISION}}):
            with self.subTest(changes):
                checks = self.checks(model=model, info_changes=changes)
                self.assertEqual("FAIL", checks["runtime-identity"]["status"])
                self.assertEqual("FAIL", checks["runtime-provenance"]["status"])
        self.assertEqual("FAIL", self.checks(model=model, source_revision=REVISION)["runtime-identity"]["status"])

    def test_a_released_model_without_provenance_fails_and_is_not_called_local_only(self):
        """DeepRV has neither provenance nor releaseChannel="local"."""
        model = REPOSITORY_ROOT / "inference-models" / "DeepRV"
        for source_revision in (None, REVISION):
            checks = self.checks(model=model, source_revision=source_revision)
            self.assertEqual("FAIL", checks["runtime-identity"]["status"])
            self.assertIn("declares no provenance", checks["runtime-identity"]["detail"])
            self.assertEqual("FAIL", checks["runtime-provenance"]["status"])

    def test_an_older_container_is_checked_against_its_own_source(self):
        """After a rollback the container is older than the checkout, and the model may have moved since."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            model = root / "inference-models" / "DeepRV-CLIP"

            def git(*arguments):
                return subprocess.run(
                    ("git", "-c", "user.name=t", "-c", "user.email=t@example.org", *arguments),
                    cwd=root, check=True, capture_output=True, text=True,
                ).stdout.strip()

            def commit(message):
                git("add", "-A")
                git("commit", "-q", "-m", message)
                return git("rev-parse", "HEAD")

            def edit(path, change):
                document = json.loads(path.read_text(encoding="utf-8"))
                change(document)
                path.write_text(json.dumps(document), encoding="utf-8")

            git("init", "-q")
            older = root / "model-examples" / "DeepRV-CLIP"
            shutil.copytree(self.model, older)
            info = older / "data" / "model_info.json"
            edit(info, lambda document: document.update(version="0.9.0"))
            openapi = older / "docs" / "openapi.json"
            documented = openapi.read_text(encoding="utf-8")
            edit(openapi, lambda document: document["paths"].pop("/inference/render-report"))
            undocumented = commit("0.9.0 without the report example")
            openapi.write_text(documented, encoding="utf-8")
            released = commit("0.9.0")
            (root / "inference-models").mkdir()
            git("mv", "model-examples/DeepRV-CLIP", "inference-models/DeepRV-CLIP")
            edit(model / "data" / "model_info.json", lambda document: document.update(version="1.0.0"))
            commit("1.0.0")

            def run(revision, **changes):
                entry = catalog_entry(self.model, version="0.9.0", baseVersion="0.9.0",
                                      provenance={"sourceRevision": revision})
                served = {"version": "0.9.0", "provenance.sourceRevision": revision, **changes}
                with served_model(self.model, info_changes=served) as url:
                    evidence = VERIFY.container_evidence(model, url, entry)
                return evidence["overall"], {check["name"]: check for check in evidence["checks"]}

            with mock.patch.object(VERIFY, "REPOSITORY_ROOT", root), \
                    mock.patch.object(VERIFY, "MODEL_ROOT", root / "inference-models"):
                overall, checks = run(released)
                self.assertEqual("PASS", overall, checks)
                overall, checks = run(released, version="1.0.0")
                self.assertEqual("FAIL", checks["runtime-identity"]["status"])
                overall, checks = run(undocumented)
                self.assertEqual("PASS_WITH_SKIPS", overall, checks)
                self.assertIn("NOT CHECKED", checks["report-chain"]["detail"])
                with self.assertRaisesRegex(VERIFY.VerificationError, "git fetch origin"):
                    run("f" * 40)

    def test_model_info_must_carry_the_idle_timeout_and_resources(self):
        for changes in ({"resources": None}, {"resources.idleTimeoutSeconds": 0}, {"resources.peakMemoryMiB": 1}):
            with self.subTest(changes):
                self.assertEqual("FAIL", self.checks(info_changes=changes)["runtime-resources"]["status"])

    def test_the_report_keys_follow_the_manifest_not_the_served_name(self):
        """A misnamed DeepCORO-JEPA must still get the keys study-service adds to DeepCORO-JEPA."""
        jepa = REPOSITORY_ROOT / "inference-models" / "DeepCORO-JEPA"
        own = VERIFY.report_chain.example_result(jepa)
        with served_model(jepa, info_changes={"modelName": "DeepCORO_JEPA"}, accepted_keys=tuple(own)) as url:
            info = VERIFY.report_chain.served_model_info(url)
            with self.assertRaisesRegex(VERIFY.report_chain.ReportChainError, "422"):
                VERIFY.report_chain.check_report(url, info, jepa)

    def test_a_report_declared_without_an_endpoint_or_the_reverse_fails(self):
        self.assertEqual("FAIL", self.checks(info_changes={"capabilities": {}})["report-chain"]["status"])
        with mock.patch.object(VERIFY.report_chain, "has_report_endpoint", return_value=False):
            self.assertEqual("FAIL", self.checks()["report-chain"]["status"])
            static = VERIFY.check_result("report-contract", lambda: VERIFY.validate_report_contract(self.model))
            self.assertEqual("FAIL", static["status"])
            self.assertEqual("SKIP", self.checks(info_changes={"capabilities": {}})["report-chain"]["status"])

    def test_a_container_that_does_not_answer_fails(self):
        checks = VERIFY.served_model_checks(
            self.model, "http://127.0.0.1:9/api", lambda: VERIFY.expected_identity(self.model, None, REVISION))
        self.assertEqual({"FAIL"}, {check["status"] for check in checks})

    def test_image_mode_reports_the_served_checks_without_a_container(self):
        with (
            mock.patch.object(VERIFY, "git_revision", return_value=REVISION),
            mock.patch.object(VERIFY, "run_command"),
        ):
            evidence = VERIFY.image_evidence(self.model, "heartwisehub/deeprv-clip:latest", 1)
        statuses = {check["name"]: check["status"] for check in evidence["checks"]}
        self.assertEqual("FAIL", statuses["report-chain"])
        self.assertEqual("FAIL", statuses["runtime-identity"])

    def test_image_mode_compares_outputs_only_when_the_model_declares_the_block(self):
        def names(manifest=None):
            load = VERIFY.load_json_object
            with (
                mock.patch.object(VERIFY, "git_revision", return_value=REVISION),
                mock.patch.object(VERIFY, "run_command"),
                mock.patch.object(VERIFY, "load_json_object",
                                  side_effect=lambda path: copy.deepcopy(manifest) if manifest else load(path)),
            ):
                evidence = VERIFY.image_evidence(self.model, "heartwisehub/deeprv-clip:latest", 1)
            return {check["name"]: check["status"] for check in evidence["checks"]}

        self.assertNotIn("same-outputs", names())
        manifest = json.loads((self.model / "data" / "model_info.json").read_text(encoding="utf-8"))
        manifest["provenance"]["sameOutputsAs"] = {"version": "1.0.0", "checkedFor": manifest["version"]}
        self.assertEqual("FAIL", names(manifest)["same-outputs"])

    def test_the_served_same_outputs_block_must_be_the_expected_one(self):
        block = {"version": "1.0.0", "checkedFor": "1.0.1"}
        plain = VERIFY.expected_identity(self.model, None, REVISION)
        declared = {**plain, "provenance": {**plain["provenance"], "sameOutputsAs": block}}
        check = VERIFY.report_chain.check_identity
        check(declared, declared)
        for served, expected in ((plain, declared), (declared, plain)):
            with self.assertRaisesRegex(VERIFY.report_chain.ReportChainError, "sameOutputsAs"):
                check(served, expected)

    def test_release_refuses_an_image_whose_report_or_resources_are_wrong(self):
        probe = VERIFY.RELEASE.runtime_probe(self.model)
        with served_model(self.model) as url:
            probe(url)
        for served in ({"accepted_keys": ("predictions",)}, {"info_changes": {"resources.idleTimeoutSeconds": 0}},
                       {"info_changes": {"resources": None}},
                       {"facts_changes": {"input_requirements": {"partial_exam": {"minimum_series": 2}}}}):
            with self.subTest(served), served_model(self.model, **served) as url:
                with self.assertRaises(VERIFY.RELEASE.ReleaseError):
                    probe(url)

    def test_release_refuses_an_image_that_serves_another_start_rule(self):
        """An image built without the model's facts, or with other ones, is not published."""
        clip = REPOSITORY_ROOT / "inference-models" / "CathEF-CLIP"  # declares a partial_exam block
        probe = VERIFY.RELEASE.runtime_probe(clip)
        with served_model(clip) as url:
            probe(url)
        for served in (ABSENT, None, {"partial_exam": {"minimum_series": 1, "eligible_views": ["Left Coronary"]}},
                       {"partial_exam": {"minimum_series": 2}}):
            with self.subTest(served), served_model(clip, facts_changes={"input_requirements": served}) as url:
                with self.assertRaisesRegex(VERIFY.RELEASE.ReleaseError, "input_requirements"):
                    probe(url)

    def test_every_report_model_meets_the_static_report_contract(self):
        for directory in VERIFY.report_chain.report_models():
            with self.subTest(directory.name):
                self.assertIn("predictions", VERIFY.validate_report_contract(directory))


if __name__ == "__main__":
    unittest.main()
