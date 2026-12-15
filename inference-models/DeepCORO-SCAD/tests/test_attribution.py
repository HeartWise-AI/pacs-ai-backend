"""Per-series contributions and heat maps: exact decomposition, stored form, report, and hostile stored values."""
from __future__ import annotations

import base64
import copy
import json
import os
import sys
from pathlib import Path

import numpy as np
import pytest
import torch
from fastapi.testclient import TestClient

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(Path(__file__).resolve().parent))

import attribution as attr  # noqa: E402
import render_cases as cases  # noqa: E402
from logic import CustomPredictionService, VideoMILWrapper  # noqa: E402
from models.multi_instance_linear_probing import MultiInstanceLinearProbing  # noqa: E402
from utils.http_utils import JsonPredictionResponse  # noqa: E402

SCRIPT = "<script>alert(1)</script>"
JSON_HEADERS = {"content-type": "application/json"}
CELLS = int(np.prod(attr.GRID))


@pytest.fixture(scope="module")
def client():
    cwd = os.getcwd()
    os.chdir(ROOT)
    try:
        import main
    finally:
        os.chdir(cwd)
    return TestClient(main.app)


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "_class_mapping", copy.deepcopy(cases.CLASS_MAPPING), raising=False)
    return CustomPredictionService()


def _mil(seed=0):
    torch.manual_seed(seed)
    heads = {h: v["head_dim"] for h, v in cases.CLASS_MAPPING.items()}
    mil = MultiInstanceLinearProbing(embedding_dim=512, head_structure=heads, pooling_mode="mean").eval()
    with torch.no_grad():
        for head in mil.heads.values():
            head.weight.normal_(0, 0.05)
            head.bias.normal_(0, 0.5)
    return mil


class _Tokens(torch.nn.Module):
    """Stands in for the MViT encoder: [B, N*L, D] tokens (one summary token + the 8x7x7 grid per video)."""

    def __init__(self, tokens):
        super().__init__()
        self.tokens = tokens

    def forward(self, x):
        return self.tokens


def _frames(n, h=512, w=512):
    rng = np.random.default_rng(1)
    return [rng.integers(0, 255, size=(attr.FRAMES, h, w, 3), dtype=np.uint8) for _ in range(n)]


def _attribution(n_valid=4, seed=0):
    torch.manual_seed(seed)
    tokens = torch.randn(1, 4 * (CELLS + 1), 512)
    mil = _mil(seed)
    wrapper = VideoMILWrapper(_Tokens(tokens), mil, num_videos=4).eval()
    mask = torch.zeros(1, 4, dtype=torch.bool)
    mask[:, :n_valid] = True
    with torch.no_grad():
        outputs, embeddings, _ = wrapper(torch.zeros(1), video_mask=mask, return_embeddings=True)
    service = CustomPredictionService()
    series = [{"seriesNumber": 5 + i, "structure": "Left Coronary"} for i in range(n_valid)]
    return service._attribution(wrapper, outputs, embeddings, n_valid, _frames(n_valid), series), outputs, wrapper


def test_returning_embeddings_leaves_the_outputs_unchanged():
    torch.manual_seed(3)
    tokens = torch.randn(1, 4 * (CELLS + 1), 512)
    wrapper = VideoMILWrapper(_Tokens(tokens), _mil(3), num_videos=4).eval()
    mask = torch.tensor([[True, True, True, False]])
    with torch.no_grad():
        plain = wrapper(torch.zeros(1), video_mask=mask)
        outputs, embeddings, used = wrapper(torch.zeros(1), video_mask=mask, return_embeddings=True)
    assert embeddings.shape == (1, 4, CELLS + 1, 512) and torch.equal(used, mask)
    for head in plain:
        assert torch.equal(plain[head], outputs[head])


@pytest.mark.parametrize("n_valid", [1, 2, 3, 4])
def test_contributions_add_up_to_the_logit(n_valid, service):
    built, outputs, wrapper = _attribution(n_valid)
    assert built is not None and len(built["series"]) == n_valid
    bias = float(wrapper.mil_model.heads["scad"].bias)
    total = bias + sum(row["contribution"] for row in built["series"])
    assert total == pytest.approx(float(outputs["scad"]), abs=2e-3 * n_valid)  # stored to 3 decimals
    assert [row["seriesNumber"] for row in built["series"]] == [5 + i for i in range(n_valid)]
    for row in built["series"]:
        raw = base64.b64decode(row["image"])
        assert raw[:3] == b"\xff\xd8\xff" and len(row["image"]) <= attr.MAX_IMAGE_BASE64
        assert 0 <= row["frame"] < attr.FRAMES
    assert attr.stored_attribution(json.loads(json.dumps(built))) == built


