"""DeepCORO-JEPA 2.3.1, model v26 (average of v16, v17 and v19): the second mask decoder, the v26 display files and thresholds,
and results of v19 that keep their own. Invented values; no weights are read."""
from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest
import torch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import display_calibration as dc  # noqa: E402
import report_compact  # noqa: E402
import report_html  # noqa: E402
from logic import PRESSURE_TEST_AUROC, CustomPredictionService  # noqa: E402
from test_logic_units import GROUPS  # noqa: E402
from test_v19_outputs import V19_THRESHOLDS, _res  # noqa: E402

NEVER = ["D2", "dist_lcx", "om1", "bx"]


def data(name: str) -> dict:
    return json.loads((ROOT / "data" / name).read_text(encoding="utf-8"))


@pytest.fixture
def tiny(monkeypatch):
    """The vendored study model with a ViT-tiny for the ViT-L encoder."""
    import integrated_model
    import integrated_multilayer as im
    sys.path.insert(0, str(ROOT / "models/deepcoro_model/echojepa_src"))
    from src.models import vision_transformer as vit

    def encoder(checkpoint=None, device="cpu"):
        return vit.vit_tiny(patch_size=integrated_model.PATCH, img_size=(224, 224), num_frames=integrated_model.N_FRAMES,
                            tubelet_size=integrated_model.TUBELET, use_rope=True, uniform_power=True, use_sdpa=True)
    monkeypatch.setattr(im, "load_encoder", encoder)
    torch.manual_seed(0)
    one = im.MultiLayerStudyModel(encoder(), GROUPS, 0, 128, [3, 7]).eval()
    payload = {"bundle_schema": im.BUNDLE_SCHEMA, "groups": GROUPS, "decoder_width": 128, "block_indices_zero_based": [3, 7],
               "physiology": None}
    return one, lambda state: im.multilayer_model_from_payload({**payload, "state_dict": state}).eval()


def with_views(state: dict, scale: float = 1.0) -> dict:
    return {**state, **{k.replace("mask_decoder.", "mask_decoder_views.", 1): v * scale for k, v in state.items() if k.startswith("mask_decoder.")}}


def test_the_second_mask_decoder_is_built_from_the_state_dict_and_loads_strictly(tiny):
    one, load = tiny
    state = dict(one.state_dict())
    assert load(state).mask_decoder_views is None
    two = load(with_views(state))
    assert two.mask_decoder_views is not None and set(two.state_dict()) == set(with_views(state))
    missing = with_views(state)
    del missing[next(k for k in missing if k.startswith("mask_decoder_views."))]
    with pytest.raises(RuntimeError):
        load(missing)


def test_the_second_mask_decoder_weights_the_views_and_the_first_one_keeps_the_crops(tiny):
    one, load = tiny
    state = dict(one.state_dict())
    clips = [torch.rand(16, 224, 224, generator=torch.Generator().manual_seed(i)) for i in range(2)]
    passes = []
    with torch.inference_mode():
        reference, same, other = (load(s) for s in (state, with_views(state), with_views(state, -3.0)))
        for model in (reference, same, other):
            count, encode = [], model.encode
            model.encode = lambda x, encode=encode, count=count: count.append(1) or encode(x)
            passes.append((model.forward_study(clips), len(count)))
            assert model._view_logits is None  # nothing is kept for the next study
    (a, n_a), (b, n_b), (c, n_c) = passes
    assert n_a == n_b == n_c <= 2  # no extra encoder pass
    assert torch.equal(a["severity"], b["severity"])  # two equal decoders: the output of one
    assert torch.equal(a["mask_logits"], c["mask_logits"])  # the returned masks are those of the first decoder
    assert not torch.equal(a["severity"], c["severity"])  # and the full views are weighted by the second one


def test_the_v26_display_files_are_validation_fits_of_the_served_weights():
    display, severe, chance = data("stenosis_display.json"), data("severe_display_thresholds.json"), data("severe_chance_calibration.json")
    assert {t["model_version"] for t in (display, severe, chance)} == {"v26"}
    assert (display["version"], severe["version"], chance["version"]) == ("cal2", "ppv50-2", "cir2")
    assert display["knots"] == {**display["knots"], "estimate_pct": [11.0, 23.0, 36.0, 49.0, 100], "display_pct": [20, 30, 50, 70, 100]}
    assert "validation split only" in display["provenance"]["dataset"].lower()
    assert all("validation only" in t["provenance"]["split"] for t in (severe, chance))
    assert set(severe["segments"]) == set(chance["segments"]) == set(GROUPS) - {"lvp"}
    assert [g for g, v in severe["segments"].items() if v["severe_threshold"] is None] == NEVER
    excerpt = json.loads((ROOT / "tests/fixtures/v26_1_thresholds_excerpt.json").read_text(encoding="utf-8"))
    assert excerpt["weights_sha256"] == data("model_info.json")["provenance"]["weightsSha256"]
    assert {g: v["significant_threshold"] for g, v in severe["segments"].items()} == {g: excerpt["prob_significant"][g] for g in severe["segments"]}
    for g in chance["segments"]:
        values = [dc.p_severe_calibrated({"prob_significant": p / 200}, g, "v26") for p in range(201)]
        assert values == sorted(values) and 0 <= values[0] <= values[-1] <= 1, g


