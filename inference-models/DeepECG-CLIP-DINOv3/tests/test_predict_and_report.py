"""/inference/predict end to end without weights, and /inference/render-report of its stored results."""
from __future__ import annotations

import base64
import copy
import json
import math
import os
import random
import sys
from pathlib import Path

import pytest
import torch
from fastapi.testclient import TestClient

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import ecg_fixtures as fx  # noqa: E402
import probe_fixtures as pf  # noqa: E402
from logic import CustomPredictionService, HeadSpec, head_registry, read_calibration  # noqa: E402
from models.probes import discover_probes  # noqa: E402
from report_input import NO_ECG_HTML, NO_ECG_RESULT  # noqa: E402

FIELDS = {"id", "head", "label", "description", "task", "kind", "probability", "threshold", "positive",
          "applicable", "applicableWhen", "called", "possibleThreshold", "thresholdSet", "calibration"}
ACO_T = 0.05062838


@pytest.fixture(scope="module")
def client():
    cwd = os.getcwd()
    os.chdir(ROOT)
    try:
        import main
    finally:
        os.chdir(cwd)
    return TestClient(main.app)


class FakeClassifiers(torch.nn.Module):
    """Stands in for SharedTrunkClassifiers: fixed logits, features derived from the input."""

    def __init__(self, logits: dict[str, float]):
        super().__init__()
        self.anchor = torch.nn.Parameter(torch.zeros(1))
        self.logits = logits
        self.seen = None

    def forward(self, x, frozen_features=False):
        self.seen = x
        logits = {k: torch.tensor([[v]]) for k, v in self.logits.items()}
        return logits, (x.mean(dim=(2, 3)).repeat(1, 512) if frozen_features else None)


@pytest.fixture
def served(monkeypatch, tmp_path):
    """A loaded service with the fine-tuned aco head and three synthetic probe heads."""
    pf.standard_heads(tmp_path)
    probes = discover_probes(tmp_path, pf.FROZEN_SHA256)
    fake = FakeClassifiers({"aco": 0.0})
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "probes", probes)
    calibration = read_calibration(str(pf.write_calibration(tmp_path / "ecg77_thresholds.json")))
    monkeypatch.setattr(CustomPredictionService, "_registry", head_registry(probes, calibration), raising=False)
    monkeypatch.setattr(CustomPredictionService, "preprocessing", pf.ENCODER_CONFIG["preprocessing"], raising=False)
    monkeypatch.setitem(CustomPredictionService.models, "classifiers", fake)
    return fake


def _logit(p: float) -> float:
    return math.log(p / (1 - p))


def _waveform_request(mode: str, **extra) -> dict:
    ds = fx.waveform_dicom(fx.synthetic_counts())
    b64 = base64.b64encode(fx.dicom_bytes(ds)).decode()
    return {"outputMode": mode, "seriesInstanceImages": {"1": {"1": b64}}, **extra}


