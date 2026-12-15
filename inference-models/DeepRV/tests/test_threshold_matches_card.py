"""The served abnormal-RV threshold (models/class_mapping.json) is the one stated on the model card."""

from __future__ import annotations

import json
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def test_class_mapping_threshold_matches_model_card() -> None:
    served = json.loads((ROOT / "models" / "class_mapping.json").read_text())["threshold"]
    facts = json.loads((ROOT / "data" / "model_facts.json").read_text())
    stated = facts["en"]["Warnings_and_limitations"]["Confidence_Scores"]
    card = float(re.search(r"threshold[^0-9]*([0-9]*\.?[0-9]+)", stated).group(1))
    assert served == card == 0.1


def test_model_info_and_facts_versions_agree() -> None:
    info = json.loads((ROOT / "data" / "model_info.json").read_text())
    facts = json.loads((ROOT / "data" / "model_facts.json").read_text())
    assert info["version"] == facts["en"]["Summary"]["Version"]
