"""Procedure phase of one run, identical to the reference labelling of the archive.

Reference: procedure_phase_train_v1/fullrun/merge_build.py (quoted in tests/test_phase_rule.py).
"unknown" is a coronary run without contrast whose device probability is not decisive.
Post-PCI is never predicted here: it comes from the order of the runs (logic._assign_procedure_status).
"""

from __future__ import annotations

import numpy as np

CORONARY_CLASSES = (0, 1)  # main_structure indices: left, right coronary
CONTRAST_THRESHOLD = 0.5


def procedure_phase(p_device, p_not_coronary, p_contrast, main_structure, rule) -> np.ndarray:
    """Phase label of each run. Probabilities are compared as float32, as the reference does."""
    p_device, p_not_coronary, p_contrast = (
        np.atleast_1d(np.asarray(p, dtype=np.float32)) for p in (p_device, p_not_coronary, p_contrast)
    )
    contrast = p_contrast >= CONTRAST_THRESHOLD
    device = np.where(contrast, p_device >= rule.device_threshold_contrast, p_device >= rule.device_threshold_no_contrast)
    not_coronary = (p_not_coronary >= rule.not_coronary_threshold) | ~np.isin(np.atleast_1d(main_structure), CORONARY_CLASSES)
    return np.where(
        not_coronary, "not_coronary", np.where(device, "device", np.where(contrast, "diagnostic", "unknown"))
    )