def test_one_ecg_returns_every_head_self_described(client, served):
    served.logits.update(aco=_logit(0.4))
    body = client.post("/inference/predict", json=_waveform_request("JSON")).json()
    assert body["success"], body
    data = body["data"]
    heads = data["predictions"]["heads"]
    ids = [h["id"] for h in heads]
    assert ids == ["aco", *pf.PATTERNS, "LVEF<=40", "SHD"]
    assert all(set(h) == FIELDS for h in heads)
    aco = heads[0]
    assert aco["probability"] == 0.4 and aco["threshold"] == ACO_T and aco["positive"] is True
    assert aco["applicable"] is True and aco["applicableWhen"] is None
    patterns = [h for h in heads if h["head"] == "ecg77_clean"]
    assert len(patterns) == 77
    assert all(h["task"] == "multilabel" for h in patterns)
    calibrated = [h for h in patterns if h["id"] not in pf.TOO_FEW and h["id"] != pf.NO_BAND]
    assert all(h["threshold"] == 0.5 and h["possibleThreshold"] == 0.3 and h["thresholdSet"] == "rendered"
               and h["calibration"] == "calibrated" and h["called"] in ("present", "possible", "not called")
               and h["positive"] is (h["called"] == "present") for h in calibrated)
    too_few = [h for h in patterns if h["id"] in pf.TOO_FEW]
    assert [h["id"] for h in too_few] == pf.TOO_FEW
    assert all(h["threshold"] is None and h["positive"] is None and h["called"] is None
               and h["possibleThreshold"] is None and h["thresholdSet"] is None
               and h["calibration"] == "too few to calibrate" for h in too_few)
    others = [h for h in heads if h["head"] != "ecg77_clean"]
    assert all(h["called"] is None and h["thresholdSet"] is None and h["calibration"] is None for h in others)
    assert next(h for h in heads if h["id"] == "LVEF<=40")["threshold"] == 0.2   # probe cutoffs unchanged
    assert next(h for h in heads if h["id"] == "SHD")["kind"] == "linear-probe"
    assert data["predictions"]["input"]["source"] == "waveform"
    assert "occlusion suspected" in data["diagnosis"]
    assert not any(word in json.dumps(data) for word in ("acco", "ACCO", "AICO"))
    assert served.seen.shape == (1, 3, 448, 896)   # the page went through the training preprocessing


def test_acco_vs_aico_is_not_served(client, served):
    """Removed in 1.4.0 (owner's decision): never returned, and asking for it is an unknown head."""
    served.logits.update(aco=_logit(0.6))
    for mode in ("JSON", "HTML"):
        data = client.post("/inference/predict", json=_waveform_request(mode)).json()["data"]
        text = json.dumps(data) if mode == "JSON" else base64.b64decode(data["htmlBase64"]).decode()
        assert not any(word in text for word in ("acco", "ACCO", "AICO"))
    bad = client.post("/inference/predict", json=_waveform_request("JSON", additionalMetadata={"heads": ["acco_vs_aico"]}))
    assert bad.status_code == 500 and "Unknown head(s): acco_vs_aico" in bad.json()["message"]
    assert "acco_vs_aico" not in {h.id for h in CustomPredictionService.registry()}


def test_a_gated_output_is_not_interpreted_when_its_parent_is_negative(client, served, monkeypatch):
    """applicableWhen stays supported for heads of class_mapping.json (none is gated now)."""
    gated = HeadSpec("SHD", "shd_clean", "SHD", "", "binary", "linear-probe", 0.1, applies_when="aco")
    registry = [gated if s.id == "SHD" else s for s in CustomPredictionService.registry()]
    monkeypatch.setattr(CustomPredictionService, "_registry", registry, raising=False)
    served.logits.update(aco=_logit(0.01))
    heads = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]["predictions"]["heads"]
    shd = next(h for h in heads if h["id"] == "SHD")
    assert shd["applicable"] is False and shd["positive"] is None and shd["applicableWhen"] == "aco"
    request = _waveform_request("JSON", additionalMetadata={"heads": ["SHD"]})
    heads = client.post("/inference/predict", json=request).json()["data"]["predictions"]["heads"]
    assert [h["id"] for h in heads] == ["aco", "SHD"]


def test_heads_filter_returns_only_the_named_heads_and_their_parents(client, served):
    request = _waveform_request("JSON", additionalMetadata={"heads": ["SHD", "ecg77_clean"]})
    heads = client.post("/inference/predict", json=request).json()["data"]["predictions"]["heads"]
    assert [h["id"] for h in heads] == [*pf.PATTERNS, "SHD"]
    bad = client.post("/inference/predict", json=_waveform_request("JSON", additionalMetadata={"heads": ["nope"]}))
    assert bad.status_code == 500 and "Unknown head" in bad.json()["message"]