def test_heat_sits_where_the_contribution_is_on_the_most_opacified_frame():
    weight = np.zeros(512, dtype=np.float32)
    weight[0] = 1.0
    tokens = np.zeros((1, CELLS + 1, 512), dtype=np.float32)
    grid = np.full(attr.GRID, 5.0, dtype=np.float32)  # a shared part everywhere, removed by centring
    grid[:, 3, 1] += 10.0  # row 3, column 1, over the clip
    tokens[0, 1:, 0] = grid.reshape(-1)
    clip = np.full((attr.FRAMES, 224, 224, 3), 200, dtype=np.uint8)
    clip[7, 40:180:12, 30:200] = 60  # thin dark vessels in frame 7
    built = attr.build(tokens, weight, [clip], [{"seriesNumber": 6, "structure": "Left Coronary"}])
    row = built["series"][0]
    assert row["frame"] == 7 and row["contribution"] == pytest.approx(float(grid.sum()) / (CELLS + 1), abs=1e-3)
    import cv2 as cv
    image = cv.imdecode(np.frombuffer(base64.b64decode(row["image"]), np.uint8), cv.IMREAD_COLOR)
    red = image[..., 2].astype(int) - image[..., 0].astype(int)
    y, x = np.unravel_index(np.argmax(red), red.shape)
    assert 2 * 32 <= y < 5 * 32 and 0 <= x < 3 * 32  # around cell (3, 1) of the 7x7 grid on a 224 px frame
    assert red[200, 200] <= 0  # far from the cell: not coloured


def test_uniform_contribution_draws_no_heat():
    weight = np.ones(512, dtype=np.float32)
    tokens = np.ones((2, CELLS + 1, 512), dtype=np.float32)
    clip = np.full((attr.FRAMES, 64, 64, 3), 120, dtype=np.uint8)
    built = attr.build(tokens, weight, [clip, clip], [{}, {}])
    for row in built["series"]:
        import cv2 as cv
        image = cv.imdecode(np.frombuffer(base64.b64decode(row["image"]), np.uint8), cv.IMREAD_COLOR).astype(int)
        assert np.abs(image - 120).max() <= 3  # the frame, uncoloured


def test_unexpected_token_layout_gives_no_attribution():
    tokens = np.zeros((2, 100, 512), dtype=np.float32)
    assert attr.build(tokens, np.ones(512, np.float32), _frames(2, 64, 64), [{}, {}]) is None


def test_non_mean_pooling_gives_no_attribution():
    built, outputs, wrapper = _attribution(2)
    wrapper.mil_model.pooling_mode = "max"
    _, embeddings, _ = wrapper(torch.zeros(1), video_mask=torch.tensor([[True, True, False, False]]),
                               return_embeddings=True)
    assert CustomPredictionService()._attribution(wrapper, outputs, embeddings, 2, _frames(2), [{}, {}]) is None


def _stored_with(service, built, preds=None):
    preds = preds or cases.EXAMPLE
    return json.loads(json.dumps(JsonPredictionResponse(
        diagnosis=service._diagnosis_text(preds),
        predictions=service._format_predictions(preds, built),
        modelRecommendations=service._recommendations(preds),
    ).model_dump()))


def test_render_report_draws_the_attribution_like_html_mode(client, service, monkeypatch):
    built, _, _ = _attribution(4)
    stored = _stored_with(service, built)
    response = client.post("/inference/render-report", content=json.dumps({"result": stored}), headers=JSON_HEADERS)
    assert response.status_code == 200, response.text
    html = base64.b64decode(response.json()["data"]["htmlBase64"]).decode()
    assert html == service._render_html(cases.EXAMPLE, service._recommendations(cases.EXAMPLE), built)
    assert html.count("data:image/jpeg;base64,") == 4 and "Série 5 · Coronaire gauche" in html
    assert "Where the score comes from" in html and "not validated for localisation" in html


def test_a_result_without_attribution_renders_as_before(client, service):
    stored = _stored_with(service, None)
    assert "attribution" not in stored["predictions"]
    response = client.post("/inference/render-report", content=json.dumps({"result": stored}), headers=JSON_HEADERS)
    html = base64.b64decode(response.json()["data"]["htmlBase64"]).decode()
    assert response.status_code == 200 and "Where the score comes from" not in html and "<img" not in html


