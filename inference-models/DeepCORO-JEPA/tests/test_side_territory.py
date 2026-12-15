"""DeepCORO-JEPA 2.2.2: each segment is read and drawn on runs of its own coronary side.

- The attention map of a left segment (LM, LAD, diagonals, LCx, marginals, ramus) is taken only from Left Coronary runs,
  of a right segment only from Right Coronary runs; the PDA and posterolateral branch follow the dominance.
- Each explained segment carries the share of its attention on runs of the other side, flagged from 50%.
- Optional inference side masking (models/config.json SideMasking): crops only on runs of the segment's side and
  attention 0 on runs of the other side.
- A coronary side with no run is drawn greyed out and listed "Not imaged · Non imagé".
"""
from __future__ import annotations

import json
import sys
from pathlib import Path
from types import SimpleNamespace

import numpy as np
import pytest
import torch
from torch import nn

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from logic import CustomPredictionService  # noqa: E402
from report_html import OPPOSITE_SIDE_WARN, explain_section  # noqa: E402
from test_logic_units import GROUPS  # noqa: E402
from test_v19_outputs import SERVICE, _preds  # noqa: E402

sys.path.insert(0, str(ROOT / "models" / "deepcoro_model"))
from explain import capture_pooling, explain_segments, segment_side, side_attention  # noqa: E402
from integrated_model import (ALL_SEGMENTS, SEGMENT_CLASSES, CropSpec, IntegratedStudyModel,  # noqa: E402
                              inference_side_allowed)

LEFT, RIGHT, UNKNOWN = 0, 1, -1
SIDE, SLOTS, D = 20, 8, 8  # 320 px crops of 16 px patches; 8 temporal tokens; tiny token width


def _explain_model(group: str):
    """A model whose within-crop attention of `group` peaks on one token (as in test_logic_units)."""
    gi = GROUPS.index(group)
    q = torch.zeros(18, D)
    q[gi, 0] = 1.0
    return SimpleNamespace(groups=GROUPS, q=q, mask_w=torch.ones(18)), gi


def _store(gi: int, crop_videos: list[int], attention: list[float]):
    tokens = torch.zeros(len(crop_videos), SLOTS * SIDE * SIDE, D)
    tokens[:, 3 * SIDE * SIDE + 5 * SIDE + 12, 0] = 400.0
    boxes = torch.tensor([[10.0, 20.0, 40.0, 40.0]]).repeat(16, 1)
    bag = [torch.tensor([1.0 / 2] * 2) for _ in GROUPS]  # two full views for every other segment
    bag[gi] = torch.tensor(attention)
    return {"specs": [CropSpec(v, gi, boxes, 50.0) for v in crop_videos], "crop_tokens": tokens,
            "crop_fractions": torch.full((len(crop_videos), SLOTS * SIDE * SIDE), 0.5), "bag_attention": bag}


CLIPS = [torch.rand(16, 64, 80), torch.rand(16, 64, 80)]


# -- the map: which run a segment is drawn on ------------------------------------------------------------------------

def test_second_diagonal_is_drawn_on_the_left_run_even_when_a_right_run_crop_weighs_more():
    """The reported case: the D2 crop with the most attention sat on a Right Coronary run (video 2 here)."""
    model, gi = _explain_model("D2")
    # bag: crop on the right run 0.45, crop on the left run 0.15, full views left 0.10 / right 0.30
    store = _store(gi, crop_videos=[1, 0], attention=[0.45, 0.15, 0.10, 0.30])
    legacy, = explain_segments(model, store, CLIPS, ["D2"], crop_res=320)
    assert legacy["video"] == 1 and legacy["bag_attention"] == 0.45  # without view labels: the plain argmax
    item, = explain_segments(model, store, CLIPS, ["D2"], crop_res=320, sides=[LEFT, RIGHT])
    assert item["has_crop"] and item["video"] == 0 and item["bag_attention"] == 0.15
    assert item["opposite_side_attention"] == pytest.approx(0.75)  # right crop 0.45 + right full view 0.30


def test_a_left_segment_with_crops_only_on_right_runs_says_there_is_no_left_view_in_english_and_french():
    model, gi = _explain_model("D2")
    store = _store(gi, crop_videos=[1], attention=[0.6, 0.1, 0.3])
    item, = explain_segments(model, store, CLIPS, ["D2"], crop_res=320, sides=[LEFT, RIGHT])
    assert item["has_crop"] is False and item["no_side_view"] == "left" and "images" not in item
    assert item["opposite_side_attention"] == pytest.approx(0.9)
    html = explain_section([item], {})
    assert "No left coronary view" in html and "Aucune vue coronaire gauche" in html
    assert "data:image/jpeg" not in html and 'class="side-share warn"' in html