def test_one_output_of_a_multiclass_probe_renders_from_its_stored_result(client, served, tmp_path, monkeypatch):
    """Selecting a single output of a softmax (3-class) probe: no flag depends on the unreturned sibling
    probabilities (the bank's 3-class head is probability-only; a14aaff5 dropped the sibling argmax that
    raised KeyError), so render-report redraws the stored result."""
    outputs = ["rest", "probable HCM", "confirmed HCM"]   # names the bank requires for this head
    pf.write_head(tmp_path / "mc", "hcm_3class_clean", outputs, {}, activation="softmax")   # probabilities only
    probes = [*CustomPredictionService.probes, *discover_probes(tmp_path / "mc", pf.FROZEN_SHA256)]
    monkeypatch.setattr(CustomPredictionService, "probes", probes)
    calibration = read_calibration(str(tmp_path / "ecg77_thresholds.json"))   # written by the served fixture
    monkeypatch.setattr(CustomPredictionService, "_registry", head_registry(probes, calibration), raising=False)
    for wanted in (["rest"], ["probable HCM"]):
        extra = {"additionalMetadata": {"heads": wanted}}
        stored = client.post("/inference/predict", json=_waveform_request("JSON", **extra)).json()["data"]
        assert [h["id"] for h in stored["predictions"]["heads"]] == wanted
        html = client.post("/inference/predict", json=_waveform_request("HTML", **extra)).json()["data"]["htmlBase64"]
        rendered = client.post("/inference/render-report", json={"result": json.loads(json.dumps(stored))})
        assert rendered.status_code == 200, rendered.json()
        assert rendered.json()["data"]["htmlBase64"] == html


def test_no_readable_ecg_gives_the_no_ecg_answer(client, served):
    ds = fx.image_dicom(__import__("numpy").zeros((4, 4, 4), dtype="uint8")[..., 0])
    ds.NumberOfFrames = 2   # a cine object is not an ECG page
    request = {"outputMode": "JSON", "seriesInstanceImages": {"1": {"1": base64.b64encode(fx.dicom_bytes(ds)).decode()}}}
    data = client.post("/inference/predict", json=request).json()["data"]
    assert data == NO_ECG_RESULT
    html = client.post("/inference/predict", json={**request, "outputMode": "HTML"}).json()["data"]["htmlBase64"]
    assert base64.b64decode(html).decode() == NO_ECG_HTML
    assert client.post("/inference/render-report", json={"result": data}).status_code == 200


@pytest.mark.parametrize("aco", [0.4, 0.01, ACO_T, ACO_T - 1e-9, 0.050649, 0.99999])
def test_render_report_equals_html_mode_predict(client, served, aco):
    served.logits.update(aco=_logit(aco))
    for extra in ({}, {"additionalMetadata": {"heads": ["aco", "LVEF<=40", "ecg77_clean"]}}):
        stored = client.post("/inference/predict", json=_waveform_request("JSON", **extra)).json()["data"]
        html = client.post("/inference/predict", json=_waveform_request("HTML", **extra)).json()["data"]["htmlBase64"]
        rendered = client.post("/inference/render-report", json={"result": json.loads(json.dumps(stored))})
        assert rendered.status_code == 200, rendered.json()
        assert rendered.json()["data"]["htmlBase64"] == html


def test_random_outputs_render_the_live_html(client, served):
    rng = random.Random(0)
    for _ in range(20):
        served.logits.update(aco=rng.uniform(-6, 6))
        stored = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
        html = client.post("/inference/predict", json=_waveform_request("HTML")).json()["data"]["htmlBase64"]
        assert client.post("/inference/render-report", json={"result": stored}).json()["data"]["htmlBase64"] == html


