"""What the platform stores must be what the model's report endpoint accepts.

On 2026-12-19 study-service began to add a `qc` key to stored results. The models refuse keys they did not
write, so the reports of CathEF-CLIP and DeepRV-CLIP answered 422 for four days (#896). For every model that
serves /inference/render-report, these tests run its own predict code (no weights, see report_chain_worker.py),
add the platform's keys, apply the api-pacs filter and ask the model for the report.

The filter itself is Go: api-pacs report_chain_test.go holds it to the same cases and the same examples.
"""

import json
import os
import subprocess
import sys
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPOSITORY_ROOT / "scripts"))

import report_chain  # noqa: E402

WORKER = Path(__file__).resolve().parent / "report_chain_worker.py"


def run_worker(directory: Path) -> dict:
    completed = subprocess.run(
        [sys.executable, str(WORKER), str(directory)], capture_output=True, text=True, timeout=300, check=False,
        env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
    )
    try:
        answer = json.loads(completed.stdout)
    except ValueError:
        answer = {"error": f"worker exited with {completed.returncode}"}
    if "error" in answer:
        answer["log"] = completed.stderr[-3000:]
    return answer


class ReportChainTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.models = report_chain.report_models()
        with ThreadPoolExecutor(max_workers=4) as pool:
            cls.outcomes = dict(zip(cls.models, pool.map(run_worker, cls.models)))

    def for_each_model(self, check):
        for directory, outcome in self.outcomes.items():
            with self.subTest(model=directory.relative_to(report_chain.MODEL_ROOT).as_posix()):
                self.assertNotIn("error", outcome, outcome.get("log"))
                check(outcome)

    def test_models_with_a_report_endpoint_are_found(self):
        names = {path.name for path in self.models}
        self.assertLessEqual({"CathEF-CLIP", "DeepRV-CLIP", "DeepCORO-JEPA", "EchoAlign", "clinical"}, names)

    def test_model_info_declares_the_report_endpoint(self):
        """api-pacs calls render-report only for models that declare it."""
        self.for_each_model(lambda outcome: self.assertTrue(
            outcome["renderReport"], "/inference/model-info: capabilities.renderReport must be true"))

    def test_the_declaration_and_the_endpoint_agree_in_every_model(self):
        """Also in the models that no other test here sees, because no endpoint was found in main.py."""
        manifests = sorted(report_chain.MODEL_ROOT.rglob("data/model_info.json"))
        self.assertGreater(len(manifests), len(self.models))
        for path in manifests:
            with self.subTest(path.parent.parent.name):
                report_chain.require_endpoint_and_declaration_agree(
                    path.parent.parent, json.loads(path.read_text(encoding="utf-8")), "data/model_info.json")

    def test_a_documented_example_is_what_predict_writes(self):
        self.for_each_model(lambda outcome: self.assertTrue(
            any(sample["isWhatPredictWrites"] for sample in outcome["samples"].values()),
            "no result example in docs/openapi.json equals what this model's predict code writes"))

    def test_the_report_accepts_what_predict_writes(self):
        def check(outcome):
            for name, sample in outcome["samples"].items():
                self.assertEqual(200, sample["bare"]["status"], f"{name}: {sample['bare']['message']}")
                self.assertTrue(sample["bare"]["html"], name)
        self.for_each_model(check)

    def test_the_report_accepts_what_the_platform_stores(self):
        """predict -> keys added by study-service -> api-pacs filter -> render-report."""
        def check(outcome):
            for name, sample in outcome["samples"].items():
                self.assertEqual(200, sample["chain"]["status"], f"{name}: {sample['chain']['message']}")
                self.assertEqual(sample["bare"]["html"], sample["chain"]["html"], name)
        self.for_each_model(check)

    def test_predict_never_writes_a_platform_key(self):
        """study-service would overwrite it, or api-pacs remove it."""
        platform = {entry["key"] for entry in report_chain.contract()["keys"]}

        def check(outcome):
            for name, sample in outcome["samples"].items():
                self.assertFalse(platform.intersection(sample["keys"]), name)
        self.for_each_model(check)


class PlatformKeysTest(unittest.TestCase):
    def test_filter_cases(self):
        for case in report_chain.contract()["filterCases"]:
            with self.subTest(case["name"]):
                self.assertEqual(case["sent"], report_chain.sent_to_model(case["stored"]))

    def test_every_platform_key_has_a_known_treatment(self):
        for entry in report_chain.contract()["keys"]:
            with self.subTest(entry["key"]):
                self.assertIn(entry["apiPacs"], ("removed", "forwarded"))
                sent = report_chain.sent_to_model({"predictions": {}, entry["key"]: entry["example"]})
                self.assertEqual(entry["apiPacs"] == "forwarded", entry["key"] in sent)


if __name__ == "__main__":
    unittest.main()