def test_with_view_labels_a_segment_without_any_crop_also_says_there_is_no_view_of_its_side():
    """With side masking the model cuts crops only on runs of the segment's side: none means no view of that side."""
    model, gi = _explain_model("D2")
    store = _store(gi, crop_videos=[], attention=[0.5, 0.5])
    store["crop_tokens"] = None
    item, = explain_segments(model, store, CLIPS, ["D2"], crop_res=320, sides=[LEFT, RIGHT])
    assert item["has_crop"] is False and item["no_side_view"] == "left"
    legacy, = explain_segments(model, store, CLIPS, ["D2"], crop_res=320)
    assert "no_side_view" not in legacy and "No tracked crop for this segment" in explain_section([legacy], {})


def test_a_right_segment_is_drawn_only_on_right_runs():
    model, gi = _explain_model("mid_rca")
    store = _store(gi, crop_videos=[0, 1], attention=[0.5, 0.2, 0.2, 0.1])
    item, = explain_segments(model, store, CLIPS, ["mid_rca"], crop_res=320, sides=[LEFT, RIGHT])
    assert item["video"] == 1 and item["opposite_side_attention"] == pytest.approx(0.7)


@pytest.mark.parametrize("dominance, video", [(RIGHT, 1), (LEFT, 0), (None, 0)])
def test_the_pda_follows_the_dominance_and_either_side_without_one(dominance, video):
    model, gi = _explain_model("pda")
    store = _store(gi, crop_videos=[0, 1], attention=[0.5, 0.3, 0.1, 0.1])
    item, = explain_segments(model, store, CLIPS, ["pda"], crop_res=320, sides=[LEFT, RIGHT], dominance_side=dominance)
    assert item["video"] == video
    assert item["opposite_side_attention"] == pytest.approx({RIGHT: 0.6, LEFT: 0.4, None: 0.0}[dominance])


def test_a_run_of_unknown_side_may_be_drawn_for_any_segment_and_never_counts_as_the_other_side():
    model, gi = _explain_model("D2")
    store = _store(gi, crop_videos=[1], attention=[0.6, 0.1, 0.3])
    item, = explain_segments(model, store, CLIPS, ["D2"], crop_res=320, sides=[LEFT, UNKNOWN])
    assert item["has_crop"] and item["video"] == 1 and item["opposite_side_attention"] == 0.0


def test_segment_sides_reuse_the_report_segment_lists():
    from logic import DOMINANCE_SEGMENTS, LEFT_SEGMENTS, RIGHT_SEGMENTS
    assert {g: segment_side(g) for g in RIGHT_SEGMENTS} == {g: RIGHT for g in RIGHT_SEGMENTS}
    assert {g: segment_side(g) for g in LEFT_SEGMENTS} == {g: LEFT for g in LEFT_SEGMENTS}
    assert {g: segment_side(g) for g in DOMINANCE_SEGMENTS} == {g: None for g in DOMINANCE_SEGMENTS}
    assert {g: segment_side(g, LEFT) for g in DOMINANCE_SEGMENTS} == {g: LEFT for g in DOMINANCE_SEGMENTS}
    assert set(RIGHT_SEGMENTS) | set(LEFT_SEGMENTS) | set(DOMINANCE_SEGMENTS) == set(ALL_SEGMENTS)


def test_side_attention_reports_every_segment_and_the_unmasked_share_when_masking_ran():
    model, gi = _explain_model("D2")
    store = _store(gi, crop_videos=[0], attention=[0.5, 0.5, 0.0])
    store["ungated_attention"] = [a.clone() for a in store["bag_attention"]]
    store["ungated_attention"][gi] = torch.tensor([0.2, 0.2, 0.6])
    shares = side_attention(model, store, [LEFT, RIGHT])
    assert set(shares) == set(GROUPS)
    assert shares["D2"] == {"opposite_side_attention": 0.0, "opposite_side_attention_unmasked": pytest.approx(0.6)}
    assert shares["mid_rca"]["opposite_side_attention"] == 0.5  # full view of the left run (video 0)
    assert side_attention(model, store, None) == {}


# -- the report ------------------------------------------------------------------------------------------------------

def _crop_item(**extra):
    return {"segment": "D2", "has_crop": True, "video": 8, "frame": 8, "bag_attention": 0.12,
            "max_full_view_attention": 0.23, "top10pct_token_share": 0.7, "images": {"crop": "AA", "frame": "AA"}, **extra}


def test_the_caption_names_the_series_and_its_view_label_instead_of_the_video_position():
    html = explain_section([_crop_item(series_number="12", view_label="Left Coronary", opposite_side_attention=0.1)], {})
    assert "Series 12 · Left Coronary, frame 9 of 16." in html and "Video 9" not in html
    assert "Attention on the other coronary side: 10%." in html and "side-share warn" not in html
    legacy = explain_section([_crop_item()], {})  # results stored before 2.2.2
    assert "Video 9, frame 9 of 16." in legacy and "other coronary side" not in legacy