@pytest.mark.parametrize("mutate", [
    lambda r: r["predictions"]["heads"][0].update(positive=not r["predictions"]["heads"][0]["positive"]),
    lambda r: r["predictions"]["heads"][0].update(probability=0.1234567),
    lambda r: r["predictions"]["heads"][0].update(label="<script>alert(1)</script>"),
    lambda r: r["predictions"]["heads"].reverse(),
    lambda r: r["predictions"]["heads"].append(dict(r["predictions"]["heads"][0])),
    lambda r: r["predictions"]["input"].update(source="xml"),
    lambda r: r.update(diagnosis="edited"),
    lambda r: r["modelRecommendations"].update(en="<b>edited</b>"),
    lambda r: r["predictions"]["heads"][1].update(id="unknown"),
])
def test_tampered_results_are_refused(client, served, mutate):
    served.logits.update(aco=_logit(0.4))
    stored = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
    tampered = copy.deepcopy(stored)
    mutate(tampered)
    assert client.post("/inference/render-report", json={"result": tampered}).status_code == 422


def test_render_report_does_not_load_the_model(client, monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "is_initialized", False)
    monkeypatch.setattr(CustomPredictionService, "load_model",
                        lambda *a: (_ for _ in ()).throw(AssertionError("no model load")))
    monkeypatch.delattr(CustomPredictionService, "_registry", raising=False)
    service = CustomPredictionService()
    heads = CustomPredictionService.registry()   # read from class_mapping.json and the (absent) probe folder
    assert [h.id for h in heads] == ["aco"]
    preds = {"aco": 0.3}
    stored = json.loads(json.dumps(service._json_result(preds, "pdf", heads)))
    response = client.post("/inference/render-report", json={"result": stored})
    assert response.status_code == 200
    assert base64.b64decode(response.json()["data"]["htmlBase64"]).decode() == service._render_html(preds, "pdf", heads)


def test_model_info_advertises_render_report(client):
    data = client.get("/inference/model-info").json()["data"]
    assert data["capabilities"] == {"renderReport": True}
    assert data["modelId"] == "DeepECG_CLIP_DINOv3"


HCM_T = 0.0027414804009191847   # hcm_clean cutoff (model revisions badd718 and 7d35c2e)


@pytest.mark.parametrize("p,positive", [(0.0027420, True), (0.0027449, True), (0.0027410, False),
                                         (0.0026, False), (0.0031, True)])
def test_low_cutoff_flag_follows_the_unrounded_rule(monkeypatch, p, positive):
    """1.1.0 rounded to 4 decimals before the flag, so HCM was effectively p >= 0.00275 and
    p in [0.0027415, 0.00275) came out negative. At 6 decimals the flag is p >= cutoff."""
    monkeypatch.setattr(CustomPredictionService, "probes", [])
    service = CustomPredictionService()
    spec = HeadSpec("hcm", "hcm", "HCM", "", "binary", "linear-probe", HCM_T)
    preds = service._postprocess({"hcm": torch.tensor([[_logit(p)]])})
    assert preds["hcm"] == round(p, 6)
    assert service._positive(spec, preds) is positive is (p >= HCM_T)


def test_low_cutoff_is_shown_with_enough_decimals(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "probes", [])
    service = CustomPredictionService()
    spec = HeadSpec("hcm", "hcm", "HCM", "", "binary", "linear-probe", HCM_T)
    preds = {"hcm": 0.002745}
    assert "HCM (0.002745)" in service._diagnosis_text(preds, "waveform", [spec])
    html = service._render_html(preds, "waveform", [spec])
    assert "<td>0.002745</td><td>0.0027415</td>" in html and "flag-pos" in html
    # an ordinary cutoff keeps the 3-decimal probability and 4-decimal cutoff
    shd = HeadSpec("SHD", "shd", "SHD", "", "binary", "linear-probe", 0.537370502948761)
    assert "<td>0.612345</td>" not in service._render_html({"SHD": 0.612345}, "waveform", [shd])
    assert "<td>0.612</td><td>0.5374</td>" in service._render_html({"SHD": 0.612345}, "waveform", [shd])


def test_stored_result_at_six_decimals_renders_again(client, served):
    served.logits.update(aco=_logit(0.0012345))
    stored = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
    assert stored["predictions"]["heads"][0]["probability"] == round(0.0012345, 6)
    html = client.post("/inference/predict", json=_waveform_request("HTML")).json()["data"]["htmlBase64"]
    assert client.post("/inference/render-report", json={"result": stored}).json()["data"]["htmlBase64"] == html