def test_json_mode_predict_stores_the_attribution(service, monkeypatch):
    built, _, _ = _attribution(2)
    monkeypatch.setattr(CustomPredictionService, "_decode_dicoms", lambda self, request: [])

    def run(self, dicoms, metadata=None, attribution_sink=None):
        attribution_sink.append(built)
        return {"scad": torch.tensor([[2.0]]), "cad": torch.tensor([[0.0]]),
                "other": torch.tensor([[0.0]]), "stenosis": torch.tensor([[0.3]])}

    monkeypatch.setattr(CustomPredictionService, "_run_inference", run)
    import asyncio
    request = type("R", (), {"additionalMetadata": None})()
    out = asyncio.run(service._handle_json_output(request))
    assert out["predictions"]["attribution"] == built
    html = base64.b64decode(asyncio.run(service._handle_html_output(request))["htmlBase64"]).decode()
    assert html.count("data:image/jpeg;base64,") == 2


def _png_base64():
    import cv2 as cv
    ok, buf = cv.imencode(".png", np.zeros((8, 8, 3), np.uint8))
    return base64.b64encode(buf.tobytes()).decode()


@pytest.mark.parametrize("mutate, where", [
    (lambda a: a.update(extra=1), "predictions.attribution"),
    (lambda a: a.update(method="other"), "predictions.attribution.method"),
    (lambda a: a.update(grid=[8, 7, 8]), "predictions.attribution.grid"),
    (lambda a: a.update(grid=[8.0, 7, 7]), "predictions.attribution.grid"),
    (lambda a: a.update(series=[]), "predictions.attribution.series"),
    (lambda a: a["series"].extend(copy.deepcopy(a["series"][:1]) * 4), "predictions.attribution.series"),
    (lambda a: a["series"][0].update(html=SCRIPT), "predictions.attribution.series[0]"),
    (lambda a: a["series"][0].update(seriesNumber=SCRIPT), "seriesNumber"),
    (lambda a: a["series"][0].update(seriesNumber=True), "seriesNumber"),
    (lambda a: a["series"][0].update(seriesNumber=-1), "seriesNumber"),
    (lambda a: a["series"][0].update(structure=SCRIPT), "structure"),
    (lambda a: a["series"][0].update(frame=16), "frame"),
    (lambda a: a["series"][0].update(frame=1.0), "frame"),
    (lambda a: a["series"][0].update(contribution="1"), "contribution"),
    (lambda a: a["series"][0].update(contribution=1e6), "contribution"),
    (lambda a: a["series"][0].update(contribution=0.12345), "contribution"),
    (lambda a: a["series"][0].update(image='"><script>alert(1)</script>'), "image"),
    (lambda a: a["series"][0].update(image=base64.b64encode(SCRIPT.encode()).decode()), "image"),
    (lambda a: a["series"][0].update(image=_png_base64()), "image"),
    (lambda a: a["series"][0].update(image="A" * (attr.MAX_IMAGE_BASE64 + 4)), "image"),
    (lambda a: a["series"][0].update(image=""), "image"),
])
def test_hostile_attribution_is_422(client, service, mutate, where):
    built, _, _ = _attribution(2)
    stored = _stored_with(service, built)
    mutate(stored["predictions"]["attribution"])
    response = client.post("/inference/render-report", content=json.dumps({"result": stored}), headers=JSON_HEADERS)
    body = response.json()
    assert response.status_code == 422, body
    assert body["errorCode"] == "INVALID_RESULT" and where in body["message"] and SCRIPT not in body["message"]


def test_attribution_with_another_score_is_refused(client, service):
    """The attribution travels with the probability it was built for, but the probability is still checked."""
    built, _, _ = _attribution(2)
    stored = _stored_with(service, built)
    stored["predictions"]["scad"]["scadSuspected"] = not stored["predictions"]["scad"]["scadSuspected"]
    response = client.post("/inference/render-report", content=json.dumps({"result": stored}), headers=JSON_HEADERS)
    assert response.status_code == 422


def test_a_full_result_fits_the_render_limit(client, service):
    built, _, _ = _attribution(4)
    stored = _stored_with(service, built)
    import main
    assert len(json.dumps({"result": stored})) < main.RENDER_REPORT_MAX_BYTES
