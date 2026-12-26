"""scripts/count_stored_echo.py prints counts and nothing of its input. Invented results only (no PHI).

Needs the libraries of the EchoAlign image; skipped elsewhere."""
import copy
import importlib.util
import json
import os
import re
import subprocess
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
MODELS = ROOT / "inference-models"
SECRET = "SECRET^NAME 1.2.840.99999.1"


@unittest.skipUnless(all(importlib.util.find_spec(name) for name in ("fastapi", "torch", "pydicom")), "needs the EchoAlign image")
class CountStoredEcho(unittest.TestCase):
    def count(self, lines):
        env = {**os.environ, "PYTHONDONTWRITEBYTECODE": "1", "PYTHONPATH": f"{MODELS / 'EchoAlign'}:{MODELS / 'PanEcho'}"}
        done = subprocess.run([sys.executable, str(ROOT / "scripts/count_stored_echo.py")], input="\n".join(lines).encode(),
                              capture_output=True, cwd=MODELS / "EchoAlign", env=env, check=True)
        self.assertEqual(done.stderr, b"")
        return done.stdout.decode()

    def stored(self, version):
        cases = json.loads((MODELS / f"EchoAlign/tests/fixtures/stored_reports_{version}.json").read_text(encoding="utf-8"))
        return [case["payload"]["result"] for case in cases]

    def test_counts_and_nothing_else(self):
        lines, total = [], 0
        for version in ("0.1.10", "0.1.11", "0.1.12"):
            for result in self.stored(version):
                lines.append(json.dumps({"model": "EchoAlign", "version": version, "result": result}))
                total += 1
        damaged = copy.deepcopy(self.stored("0.1.12")[0])
        damaged["structuredReport"][SECRET] = SECRET
        damaged["structuredReport"]["sections"][0]["measured"] = [{"label": SECRET}]
        lines += [json.dumps({"model": "EchoAlign", "version": SECRET, "result": damaged}), json.dumps({"model": SECRET, "version": "1", "result": {}}),
                  json.dumps({"model": "PanEcho", "version": "1.3.2", "result": {"structuredReport": {SECRET: 1}, SECRET: SECRET}}),
                  json.dumps({"model": "PanEcho", "version": "1.3.2", "result": SECRET}), SECRET]
        said = self.count(lines)
        self.assertNotIn("SECRET", said)
        self.assertNotIn("1.2.840", said)
        self.assertIn("lines that are not such an object: 2", said)
        self.assertEqual(sum(int(n) for n in re.findall(r"total (\d+)", said)), total + 3)
        for path in ("stored page", "rebuilt"):
            self.assertEqual(sum(int(n) for n in re.findall(rf"^  {path} +(\d+)  ", said, re.MULTILINE)), total + 3)
        self.assertIn("refused (422): a measured row is malformed", said)
        self.assertNotIn("NEW", said)

    def test_not_assessed_as_stored_and_newly_not_assessed(self):
        """A study that was skipped, an error of the model and outputs that are refused today are told apart."""
        skip = {"skipReason": "TEE_NOT_SUPPORTED", "skipMessage": "Not run: transesophageal echo (TEE) is not supported", "allHeads": {}, "keyHeads": {},
                "summary": {}, "clipsUsed": 0}
        old = {"predictions": skip, "diagnosis": "[Research use only] " + skip["skipMessage"]}  # 0.1.7
        ran = {key: value for key, value in self.stored("0.1.12")[0].items() if key not in ("structuredReport", "reportNotAssessed")}
        wrong = {**ran, "predictions": {**ran["predictions"], "allHeads": {SECRET: {"value": SECRET}}}}
        failed = {"predictions": {}, "diagnosis": "Error in _run_inference"}
        said = self.count(json.dumps({"model": model, "version": "1.1.1", "result": result}) for model, result in (
            ("EchoAlign", old), ("EchoAlign", {**old, "diagnosis": SECRET}), ("EchoAlign", {**old, "predictions": {**skip, "skipReason": SECRET}}),
            ("EchoAlign", wrong), ("PanEcho", failed), ("PanEcho", {"predictions": {SECRET: 1}, "diagnosis": "{}"})))
        self.assertNotIn("SECRET", said)
        for line in (r"stored page +1  opens: no stored report to compare with", r"rebuilt +1  no stored report to compare with, study skipped as stored",
                     r"rebuilt +2  NEWLY not assessed: study skipped as stored, but its reason is refused",
                     r"stored page +1  opens: NEWLY not assessed: \d+ outputs missing or contradicted",
                     r"stored page +1  no stored report: error of the model", r"rebuilt +1  not assessed, as stored: error of the model",
                     r"stored page +1  no stored report: outputs without a report", r"rebuilt +1  NEWLY not assessed: \d+ outputs"):
            self.assertRegex(said, line)

    def test_the_pressure_row_and_the_histograms(self):
        lines = []
        for value in (12.0, 45.9, 46.0, 71.0, 120.0):
            result = {key: value for key, value in copy.deepcopy(self.stored("0.1.12")[0]).items() if key not in ("structuredReport", "reportNotAssessed")}
            for heads in ("allHeads", "keyHeads"):
                if "pa_pressure" in result["predictions"][heads]:
                    result["predictions"][heads]["pa_pressure"]["value"] = value
            lines.append(json.dumps({"model": "EchoAlign", "version": "0.1.12", "result": result}))
        said = self.count(lines)
        self.assertRegex(said, r"pa_pressure +2  below 46 mmHg")
        self.assertRegex(said, r"pa_pressure +3  46 mmHg or more, the ONLY reason")
        self.assertIn("pa_pressure (mmHg): below 0: 0; 0 to 10: 0; 10 to 20: 1; 20 to 30: 0; 30 to 40: 0; 40 to 50: 2; 50 to 60: 0; 60 to 70: 0; "
                      "70 to 80: 1; 80 to 90: 0; 90 to 100: 0; 100 or more: 1; no number: 0", said)
        histograms = [line for line in said.splitlines() if line.startswith("histogram")]
        self.assertEqual(len(histograms), 4)
        for line in histograms:
            self.assertEqual(sum(int(n) for n in re.findall(r": (\d+)(?:;|$)", line)), 5)


if __name__ == "__main__":
    unittest.main()