# -- 1.5.2: calls of the 77 patterns -------------------------------------------------------------

@pytest.fixture
def fixed_patterns(monkeypatch, served):
    """Make the served 77-pattern probe return fixed probabilities (0.01 for the unnamed patterns)."""
    import dataclasses
    from models.probes import Probe

    def fix(values: dict[str, float]):
        probes = list(CustomPredictionService.probes)
        k = next(i for i, p in enumerate(probes) if p.key == "ecg77_clean")
        row = torch.tensor([[values.get(o, 0.01) for o in probes[k].outputs]])

        class Fixed(Probe):
            def __call__(self, features):
                return row

        probes[k] = Fixed(**{f.name: getattr(probes[k], f.name) for f in dataclasses.fields(Probe)})
        monkeypatch.setattr(CustomPredictionService, "probes", probes)
    return fix


@pytest.mark.parametrize("p,call", [(0.5, "present"), (0.73, "present"), (0.499999, "possible"),
                                     (0.3, "possible"), (0.299999, "not called"), (0.0, "not called")])
def test_pattern_call_follows_present_and_possible_cutoffs(client, served, fixed_patterns, p, call):
    fixed_patterns({"Pattern 05": p})
    heads = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]["predictions"]["heads"]
    entry = next(h for h in heads if h["id"] == "Pattern 05")
    assert entry["called"] == call and entry["positive"] is (call == "present")


@pytest.mark.parametrize("p,call", [(0.5, "present"), (0.499999, "not called"), (0.3, "not called"), (0.0, "not called")])
def test_no_possible_band_when_its_cutoff_is_not_below_present(client, served, fixed_patterns, p, call):
    """A pattern outside possible_band_classes is present (>= F1-max) or not called (possible null)."""
    fixed_patterns({pf.NO_BAND: p})
    data = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
    entry = next(h for h in data["predictions"]["heads"] if h["id"] == pf.NO_BAND)
    assert entry["called"] == call and entry["threshold"] == 0.5 and entry["possibleThreshold"] is None
    assert entry["calibration"] == "calibrated"
    html = base64.b64decode(client.post("/inference/predict", json=_waveform_request("HTML")).json()["data"]["htmlBase64"]).decode()
    assert f"<td>{pf.NO_BAND}</td><td>{p:.3f}</td><td>0.5000 / &mdash;</td>" in html
    rendered = client.post("/inference/render-report", json={"result": json.loads(json.dumps(data))})
    assert rendered.status_code == 200, rendered.json()


def test_too_few_to_calibrate_stays_probability_only(client, served, fixed_patterns):
    fixed_patterns({pf.TOO_FEW[0]: 0.99})
    data = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
    entry = next(h for h in data["predictions"]["heads"] if h["id"] == pf.TOO_FEW[0])
    assert entry["probability"] == 0.99 and entry["called"] is None and entry["positive"] is None
    assert entry["calibration"] == "too few to calibrate"
    assert pf.TOO_FEW[0] not in data["diagnosis"]
    html = base64.b64decode(client.post("/inference/predict", json=_waveform_request("HTML")).json()["data"]["htmlBase64"]).decode()
    assert "too few to calibrate" in html


def test_diagnosis_and_report_name_present_and_possible_patterns(client, served, fixed_patterns):
    fixed_patterns({"Pattern 01": 0.6, "Pattern 02": 0.35})
    data = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
    assert "Pattern 01 (0.600)" in data["diagnosis"].split("possible:")[0]
    assert "possible: Pattern 02 (0.350)" in data["diagnosis"]
    html = base64.b64decode(client.post("/inference/predict", json=_waveform_request("HTML")).json()["data"]["htmlBase64"]).decode()
    assert '<td>Pattern 01</td><td>0.600</td><td>0.5000 / 0.3000</td><td class="flag-pos">Present / Présent</td>' in html
    assert '<td>Pattern 02</td><td>0.350</td><td>0.5000 / 0.3000</td><td class="flag-possible">Possible / Possible</td>' in html
    rendered = client.post("/inference/render-report", json={"result": json.loads(json.dumps(data))})
    assert rendered.status_code == 200, rendered.json()
    assert base64.b64decode(rendered.json()["data"]["htmlBase64"]).decode() == html


