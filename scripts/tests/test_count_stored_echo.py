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
# What a stored report without a finding has, as far as the script reads it.
REPORT = {"conclusion": [], "noAbnormality": True, "noAbnormalityText": {"en": "No significant abnormality detected (AI only)",
                                                                         "fr": "Aucune anomalie significative détectée (IA seule)"}}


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

    def test_the_note_under_the_findings_is_a_text_of_the_conclusion(self):
        spec = importlib.util.spec_from_file_location("count_stored_echo", ROOT / "scripts/count_stored_echo.py")
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        page = ('<ul><li>no</li></ul><section id="conclusion"><ul><li>MR &gt; 1</li></ul><p><em>Note</em></p>'
                '<ul lang="fr"><li>IM</li></ul><p lang="fr"><em>Remarque</em></p></section>')
        self.assertEqual(module.page_lines(page)[0], ["MR > 1", "Note", "IM", "Remarque"])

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

    def test_a_value_that_no_patient_can_have_is_counted_as_the_page_draws_it(self):
        """A report of 0.1.11 to 0.1.13 that said "no abnormality" beside it."""
        lines = []
        for version, name in (("0.1.13", "stored_reports_0.1.13"), ("0.1.12", "stored_reports_0.1.12")):
            cases = json.loads((MODELS / f"EchoAlign/tests/fixtures/{name}.json").read_text(encoding="utf-8"))
            results = [case["result"] if "result" in case else case["payload"]["result"] for case in cases]
            normal = next(result for result in results if (result.get("structuredReport") or {}).get("noAbnormality") and result["structuredReport"]["hasMeasured"])
            for value, unit, measured in ((-180.0, "ms", "E-Wave Deceleration Time"), (0.0, "%", "Other"), (180.0, "ms", "E-Wave Deceleration Time")):
                result = copy.deepcopy(normal)
                rows = next(section for section in result["structuredReport"]["sections"] if section["id"] == "lv")["measured"]
                rows.insert(0, {"label": measured, "site": "Left Ventricle", "measurement": measured, "value": value, "unit": unit,
                                "display": f"{value:.0f} {unit}"})
                lines.append(json.dumps({"model": "EchoAlign", "version": version, "result": result}))
        said = self.count(lines)
        for path in ("stored page", "rebuilt"):
            for cause in ("impossible value", "sign not verified"):
                self.assertEqual(len(re.findall(rf"{path} +1  (?:opens: )?lost 'no abnormality': {cause}", said)), 2, said)

    def test_the_reports_with_a_named_value_are_counted_by_version(self):
        """Before 0.1.11 too: a 0 that only its label calls regurgitant is not verified, a negative gradient is impossible."""
        rows = [{"label": "Effective Orifice Area (Flow Convergence, Regurgitant Flow)", "site": "Mitral Valve", "measurement": "Effective Orifice Area",
                 "value": 0.0, "unit": "cm²", "display": "0.00 cm²"},
                {"label": "Tricuspid Valve peak Gradient (Regurgitant Flow, Doppler Pulsed Wave)", "site": "Tricuspid Valve", "measurement": "Peak Gradient",
                 "value": -5.0, "unit": "mmHg", "display": "-5 mmHg"}]
        lines = []
        for version in ("0.1.10", "0.1.11", "0.1.12"):
            normal = next(result for result in self.stored(version) if (result.get("structuredReport") or {}).get("noAbnormality") is True)
            for row in rows:
                result = copy.deepcopy(normal)
                report = result["structuredReport"]
                report["hasMeasured"] = True
                report["sections"][0]["measured"].insert(0, row)
                lines.append(json.dumps({"model": "EchoAlign", "version": version, "result": result}))
        said = self.count(lines)
        for part in re.split(r"(?=^EchoAlign )", said, flags=re.MULTILINE)[1:4]:
            for key in ("impossibleValues", "uncertainValues"):
                self.assertRegex(part, rf"named values +1  rebuilt: {key}\n")
                self.assertRegex(part, rf"named values +1  rebuilt: {key}, stored as 'no abnormality'\n")

    def test_not_assessed_as_stored_and_newly_not_assessed(self):
        """A study that was skipped, an error of the model and outputs that are refused today are told apart."""
        skip = {"skipReason": "TEE_NOT_SUPPORTED", "skipMessage": "Not run: transesophageal echo (TEE) is not supported", "allHeads": {}, "keyHeads": {},
                "summary": {}, "clipsUsed": 0}
        old = {"predictions": skip, "diagnosis": "[Research use only] " + skip["skipMessage"]}  # 0.1.7
        ran = {key: value for key, value in self.stored("0.1.12")[0].items() if key not in ("structuredReport", "reportNotAssessed")}
        wrong = {**ran, "predictions": {**ran["predictions"], "allHeads": {SECRET: {"value": SECRET}}}}
        heads = ran["predictions"]["allHeads"]
        fewer = {**ran, "predictions": {**ran["predictions"], "allHeads": {key: heads[key] for key in list(heads)[:1]}}}
        failed = {"predictions": {}, "diagnosis": "Error in _run_inference"}
        said = self.count(json.dumps({"model": model, "version": "1.1.1", "result": result}) for model, result in (
            ("EchoAlign", old), ("EchoAlign", {**old, "diagnosis": SECRET}), ("EchoAlign", {**old, "predictions": {**skip, "skipReason": SECRET}}),
            ("EchoAlign", wrong), ("EchoAlign", fewer), ("PanEcho", failed), ("PanEcho", {"predictions": {SECRET: 1}, "diagnosis": "{}"})))
        self.assertNotIn("SECRET", said)
        for line in (r"stored page +1  opens: no stored report to compare with", r"rebuilt +1  no stored report to compare with, study skipped as stored",
                     r"rebuilt +2  NEWLY not assessed: study skipped as stored, but its reason is refused",
                     r"stored page +1  refused \(422\): an output that is not of the model",
                     r"stored page +1  opens: NEWLY not assessed: \d+ outputs missing or contradicted",
                     r"stored page +1  no stored report: error of the model", r"rebuilt +1  not assessed, as stored: error of the model",
                     r"stored page +1  no stored report: outputs without a report", r"rebuilt +1  NEWLY not assessed: \d+ outputs"):
            self.assertRegex(said, line)

    def invented(self):
        from importlib.util import module_from_spec, spec_from_file_location
        spec = spec_from_file_location("invented_result", MODELS / "PanEcho/tests/invented_result.py")
        invented = module_from_spec(spec)
        sys.path[:0] = [str(MODELS / "PanEcho/tests"), str(MODELS / "PanEcho")]
        try:
            spec.loader.exec_module(invented)
        finally:
            del sys.path[:2]
        return invented

    def test_the_outputs_of_every_result_are_drawn_without_a_report_too(self):
        """As the endpoint draws a reportNotAssessed: with every output of the release, and refused with one of another model."""
        lines, drawn = [], 0
        for version in ("0.1.10", "0.1.11", "0.1.12"):
            for result in self.stored(version):
                heads = result["predictions"].get("allHeads")
                if heads:
                    drawn += 1
                    heads.update({key: {"type": "classification", "probability": 0.1, "threshold": 0.5, "called": False}
                                  for key in ("lv_systolic_dysfunction", "study_quality")})
                lines.append(json.dumps({"model": "EchoAlign", "version": "0.1.12", "result": result}))
        foreign = copy.deepcopy(self.stored("0.1.12")[0])
        foreign["predictions"]["allHeads"][SECRET] = {"value": 1}
        lines.append(json.dumps({"model": "EchoAlign", "version": "0.1.12", "result": foreign}))
        cases = json.loads((MODELS / "PanEcho/tests/fixtures/stored_reports_1.3.3.json").read_text(encoding="utf-8"))
        lines += [json.dumps({"model": "PanEcho", "version": "1.3.3", "result": case["result"]}) for case in cases]
        said = self.count(lines)
        self.assertNotIn("SECRET", said)
        self.assertRegex(said, rf"render route +{drawn}  without a report: opens\n")
        self.assertRegex(said, r"render route +1  without a report: refused \(422\): an output that is not of the model\n")
        self.assertRegex(said, rf"render route +{len(cases)}  report: opens\n")
        self.assertRegex(said, rf"render route +{len(cases)}  without a report: opens\n")

    def test_the_classes_of_the_model_and_the_units(self):
        """Also: a finding that a measured value overrules is no doubtful normal class."""
        invented = self.invented()

        def row(name, value, unit, site="Left Ventricle"):
            return {"label": name, "site": site, "measurement": name, "value": value, "unit": unit, "display": "x"}

        lines = []
        size = "Left Ventricle Internal End Diastolic Dimension"
        for changed, rows in (({}, []), ({"Global longitudinal strain": 15.0}, []), ({"Global longitudinal strain": 15.0, "Tricuspid valve peak gradient": 33.0, "LA volume": 60.0}, []),
                              ({"LV size": [0.7, 0.2, 0.1]}, [row(size, 4.8, "cm")]), ({"LV size": [0.35, 0.2, 0.45]}, [row(size, 4.8, "cm")]),
                              ({}, [row(size, 4.8, "cm"), row("Other", 1.0, "g/m2"), row("Other", 1.0, SECRET), row("Other", 1.0, ""), row("E/A", 1.0, "")]),
                              ({}, [row(size, 48.0, "mm")])):
            result = invented.stored_result(**changed)
            result["structuredReport"] = {**json.loads(json.dumps(REPORT)), "sections": [{"id": "lv", "measured": rows, "ai": [], "notes": []}],
                                          "hasMeasured": bool(rows), "conclusionSources": {"measured": bool(rows), "ai": True}, "thresholdsVersion": "2026-12-25.1"}
            lines.append(json.dumps({"model": "PanEcho", "version": "1.3.2", "result": result}))
        said = self.count(lines)
        self.assertNotIn("SECRET", said)
        for line in (r"model class +2  a row, the ONLY reason", r"model class +1    of these, with: Global longitudinal strain, Mildly Abnormal \(alone\)\n",
                     r"model class +1    of these, with: Tricuspid valve peak gradient, Abnormal\n", r"rebuilt +2  lost 'no abnormality': abnormalClass\n",
                     r"rebuilt +1  lost 'no abnormality': AI result overruled by a measured value\n",
                     r"rebuilt +1  lost 'no abnormality': doubtfulNormal \+ AI result overruled by a measured value\n",
                     r"units +1  a row that is only shown, unit not known: another one \(said 'no abnormality'\)", r"units +1  a row that is only shown, unit not known: none",
                     r"units +1  lvidd in another unit: mm ", r"units +2  every unit is read"):
            self.assertRegex(said, line)
        self.assertNotIn("LA volume", said)  # its cut-off is not indexed: the row is not highlighted

    def test_the_pressure_row_and_the_histograms(self):
        invented = self.invented()
        key = "Right ventricular (RV) systolic pressure"
        normal = invented.stored_result()
        cases = [invented.stored_result(**{key: value}) for value in (12.0, 45.94, 46.0, 71.0, 120.0)]
        cases.append(invented.stored_result(**{key: 55.0, "Left ventricular (LV) ejection fraction": 25.0}))
        for case in cases:  # stored by a version that did not highlight the row
            case["structuredReport"] = {**json.loads(json.dumps(REPORT)), "sections": []}
        said = self.count([json.dumps({"model": "PanEcho", "version": "1.1.5", "result": case}) for case in [normal, *cases]])
        self.assertRegex(said, r"RV pressure +3  below 46 mmHg")
        self.assertRegex(said, r"RV pressure +3  46 mmHg or more, the ONLY reason")
        self.assertRegex(said, r"RV pressure +1  46 mmHg or more, beside a finding line")
        self.assertRegex(said, r"rebuilt +3  lost 'no abnormality': rvPressureBand\n")
        self.assertRegex(said, r"rebuilt +1  lost 'no abnormality': abnormalClass\n")
        line = next(line for line in said.splitlines() if line.startswith("histogram PanEcho 1.1.5 " + key))
        for some in ("10 to 15: 1;", "45 to 50: 2;", "55 to 60: 1;", "70 to 75: 1;", "90 or more: 1;"):
            self.assertIn(some, line)
        said = self.count(json.dumps({"model": "EchoAlign", "version": "0.1.12", "result": result}) for result in self.stored("0.1.12")[:1])
        histograms = [line for line in said.splitlines() if line.startswith("histogram EchoAlign 0.1.12")]
        meta = json.loads((MODELS / "PanEcho/data/echo_report_thresholds.json").read_text(encoding="utf-8"))
        numbers = {row["key"] for row in meta["aiDisplay"]["EchoAlign"] if row.get("unit")} | {"transaortic_peak_velocity"}
        self.assertEqual({line.split()[3] for line in histograms}, numbers)
        for line in histograms:
            self.assertEqual(sum(int(n) for n in re.findall(r": (\d+)(?:;|$)", line)), 1)


if __name__ == "__main__":
    unittest.main()
