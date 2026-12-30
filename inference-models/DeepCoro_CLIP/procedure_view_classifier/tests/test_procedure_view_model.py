"""Vendored network and preprocessing: structure, sampling and strict loading. Random weights, no patient data."""

import sys
from pathlib import Path

import cv2
import numpy as np
import pytest
import torch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from models import procedure_view as pv


def test_uniform16_sampling_spans_the_video_and_repeats_short_ones():
    assert pv.clip_indices(16).tolist() == list(range(16))
    assert pv.clip_indices(61).tolist() == list(range(0, 61, 4))
    assert pv.clip_indices(2).tolist() == [0] * 8 + [1] * 8
    with pytest.raises(ValueError):
        pv.clip_indices(0)


def test_clip_is_the_full_frame_bilinear_and_scaled_to_one():
    frames = np.random.default_rng(0).integers(0, 256, (20, 448, 448), dtype=np.uint8)
    clip = pv.frames_to_clip(frames)
    assert clip.shape == (16, 224, 224) and clip.dtype == torch.float16
    first = frames[0].astype(np.float32).reshape(224, 2, 224, 2).mean((1, 3)) / 255
    assert np.allclose(clip[0].float().numpy(), first, atol=1e-3)
    with pytest.raises(ValueError):
        pv.frames_to_clip(frames.astype(np.uint16))


def test_rgb_frames_become_grayscale():
    rgb = np.random.default_rng(1).integers(0, 256, (2, 8, 8, 3), dtype=np.uint8)
    assert np.array_equal(pv.to_grayscale(rgb)[1], cv2.cvtColor(rgb[1], cv2.COLOR_RGB2GRAY))
    gray = rgb[..., 0]
    assert pv.to_grayscale(gray) is gray


def test_training_video_encoding_keeps_geometry_and_is_close_to_the_input():
    y, x = np.mgrid[0:64, 0:96]
    frames = np.stack([(x + y + 5 * i).astype(np.uint8) for i in range(5)])
    encoded = pv.training_video_frames(frames)
    assert encoded.shape == frames.shape and encoded.dtype == np.uint8
    assert np.abs(encoded.astype(int) - frames).mean() < 3
    assert not np.array_equal(encoded, frames)  # lossy, like the training videos


@pytest.fixture
def small_checkpoint(tmp_path, monkeypatch):
    """The real architecture with one encoder block, so the test needs no checkpoint and little memory."""
    full = pv.VisionTransformer
    monkeypatch.setattr(pv, "VisionTransformer", lambda: full(depth=1))
    torch.manual_seed(0)
    network = pv.ProcedureViewNetwork()
    path = tmp_path / "best.pt"
    torch.save(network.state_dict(), path)
    return path, network


def test_checkpoint_loads_strictly_and_returns_every_head(small_checkpoint):
    path, network = small_checkpoint
    model = pv.ProcedureViewModel(str(path), "cpu")
    out = model(torch.rand(2, 16, 224, 224).half())
    assert {k: v.shape for k, v in out.items()} == {
        "phase3": (2, 3), "main_structure": (2, 12), "projection": (2, 12), "contrast_t": (2,), "dominance_t": (2,),
        "stent_soft": (2,), "angles": (2, 4)}
    assert all(v.dtype == np.float32 for v in out.values())
    for head in pv.SOFTMAX_HEADS:
        assert np.allclose(out[head].sum(1), 1, atol=1e-5)
    state = network.state_dict()
    state.pop("probe.q")
    torch.save(state, path)
    with pytest.raises(RuntimeError, match="probe.q"):
        pv.ProcedureViewModel(str(path), "cpu")


def test_gpu_weights_are_stored_in_bfloat16_except_norms_embeddings_and_probe_attention(small_checkpoint):
    _, network = small_checkpoint
    before = {k: v.clone() for k, v in network.state_dict().items()}
    pv.store_autocast_weights(network)
    after = network.state_dict()
    assert after.keys() == before.keys()
    halved = {k for k, v in after.items() if v.dtype == torch.bfloat16}
    assert {"enc.blocks.0.attn.qkv.weight", "enc.patch_embed.proj.weight", "probe.out.phase3.weight"} <= halved
    assert not [k for k in halved if "norm" in k or ".att." in k or k in ("probe.q", "probe.pos_s", "probe.pos_t")]
    assert all(torch.equal(after[k], v.to(after[k].dtype)) for k, v in before.items())


def test_released_checkpoint_layout():
    with torch.device("meta"):
        state = pv.ProcedureViewNetwork().state_dict()
    assert sum(k.startswith("enc.blocks.") for k in state) == 24 * 12
    assert state["enc.patch_embed.proj.weight"].shape == (1024, 3, 2, 16, 16)
    assert state["probe.q"].shape == (1, 7, 512)
    assert list(pv.HEADS) == ["phase3", "main_structure", "projection", "contrast_t", "dominance_t", "stent_soft", "angles"]
