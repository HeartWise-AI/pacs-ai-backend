import contextlib
import io
import json
import subprocess
import sys
import tempfile
import unittest
import urllib.error
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import unpublished_models as check  # noqa: E402

PROVENANCE = {"modelRevision": "a" * 40}


class UnpublishedModelsTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / ".github").mkdir()
        self.mapping = {}

    def model(self, name, **manifest):
        key = f"inference-models/{name}"
        data = self.root / key / "data"
        data.mkdir(parents=True)
        (data / "model_info.json").write_text(json.dumps({"version": "1.1.0", "provenance": PROVENANCE, **manifest}))
        self.mapping[key] = f"heartwisehub/{name.lower()}"
        (self.root / ".github" / "model-image-repositories.json").write_text(
            json.dumps({"schemaVersion": 1, "repositories": self.mapping}))

    def missing(self, *pages, **kwargs):
        return check.missing_models(self.root, exists=lambda path: path in pages, **kwargs)

    def test_published_version_is_not_listed(self):
        self.model("A")
        self.assertEqual([], self.missing("heartwisehub/a", "heartwisehub/a/tags/1.1.0"))

    def test_older_published_version_does_not_count(self):
        self.model("A")
        found = self.missing("heartwisehub/a", "heartwisehub/a/tags/1.0.0")
        self.assertEqual([("inference-models/A", "heartwisehub/a", "1.1.0", "")], [tuple(item) for item in found])

    def test_deprecated_model_is_left_out(self):
        self.model("A", deprecated={"since": "2026-12-22", "replacedBy": "B", "reason": "Replaced."})
        self.assertEqual([], self.missing())

    def test_missing_hub_repository_and_missing_provenance_are_blocked(self):
        self.model("A")
        self.model("B", provenance=None)
        found = self.missing("heartwisehub/b")
        self.assertIn("Docker Hub repository", found[0].blocked)
        self.assertIn("provenance", found[1].blocked)

    def test_model_without_a_repository_entry_is_listed_as_blocked(self):
        self.model("A")
        self.model("Local", releaseChannel="local")
        self.model("New")
        del self.mapping["inference-models/New"], self.mapping["inference-models/Local"]
        (self.root / ".github" / "model-image-repositories.json").write_text(
            json.dumps({"schemaVersion": 1, "repositories": self.mapping}))
        found = self.missing("heartwisehub/a", "heartwisehub/a/tags/1.1.0")
        self.assertEqual(["inference-models/New"], [item.directory for item in found])
        self.assertIn("model-image-repositories.json", found[0].blocked)

    def test_hub_404_is_missing(self):
        error = urllib.error.HTTPError("url", 404, "Not found", {}, None)
        with mock.patch.object(check.urllib.request, "urlopen", side_effect=error):
            self.assertFalse(check.hub_has("heartwisehub/a"))

    def test_changed_since_limits_the_check(self):
        with mock.patch.object(check, "changed_directories", return_value={"inference-models/A"}), \
                mock.patch.object(check, "missing_models", return_value=[]) as missing:
            check.main(["--changed-since", "abc"])
        self.assertEqual({"inference-models/A"}, missing.call_args.kwargs["only"])

    def test_only_limits_the_models(self):
        self.model("A")
        self.model("B")
        self.assertEqual(["inference-models/B"], [item.directory for item in self.missing(only={"inference-models/B"})])

    def test_registry_error_is_not_read_as_missing(self):
        error = urllib.error.HTTPError("url", 429, "Too many requests", {}, None)
        with mock.patch.object(check.urllib.request, "urlopen", side_effect=error), self.assertRaises(urllib.error.HTTPError):
            check.hub_has("heartwisehub/a")

    def test_main_reports_a_failed_check_apart_from_a_missing_image(self):
        for outcome, code in ((OSError("offline"), 2), ([check.Missing("d", "r", "1", "")], 3), ([], 0)):
            with self.subTest(code=code), contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                effect = {"side_effect": outcome} if isinstance(outcome, Exception) else {"return_value": outcome}
                with mock.patch.object(check, "missing_models", **effect):
                    self.assertEqual(code, check.main([]))

    def test_directories_leaves_blocked_models_out(self):
        rows = [check.Missing("inference-models/A", "r", "1", ""), check.Missing("inference-models/B", "r", "1", "no")]
        out = io.StringIO()
        with mock.patch.object(check, "missing_models", return_value=rows), contextlib.redirect_stdout(out):
            check.main(["--directories"])
        self.assertEqual("inference-models/A\n", out.getvalue())

    def test_changed_directories_reads_manifests_only(self):
        self.model("A")
        self.model("B")
        git = ["git", "-C", str(self.root), "-c", "user.name=t", "-c", "user.email=t@example.com"]
        for command in (["init", "-q"], ["add", "-A"], ["commit", "-qm", "1"]):
            subprocess.run([*git, *command], check=True)
        base = subprocess.run([*git, "rev-parse", "HEAD"], check=True, capture_output=True, text=True).stdout.strip()
        (self.root / "inference-models/A/data/model_info.json").write_text("{}")
        (self.root / "inference-models/B/README.md").write_text("text")
        for command in (["add", "-A"], ["commit", "-qm", "2"]):
            subprocess.run([*git, *command], check=True)
        self.assertEqual({"inference-models/A"}, check.changed_directories(self.root, base))


if __name__ == "__main__":
    unittest.main()
