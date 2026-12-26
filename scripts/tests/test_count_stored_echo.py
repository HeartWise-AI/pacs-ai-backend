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


if __name__ == "__main__":
    unittest.main()
