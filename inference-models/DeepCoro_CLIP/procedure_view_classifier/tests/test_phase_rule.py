"""The phase rule equals the reference labelling. Synthetic probabilities only.

Reference, procedure_phase_train_v1/fullrun/merge_build.py (SHA-256 in data/weights_provenance.json):

    con=pred.p_contrast.values>=0.5; dev=np.where(con,pred.p_device.values>=th['t_contrast'],pred.p_device.values>=th['t_no_contrast'])
    nc=(pred.p_notcor.values>=0.5)|~np.isin(o.v2_main_structure.values,['left_coronary','right_coronary'])
    o['v2_phase']=np.where(~okv,None,np.where(nc,'not_coronary',np.where(dev,'device',np.where(con,'diagnostic','unknown'))))

with th = unknown_rule_thresholds.json: t_contrast 0.1878, t_no_contrast 0.9967. (~okv are unreadable videos,
which the container refuses instead of labelling.)
"""

import json
import sys
from pathlib import Path

import numpy as np
import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from utils.http_utils import Config
from utils.phase_rule import procedure_phase

RULE = Config(**json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))).phase_rule
LEFT, RIGHT, OTHER, GRAFT = 0, 1, 2, 3


def reference_phase(p_device, p_notcor, p_contrast, structure_names):
    con = p_contrast >= 0.5
    dev = np.where(con, p_device >= 0.1878, p_device >= 0.9967)
    nc = (p_notcor >= 0.5) | ~np.isin(structure_names, ["left_coronary", "right_coronary"])
    return np.where(nc, "not_coronary", np.where(dev, "device", np.where(con, "diagnostic", "unknown")))


@pytest.mark.parametrize("p_device, p_notcor, p_contrast, structure, expected", [
    (0.1878, 0.0, 0.5, LEFT, "device"),          # thresholds are inclusive
    (0.1877, 0.0, 0.5, RIGHT, "diagnostic"),
    (0.9967, 0.0, 0.4999, LEFT, "device"),
    (0.9966, 0.0, 0.4999, RIGHT, "unknown"),
    (0.0, 0.0, 0.0, LEFT, "unknown"),
    (0.1878, 0.5, 0.9, LEFT, "not_coronary"),    # not coronary wins over the device call
    (0.5, 0.4999, 0.9, LEFT, "device"),
    (0.9999, 0.0, 0.9, GRAFT, "not_coronary"),   # so does a non-coronary structure
    (0.0, 0.0, 0.0, OTHER, "not_coronary"),
])
def test_phase_boundaries(p_device, p_notcor, p_contrast, structure, expected):
    assert procedure_phase(p_device, p_notcor, p_contrast, structure, RULE).tolist() == [expected]


def test_phase_equals_the_reference_on_random_and_boundary_float32_values():
    rng = np.random.default_rng(0)
    edges = np.array([0.1878, 0.9967, 0.5], dtype=np.float32)
    pool = np.concatenate([rng.random(4000, dtype=np.float32), edges, np.nextafter(edges, np.float32(0)),
                           np.nextafter(edges, np.float32(1))])
    p_device, p_notcor, p_contrast = (rng.choice(pool, 200_000) for _ in range(3))
    boundary = rng.random(200_000) < 0.5
    p_device[boundary] = rng.choice(pool[4000:], boundary.sum())
    structure = rng.integers(0, 12, 200_000) * (rng.random(200_000) < 0.3)
    names = np.array(["left_coronary", "right_coronary", *"cdefghijkl"])[structure]
    expected = reference_phase(p_device, p_notcor, p_contrast, names)
    assert set(expected) == {"not_coronary", "device", "diagnostic", "unknown"}
    assert np.array_equal(procedure_phase(p_device, p_notcor, p_contrast, structure, RULE), expected)


def test_unknown_always_means_no_contrast():
    p = np.linspace(0, 1, 101, dtype=np.float32)
    device, contrast = (m.ravel() for m in np.meshgrid(p, p))
    phase = procedure_phase(device, np.zeros_like(device), contrast, np.zeros(device.size, int), RULE)
    assert (contrast[phase == "unknown"] < 0.5).all() and (contrast[phase == "diagnostic"] >= 0.5).all()