def test_threshold_set_is_picked_by_input_source(served, monkeypatch, tmp_path):
    """Each source reads the set the file names for it (here image reads a set shifted by +0.2)."""
    doc = pf.calibration_doc(image_shift=0.2)
    calibration = read_calibration(str(pf.write_calibration(tmp_path / "c.json", doc)))
    registry = head_registry(CustomPredictionService.probes, calibration)
    monkeypatch.setattr(CustomPredictionService, "_registry", registry, raising=False)
    service = CustomPredictionService()
    spec = next(s for s in registry if s.id == "Pattern 03")
    preds = {"Pattern 03": 0.6}
    assert service._call(spec, preds, "waveform") == "present"
    assert service._call(spec, preds, "pdf") == "present"
    assert service._call(spec, preds, "image") == "possible"   # 0.6 < 0.7 present, >= 0.5 possible
    entry = service._head_entry(spec, preds, "image")
    assert entry["thresholdSet"] == "image" and entry["threshold"] == 0.7 and entry["possibleThreshold"] == 0.5


@pytest.mark.parametrize("bad", [
    lambda d: d["sources"].pop("image"),
    lambda d: d["sources"].update(image="nope"),
    lambda d: d["sets"]["rendered"]["classes"]["Pattern 00"].update(possible=0.3),   # a class's own possible key
    lambda d: d["sets"]["rendered"]["classes"]["Pattern 00"].update(possible=None),
    lambda d: d["sets"]["rendered"]["classes"]["Pattern 00"].pop("at_sens90"),       # listed, no reference cutoff
    lambda d: d["sets"]["rendered"].update(possible_min_probability=1.0),
    lambda d: d["sets"]["rendered"].update(possible_min_probability=-0.1),
    lambda d: d["sets"]["rendered"].update(possible_min_probability=True),
    lambda d: d["sets"]["rendered"].pop("possible_min_probability"),
    lambda d: d["sets"]["rendered"]["possible_band_classes"].append(pf.TOO_FEW[0]),   # uncalibrated output
    lambda d: d["sets"]["rendered"]["classes"]["Pattern 00"].update(present=None),
    lambda d: d["sets"]["rendered"]["possible_band_classes"].append("Not an output"),
    lambda d: d["sets"]["rendered"]["possible_band_classes"].append("Pattern 00"),   # repeated
    lambda d: d["sets"]["rendered"].pop("possible_band_classes"),
    lambda d: d["sets"]["rendered"]["classes"]["Pattern 00"].update(status="maybe"),
])
def test_invalid_calibration_files_are_refused(tmp_path, bad):
    doc = pf.calibration_doc()
    bad(doc)
    with pytest.raises((ValueError, KeyError, TypeError)):
        read_calibration(str(pf.write_calibration(tmp_path / "c.json", doc)))


def test_calibration_must_cover_exactly_the_probe_outputs(served, tmp_path):
    doc = pf.calibration_doc(outputs=pf.PATTERNS[:-1])
    calibration = read_calibration(str(pf.write_calibration(tmp_path / "c.json", doc)))
    with pytest.raises(ValueError, match="does not cover exactly"):
        head_registry(CustomPredictionService.probes, calibration)


DANGEROUS = ["Third Degree AV Block", "2nd degree AV block - mobitz 2", "Ventricular tachycardia", "Acute MI",
             "ST elevation (inferior - II, III, aVF)", "ST elevation (anterior - V3-V4)",
             "ST elevation (septal - V1-V2)", "ST elevation (lateral - I, aVL, V5-V6)",
             "ST elevation (posterior - V7-V8-V9)"]   # the owner's candidate list (dangerous_patterns)
