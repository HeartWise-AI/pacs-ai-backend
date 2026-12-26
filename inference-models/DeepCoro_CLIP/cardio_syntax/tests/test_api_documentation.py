"""The served API documentation (docs/openapi.json) describes this model and this version."""
import base64
import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import CustomPredictionService  # noqa: E402

DOCUMENT = json.loads((ROOT / "docs/openapi.json").read_text(encoding="utf-8"))
INFO = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))


def test_the_document_is_of_this_version_and_its_examples_are_the_served_files():
    assert DOCUMENT["info"]["version"] == INFO["version"]
    for endpoint, filename in (("model-info", "model_info"), ("model-facts", "model_facts")):
        response = DOCUMENT["paths"][f"/inference/{endpoint}"]["get"]["responses"]["200"]
        assert response["content"]["application/json"]["example"]["data"] == json.loads((ROOT / f"data/{filename}.json").read_text(encoding="utf-8"))
    properties = DOCUMENT["components"]["schemas"]["GetModelInfoResponse"]["properties"]
    assert all(properties[k]["example"] == INFO[k] for k in ("modelName", "version", "dicomUploadMin", "dicomUploadMax"))
    assert "CathEF" not in json.dumps(DOCUMENT)


def test_the_modes_and_the_answers_of_predict():
    assert DOCUMENT["components"]["schemas"]["PredictRequest"]["properties"]["outputMode"]["enum"] == INFO["supportedOutputModes"]
    responses = DOCUMENT["paths"]["/inference/predict"]["post"]["responses"]
    assert set(responses) == {"200", "400", "422", "500"}
    examples = responses["200"]["content"]["application/json"]["examples"]
    assert set(examples) == set(INFO["supportedOutputModes"])
    data = examples["JSON"]["value"]["data"]
    html = base64.b64decode(examples["HTML"]["value"]["data"]["htmlBase64"]).decode("utf-8")
    from utils.html_parser import HTMLParser
    service = CustomPredictionService()
    assert data["diagnosis"] == service._get_diagnosis(data["predictions"])
    assert data["modelRecommendations"]["en"] == service._get_recommendations(data["predictions"], "en")
    drawn = HTMLParser.generate_detection_results({"diagnosis": data["diagnosis"], "probability": data["predictions"],
                                                   "recommendations": {k: data["modelRecommendations"][k] for k in ("en", "fr")}})
    undated = lambda page: re.sub(r"generated on [^<\n]*", "", page)
    assert undated(drawn) == undated(html)
