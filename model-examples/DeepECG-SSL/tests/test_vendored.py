"""Files copied unchanged from DeepECG_Docker: the signal preprocessing, its logger and the threshold files
(models/wcr_77_classes_ecg_machine_diagnosis.json = thresholds/wcr_77_classes_ecg_machine_diagnosis.json,
models/digital_biomarker_final.json = thresholds/digital_biomarker_final.json). models/ecg_patterns.json holds
ECG_PATTERNS, ECG_CATEGORIES, WCR_COLUMN_CONVERSION and PTBXL_POWER_RATIO of its utils/constants.py.
Update them by copying the files of a newer DeepECG_Docker commit and these hashes."""
import hashlib
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DEEPECG_DOCKER_COMMIT = "a4791308f0796cd051ffeee78191602e1148952a"
VENDORED = {
    "utils/ecg_signal_processor.py": "66413251354a78ab84edbb94c847c01db92c5a764a65e2a3077e24f0951d01fb",
    "utils/log_config.py": "83dd67d313035777f7c140f6e57917ca268e4fc7b5c3cdec1b0a2ef11f0a4970",
    "models/wcr_77_classes_ecg_machine_diagnosis.json": "23c7fff26b65bd2f0926113f51b983264af8de61b3e9623fb5288e3d63486537",
    "models/digital_biomarker_final.json": "2150ea5780960c42a014c3a97b1bef442dfa03e82493548d386c40758f234495",
}


def test_vendored_files_are_unchanged_copies_of_deepecg_docker():
    for path, sha256 in VENDORED.items():
        assert hashlib.sha256((ROOT / path).read_bytes()).hexdigest() == sha256, path


def test_pattern_table_matches_the_threshold_file():
    patterns = json.loads((ROOT / "models/ecg_patterns.json").read_text(encoding="utf-8"))
    thresholds = json.loads((ROOT / "models/wcr_77_classes_ecg_machine_diagnosis.json").read_text(encoding="utf-8"))
    assert DEEPECG_DOCKER_COMMIT in patterns["source"]
    assert len(patterns["patterns"]) == len(set(patterns["patterns"])) == 77
    assert sorted(patterns["wcr_column_conversion"]) == list(range(77))
    members = [p for group in patterns["categories"].values() for p in group]
    assert set(members) == set(patterns["patterns"])
    # DeepECG_Docker lists one pattern in two categories; the report shows it under the last one.
    repeated = sorted({p for p in members if members.count(p) > 1})
    assert repeated == ["ST depression (anterior - V3-V4)"]
    assert set(thresholds) == set(patterns["patterns"]) | set(patterns["categories"])
    assert patterns["ptbxl_power_ratio"] == 3.003154