def test_the_occluded_threshold_in_the_text_is_the_configured_one():
    config = json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))["Thresholds"]
    assert config["occluded_operating_point"] == "display_pi_045_epicardial"
    texts = [json.dumps(data(n), ensure_ascii=False) for n in ("stenosis_display.json", "severe_display_thresholds.json", "severe_chance_calibration.json")]
    assert "0.45" in texts[0] and not any("P(occluded) > 0.50" in t for t in texts)
    assert "P(occluded) > 0.45" in data("model_facts.json")["en"]["Warnings_and_limitations"]["Occlusion_display"]


def test_a_result_keeps_the_tables_figures_and_texts_of_its_own_model():
    assert (dc.chance_version("v26"), dc.chance_version("v19"), dc.chance_version("v15")) == ("cir2", "cir1", None)
    assert (dc.severe_table_version("v26"), dc.severe_table_version("v19")) == ("ppv50-2", "ppv50-1")
    assert dc.severe_threshold("mid_lad", "v26") != dc.severe_threshold("mid_lad", "v19")
    assert PRESSURE_TEST_AUROC["v26"][0] == "0.68" and PRESSURE_TEST_AUROC["v19"][0] == "0.71"
    assert {"v19", "v26"} <= set(report_html.MODEL_REPORT_FACTS) and set(report_compact.MODEL_TEXTS) == {"v19", "v26"}
    page = {}
    for model in ("v19", "v26"):
        preds = CustomPredictionService.postprocess(GROUPS, _res(prob={"D2": 0.3}), n_videos=4, thresholds=V19_THRESHOLDS, model_version=model,
                                                    unsupported=("lvp",), severe_anchor=True, possible_state=True)
        CustomPredictionService.add_final_reading(preds, enabled=True)
        page[model] = " ".join(CustomPredictionService.report_html(preds).split())
        assert f"DeepCORO-JEPA {model}-cal2</h1>" in page[model]
    assert "release rule was not met" in page["v19"] and "release rule was not met" not in page["v26"]
    assert "on the v26 validation set" in page["v26"] and "v19 validation set" not in page["v26"]
    assert "v26 validation set" not in page["v19"]


def test_the_ffr_ifr_block_quotes_the_auroc_of_the_result_model_in_both_languages():
    phys = {"ffr": 0.78, "ifr": 0.90, "ffr_abnormal": True, "ifr_abnormal": False, "ffr_abnormal_prob": 0.71, "ifr_abnormal_prob": 0.30,
            "ffr_abnormal_threshold": 0.5111, "ifr_abnormal_threshold": 0.622, "operating_point": "balanced"}
    for model, en, fr_text, others in (("v26", "0.68", "0,68", ("0.71", "0,71")), ("v19", "0.71", "0,71", ("0.68", "0,68"))):
        english, french = (report_compact.phys_block(phys, model, lang).split("</dl>")[1] for lang in ("en", "fr"))
        both_languages = report_compact.phys_block(phys, model).split("</dl>")[1]
        assert f"Test AUROC about {en}. " in english and f"AUROC test environ {fr_text}. " in french
        assert f"Test AUROC about {en}. " in both_languages
        assert not any(o in text for o in others for text in (english, french, both_languages)), model


def test_the_lower_memory_model_gives_the_same_outputs_in_one_encoder_call_per_pass(tiny):
    """reduce_inference_memory: same state dict keys, same number of encoder calls, outputs equal up to rounding. On the CPU,
    without autocast, the bfloat16 step is undone here; its equality under GPU autocast is measured on real studies."""
    import integrated_multilayer as im
    one, load = tiny
    state = with_views(dict(one.state_dict()), 0.5)
    plain, low = load(state), load(state)
    with pytest.raises(RuntimeError):
        im.reduce_inference_memory(load(state).train())
    im.reduce_inference_memory(low, clips_per_block=2)
    assert low.enc.blocks[0].mlp.fc1.weight.dtype == torch.bfloat16 and low.enc.blocks[0].norm1.weight.dtype == torch.float32
    assert {k: v.shape for k, v in low.state_dict().items()} == {k: v.shape for k, v in plain.state_dict().items()}
    with pytest.raises(RuntimeError):
        im.reduce_inference_memory(low)
    low.float()
    low.load_state_dict(state, strict=True)
    calls = []
    low.enc.register_forward_hook(lambda *_: calls.append(1))
    clips = [torch.rand(16, 64, 64) for _ in range(5)]
    with torch.inference_mode():
        a, b = (m(clips, full_res=224, crop_res=224, max_full_views=12, crops_per_group=1) for m in (plain, low))
    assert len(calls) == b["encoder_passes"] == a["encoder_passes"]
    for key in ("severity", "binary_logits", "mask_logits", "mask_fractions"):
        assert torch.allclose(a[key].float(), b[key].float(), atol=1e-3, rtol=1e-3), key


def test_the_gpu_cache_limit_is_a_share_of_the_card(monkeypatch):
    import logic
    seen = []
    monkeypatch.setattr(torch.cuda, "empty_cache", lambda: None)
    monkeypatch.setattr(torch.cuda, "set_per_process_memory_fraction", seen.append)
    for total_mib in (22000, 8000):
        monkeypatch.setattr(torch.cuda, "get_device_properties", lambda _, t=total_mib: type("P", (), {"total_memory": t * 2**20}))
        logic.limit_gpu_cache()
    assert seen == [logic.GPU_RESERVED_LIMIT_MIB / 22000, 1.0]
