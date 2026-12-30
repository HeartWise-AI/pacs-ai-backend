"""scripts/model_deprecation.py: the one validation of `deprecated`, and its command line for the shell callers."""

import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPOSITORY_ROOT / "scripts" / "model_deprecation.py"
sys.path.insert(0, str(REPOSITORY_ROOT / "scripts"))
import model_deprecation  # noqa: E402

GOOD = {"since": "2026-12-29", "replacedBy": "Newer", "reason": "Replaced by Newer."}
MANIFEST = {"modelId": "Example", "modelName": "Example Model", "version": "1.0.0"}


class ModelDeprecationTests(unittest.TestCase):
    def run_script(self, content, *extra, as_directory=False):
        with tempfile.TemporaryDirectory() as directory:
            data = Path(directory) / "data"
            data.mkdir()
            path = data / "model_info.json"
            if content is not None:
                path.write_text(content if isinstance(content, str) else json.dumps(content), encoding="utf-8")
            return subprocess.run([sys.executable, str(SCRIPT), directory if as_directory else str(path), *extra],
                                  text=True, capture_output=True, check=False)

    def test_entry(self):
        self.assertIsNone(model_deprecation.deprecation_entry(MANIFEST))
        self.assertEqual(GOOD, model_deprecation.deprecation_entry({**MANIFEST, "deprecated": GOOD}))
        for changes in ({"deprecated": None}, {"deprecated": True}, {"deprecated": {}}, {"deprecated": [GOOD]},
                        {"deprecated": {**GOOD, "since": "2026-02-30"}}, {"deprecated": {**GOOD, "since": "20261229"}},
                        {"deprecated": {**GOOD, "replacedBy": "Example Model"}}, {"deprecated": {**GOOD, "replacedBy": "Example"}},
                        {"deprecated": {**GOOD, "reason": ""}}, {"deprecated": {**GOOD, "more": 1}},
                        {"Deprecated": GOOD}, {"isDeprecated": True}, {"deprecation": GOOD}):
            with self.subTest(changes), self.assertRaises(model_deprecation.DeprecationError):
                model_deprecation.deprecation_entry({**MANIFEST, **changes})

    def test_command_line(self):
        current = self.run_script(MANIFEST)
        self.assertEqual((0, "current\n"), (current.returncode, current.stdout))
        self.assertEqual(0, self.run_script(MANIFEST, "--refuse-deprecated", as_directory=True).returncode)
        deprecated = self.run_script({**MANIFEST, "deprecated": GOOD})
        self.assertEqual((0, "deprecated\t2026-12-29\tNewer\n"), (deprecated.returncode, deprecated.stdout))
        refused = self.run_script({**MANIFEST, "deprecated": GOOD}, "--refuse-deprecated")
        self.assertEqual(3, refused.returncode)
        self.assertIn("replaced by Newer", refused.stderr)
        for content in ({**MANIFEST, "deprecated": None}, {**MANIFEST, "Deprecated": GOOD}, {**MANIFEST, "deprecated": {}},
                        "not json", "[]", None):
            for extra in ((), ("--refuse-deprecated",)):
                with self.subTest(content=content, extra=extra):
                    result = self.run_script(content, *extra)
                    self.assertEqual(2, result.returncode, result.stderr)
                    self.assertIn("Invalid model manifest", result.stderr)
                    self.assertEqual("", result.stdout)

    def test_the_models_of_the_repository(self):
        models = REPOSITORY_ROOT / "inference-models"
        self.assertEqual("CathEF-CLIP", model_deprecation.deprecation_of(models / "CATH-EF")["replacedBy"])
        deprecated = [path.parent.parent.name for path in sorted(models.glob("**/data/model_info.json"))
                      if model_deprecation.deprecation_of(path) is not None]
        self.assertEqual(["CATH-EF", "cardio_syntax", "generic"], deprecated)

    def test_every_tool_reads_the_entry_through_this_module(self):
        """No second implementation: the shell script, the workflow and the Python tools call it."""
        scripts = REPOSITORY_ROOT / "scripts"
        deploy = (scripts / "deploy-model.sh").read_text(encoding="utf-8")
        self.assertEqual(2, deploy.count('"$SCRIPT_DIR/model_deprecation.py"'))
        self.assertNotIn('has("deprecated")', deploy)
        workflow = (REPOSITORY_ROOT / ".github" / "workflows" / "publish-model-image.yml").read_text(encoding="utf-8")
        self.assertIn("scripts/model_deprecation.py", workflow)
        for name in ("release-model.py", "validate_catalog_recovery.py"):
            self.assertIn("model_deprecation.deprecation_entry(", (scripts / name).read_text(encoding="utf-8"), name)
        self.assertIn("RELEASE.deprecation_entry(", (scripts / "verify-model.py").read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