SHIPPED_BAND = DANGEROUS   # owner's decision 2026-12-03: possible band for the nine, floor 0.05
SHIPPED_FLOOR = 0.05


def test_shipped_thresholds_cover_the_77_patterns_and_leave_other_cutoffs_alone():
    """models/ecg77_thresholds.json: the released head's 77 output names, F1-max set for every source, valid
    cutoffs (possible below present, or no band), Youden kept for reference only; ACO cutoff unchanged."""
    shipped = json.loads((ROOT / "models/ecg77_thresholds.json").read_text())
    calibration = read_calibration()["ecg77_clean"]
    assert len(calibration) == 77
    assert shipped["sources"] == {"waveform": "f1max", "pdf": "f1max", "image": "f1max"}
    shipped_set = shipped["sets"]["f1max"]
    assert shipped_set["possible_band_classes"] == SHIPPED_BAND
    assert shipped_set["possible_min_probability"] == SHIPPED_FLOOR
    assert shipped_set["dangerous_patterns"] == DANGEROUS
    for output, (status, cutoffs) in calibration.items():
        if status == "calibrated":
            expected = None
            if output in SHIPPED_BAND:
                cut = max(shipped_set["classes"][output]["at_sens90"]["threshold"], SHIPPED_FLOOR)
                expected = cut if cut < shipped_set["classes"][output]["present"] else None
            assert {c.possible for c in cutoffs.values()} == {expected}
    assert {o for o, (st, c) in calibration.items() if st == "calibrated" and c["waveform"].possible} == set(DANGEROUS)
    assert all(calibration[o][1]["waveform"].possible == 0.05 for o in DANGEROUS)   # every sens-0.90 cutoff < 0.05
    classes = shipped["sets"]["f1max"]["classes"]
    for output, (status, cutoffs) in calibration.items():
        if status == "calibrated":
            entry = classes[output]
            assert entry["present"] == entry["at_present"]["threshold"] == cutoffs["waveform"].present
            assert "possible" not in entry   # the band comes from the set's two values only
            assert "youden_reference" in entry
    calibrated = {o for o, (status, _) in calibration.items() if status == "calibrated"}
    too_few = {o for o, (status, _) in calibration.items() if status == "too few to calibrate"}
    assert calibrated | too_few == set(calibration) and len(calibrated) >= 70
    for output in too_few:
        for set_name in set(shipped["sources"].values()):
            assert shipped["sets"][set_name]["classes"][output]["n_pos"] < shipped["identity"]["min_positives"]
    third = calibration["Third Degree AV Block"][1]["waveform"]
    assert third.set == "f1max" and third.possible == 0.05 < third.present < 1
    for o in ("Junctional rhythm", "Right bundle branch block"):   # not dangerous patterns: no band
        cutoffs = calibration[o][1]["waveform"]
        assert cutoffs.set == "f1max" and cutoffs.possible is None and 0 < cutoffs.present < 1

    assert json.loads((ROOT / "models/class_mapping.json").read_text())["aco"]["threshold"] == ACO_T