def test_the_opposite_side_share_is_flagged_from_the_warning_threshold():
    assert OPPOSITE_SIDE_WARN == 0.5
    below = explain_section([_crop_item(series_number="3", opposite_side_attention=0.49)], {})
    at = explain_section([_crop_item(series_number="3", opposite_side_attention=0.5,
                                     opposite_side_attention_unmasked=0.8)], {})
    assert "side-share warn" not in below
    assert 'class="side-share warn"' in at and "50% (side masking on; 80% without it)" in at


def test_a_side_without_a_run_is_greyed_out_on_the_schema_and_listed_not_imaged():
    preds = _preds(severity={"mid_lad": 80.0}, prob={"mid_lad": 0.9})
    CustomPredictionService.apply_side_check(preds, {"a": "Right Coronary", "b": "Right Coronary"}, ["a", "b"],
                                             dominance={"call": "right", "method": "majority", "left_votes": 0,
                                                        "right_votes": 2, "video_count": 2,
                                                        "mean_left_probability": 0.1, "source": ""})
    left = ["left_main", "prox_lad", "mid_lad", "dist_lad", "D1", "D2", "prox_lcx", "mid_lcx", "dist_lcx", "om1", "om2", "bx"]
    assert preds["side_check"]["not_assessed_segments"] == left
    html = SERVICE.render_html(preds)
    schema = html[html.index('<svg class="schema"'):html.index("</svg>", html.index('<svg class="schema"'))]
    assert schema.count('class="vessel notimaged"') == len(left)
    assert "Mid LAD: not imaged (no left coronary run read) · non imagé (aucune injection coronaire gauche)" in schema
    assert "Mid LAD 8" not in schema and ">D2 " not in schema  # no value or label on a side that is not on screen
    details = html[html.index('<div class="details">'):]
    assert details.count("Not imaged · Non imagé") == len(left)
    assert '<span class="pct notimaged">Not imaged · Non imagé</span>' in details
    assert "Aucune injection coronaire gauche" in html and 'class="sw notimaged"' in html
    both = _preds()
    CustomPredictionService.apply_side_check(both, {"a": "Right Coronary", "b": "Left Coronary"}, ["a", "b"], dominance=None)
    assert "notimaged" not in SERVICE.render_html(both).split("</style>")[1]


# -- the score: inference side masking -------------------------------------------------------------------------------

def test_inference_side_allowed():
    side = torch.tensor([LEFT, RIGHT, UNKNOWN])
    assert inference_side_allowed("D2", side).tolist() == [True, False, True]
    assert inference_side_allowed("mid_rca", side).tolist() == [False, True, True]
    assert inference_side_allowed("pda", side).tolist() == [True, True, True]
    assert inference_side_allowed("pda", side, RIGHT).tolist() == [False, True, True]
    assert inference_side_allowed("posterolateral", side, LEFT).tolist() == [True, False, True]


class _Encoder(nn.Module):
    embed_dim = D

    def __init__(self):
        super().__init__()
        self.blocks = nn.ModuleList([nn.Linear(D, D)])