def test_a_stored_result_of_1_5_1_still_renders(client, served, fixed_patterns):
    """Results stored before 1.5.2 have no pattern calls (11 fields per head, patterns probability only, the
    earlier note): they are redrawn by those rules. Adding one call field to such a result is refused."""
    import dataclasses
    fixed_patterns({"Pattern 01": 0.9})   # present under 1.5.2, probability only under 1.5.1
    served.logits.update(aco=_logit(0.4))
    service = CustomPredictionService()
    service.legacy = True
    heads = [dataclasses.replace(h, calibration=None, calibration_status=None)
             for h in CustomPredictionService.registry()]
    current = client.post("/inference/predict", json=_waveform_request("JSON")).json()["data"]
    preds = {h["id"]: h["probability"] for h in current["predictions"]["heads"]}
    old = json.loads(json.dumps(service._json_result(preds, "waveform", heads)))   # what 1.5.1 stored
    entries = old["predictions"]["heads"]
    assert all(set(h) == FIELDS - {"called", "possibleThreshold", "thresholdSet", "calibration"} for h in entries)
    assert all(h["threshold"] is None and h["positive"] is None for h in entries if h["head"] == "ecg77_clean")
    assert "Pattern 01" not in old["diagnosis"] and "Pattern 01 (0.900)" in current["diagnosis"]
    assert old["predictions"]["notes"] == "Probabilities are model outputs, not calibrated risks. Each threshold is " \
        "the Youden point of its validation set; an output without a threshold gives a probability only (positive " \
        "is null). An output with applicableWhen is only interpreted when that output is positive."
    response = client.post("/inference/render-report", json={"result": old})
    assert response.status_code == 200, response.json()
    assert CustomPredictionService.legacy is False   # the class default is untouched
    mixed = copy.deepcopy(old)
    mixed["predictions"]["heads"][0]["called"] = None
    assert client.post("/inference/render-report", json={"result": mixed}).status_code == 422


def test_shipped_thresholds_refuse_a_per_class_possible_cutoff(tmp_path):
    """A possible cutoff written on a class of the shipped file is refused: the band comes only from
    possible_band_classes and possible_min_probability."""
    shipped = json.loads((ROOT / "models/ecg77_thresholds.json").read_text())
    classes = shipped["sets"]["f1max"]["classes"]
    for output in ("Third Degree AV Block", "Acute MI", "Right bundle branch block"):
        doc = copy.deepcopy(shipped)
        doc["sets"]["f1max"]["classes"][output]["possible"] = classes[output]["present"] / 2
        with pytest.raises(ValueError, match="carries its own possible cutoff"):
            read_calibration(str(pf.write_calibration(tmp_path / "c.json", doc)))


@pytest.mark.parametrize("floor", [None, 0.0, 0.02, 0.05, 0.10])
def test_one_value_switches_on_the_dangerous_pattern_band(tmp_path, floor):
    """Setting possible_band_classes to dangerous_patterns gives exactly those nine a band, at
    max(sensitivity-0.90 cutoff, possible_min_probability) when that is below present; nothing else changes."""
    shipped = json.loads((ROOT / "models/ecg77_thresholds.json").read_text())
    doc = copy.deepcopy(shipped)
    doc["sets"]["f1max"]["possible_band_classes"] = doc["sets"]["f1max"]["dangerous_patterns"]
    doc["sets"]["f1max"]["possible_min_probability"] = floor
    before = read_calibration()["ecg77_clean"]
    after = read_calibration(str(pf.write_calibration(tmp_path / "c.json", doc)))["ecg77_clean"]
    classes = shipped["sets"]["f1max"]["classes"]
    for output, (status, cutoffs) in after.items():
        if status != "calibrated":
            continue
        assert cutoffs["waveform"].present == before[output][1]["waveform"].present
        expected = None
        if output in DANGEROUS:
            cut = max(classes[output]["at_sens90"]["threshold"], floor or 0.0)
            expected = cut if cut < classes[output]["present"] else None
        assert {c.possible for c in cutoffs.values()} == {expected}
    assert all(after[o][1]["waveform"].possible is not None for o in DANGEROUS)   # all nine stay below F1-max


def test_floor_raises_the_possible_cutoff_and_can_close_the_band(tmp_path):
    for floor, possible in ((None, 0.3), (0.2, 0.3), (0.4, 0.4), (0.5, None), (0.6, None)):
        doc = pf.calibration_doc()
        doc["sets"]["rendered"]["possible_min_probability"] = floor
        cutoffs = read_calibration(str(pf.write_calibration(tmp_path / "c.json", doc)))["ecg77_clean"]["Pattern 04"][1]
        assert cutoffs["waveform"].possible == possible