def _tiny_model(seed=0):
    """An IntegratedStudyModel with a stub encoder and decoder: every token is random, and the decoder paints the
    D2 class on a 24 px square in every video, so each video yields one D2 crop."""
    torch.manual_seed(seed)
    model = IntegratedStudyModel(_Encoder(), ALL_SEGMENTS).eval()
    for p in model.parameters():
        nn.init.normal_(p, std=0.5)
    gen = torch.Generator().manual_seed(seed)
    model.encode = lambda frames: torch.randn(frames.shape[0], 8 * (frames.shape[-1] // 16) ** 2, D, generator=gen)

    def decode(tokens, frames):
        b, t, h, w = frames.shape
        z = torch.zeros(b, t, 26, h, w)
        z[:, :, 0] = 5.0
        z[:, :, SEGMENT_CLASSES["D2"][0], 20:44, 20:44] = 10.0
        return z
    model.decode = decode
    return model


def _forward(model, **options):
    clips = [torch.rand(16, 64, 64), torch.rand(16, 64, 64)]
    with torch.inference_mode(), capture_pooling(model) as store:
        res = model.forward_study(clips, full_res=64, crop_res=32, crops_per_group=4, **options)
    return res, store


def test_masking_cuts_crops_only_on_runs_of_the_segment_side_and_zeroes_the_other_side():
    gi = ALL_SEGMENTS.index("D2")
    plain, plain_store = _forward(_tiny_model())
    assert sorted(s.video for s in plain["crop_specs"] if s.group == gi) == [0, 1]
    assert plain["side_masking_applied"] is False and plain_store["ungated_attention"] is None
    masked, store = _forward(_tiny_model(), inference_sides=[LEFT, RIGHT])
    assert [s.video for s in masked["crop_specs"] if s.group == gi] == [0]  # no D2 crop on the right run
    assert masked["side_masking_applied"] is True
    a = masked["bag_attention"][gi]  # instances: the left-run crop, full view 0 (left), full view 1 (right)
    assert a[2] == 0 and float(a.sum()) == pytest.approx(1.0) and bool((a[:2] > 0).all())
    rca = masked["bag_attention"][ALL_SEGMENTS.index("mid_rca")]  # no crop: full views only, the left one at 0
    assert rca[0] == 0 and rca[1] == pytest.approx(1.0)
    assert store["ungated_attention"] is not None and float(store["ungated_attention"][gi][2]) > 0
    shares = side_attention(SimpleNamespace(groups=ALL_SEGMENTS), store, [LEFT, RIGHT])
    assert shares["D2"]["opposite_side_attention"] == 0.0 and shares["D2"]["opposite_side_attention_unmasked"] > 0


def test_masking_without_a_run_of_the_segment_side_keeps_the_unmasked_reading():
    """A side with no run: those segments keep their crops and unmasked attention (the side check reports them)."""
    gi = ALL_SEGMENTS.index("D2")
    plain, _ = _forward(_tiny_model())
    masked, _ = _forward(_tiny_model(), inference_sides=[RIGHT, RIGHT])
    assert [s.video for s in masked["crop_specs"] if s.group == gi] == [0, 1]
    assert torch.equal(masked["bag_attention"][gi], plain["bag_attention"][gi])
    assert torch.allclose(masked["binary_probability"][gi], plain["binary_probability"][gi])


def test_all_runs_allowed_is_exactly_the_unmasked_computation():
    plain, _ = _forward(_tiny_model())
    same, store = _forward(_tiny_model(), inference_sides=[UNKNOWN, UNKNOWN])
    assert same["side_masking_applied"] is False and store["ungated_attention"] is None
    assert torch.equal(same["binary_probability"], plain["binary_probability"])
    assert torch.equal(same["severity"], plain["severity"])


# -- the service ---------------------------------------------------------------------------------------------------

def _dicom(sop):
    return SimpleNamespace(SOPInstanceUID=sop)


def test_run_sides_and_forward_options_follow_the_view_labels_and_the_config_flag(monkeypatch):
    views = {"a": "Left Coronary", "b": "Right Coronary", "c": "Other", "d": None}
    sides = CustomPredictionService.run_sides([_dicom(s) for s in "abcde"], views)
    assert sides == [LEFT, RIGHT, UNKNOWN, UNKNOWN, UNKNOWN]
    assert CustomPredictionService.run_sides([_dicom("a")], None) is None
    monkeypatch.setattr(CustomPredictionService, "model_config", {"SideMasking": {"enabled": True}})
    assert CustomPredictionService.forward_options(sides, RIGHT) == {"inference_sides": sides, "inference_dominance_side": RIGHT}
    assert CustomPredictionService.forward_options(None, RIGHT) == {}
    monkeypatch.setattr(CustomPredictionService, "model_config", {"SideMasking": {"enabled": False}})
    assert CustomPredictionService.forward_options(sides, RIGHT) == {}
    monkeypatch.setattr(CustomPredictionService, "model_config", {})
    assert CustomPredictionService.forward_options(sides, None) == {}


def test_the_shipped_configuration_states_the_side_masking_setting():
    config = json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))
    assert isinstance(config["SideMasking"]["enabled"], bool) and config["SideMasking"]["note"]


def test_a_stored_2_2_2_result_renders_again_and_bad_new_fields_are_refused():
    from report_input import ResultError, predictions_of
    preds = _preds(severity={"D2": 30.0}, prob={"D2": 0.9})
    preds["explainability"] = [{"segment": "D2", "has_crop": False, "no_side_view": "left",
                                "opposite_side_attention": 0.9, "max_full_view_attention": 0.3},
                               {**_crop_item(series_number="12", view_label="Left Coronary", opposite_side_attention=0.2,
                                             opposite_side_attention_unmasked=0.6),
                                "segment": "mid_rca", "images": None}]
    preds["side_attention"] = {"D2": {"opposite_side_attention": 0.9}}
    stored = json.loads(json.dumps(SERVICE.public(preds)))
    assert predictions_of({"predictions": stored})
    html = SERVICE.render_html(stored)
    assert "Series 12 · Left Coronary" in html and "No left coronary view" in html
    for key, bad in (("no_side_view", "centre"), ("opposite_side_attention", 1.5), ("series_number", "<b>" * 10),
                     ("view_label", 7)):
        broken = json.loads(json.dumps(stored))
        broken["explainability"][1][key] = bad
        with pytest.raises(ResultError, match=key):
            predictions_of({"predictions": broken})
