"""The scoring code and the release manifest are VentricAI's, unchanged (models/ventricai.json names the revision)."""
import hashlib
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# sha256 of the files at HeartWise-AI/VentricAI 39dfa452f880b274a43fa8724c5f2e5f61fac293
VENDORED = {
    "vendor/ventricai_validate/__init__.py": "9216220f8f4d0798b723cbd80aaef70752f6680e12d5208937f49d167f8a1b49",
    "vendor/ventricai_validate/spec.py": "0388e82bc537fd8fd8b0b21360f7da3bf1ac87df7b2410755784d7df041f3060",
    "vendor/ventricai_validate/score.py": "cbb90beb5694ef09677b5aada10e55d3e364b102948b567756478a99df2bacc3",
    "vendor/ventricai_validate/harmonize.py": "3c84480f0f6bc1ab598bd382e2e49bd95731a49027d11c4b7fa60411d7a84098",
    "vendor/ai_rules.json": "e64e8ef70c6d8c823373adf845a31321138bda8ddc2404514879750f51307be7",
    "artifacts/manifest.json": "4a6f211d34f9b9d83220b5bfa14a7ea774786bd4e46dd769590c99ccda4cbc4c",
}


def test_vendored_files_are_unchanged():
    for path, sha in VENDORED.items():
        assert hashlib.sha256((ROOT / path).read_bytes()).hexdigest() == sha, path


def test_config_names_the_vendored_revision():
    config = json.loads((ROOT / "models" / "ventricai.json").read_text())
    assert config["source"]["revision"] == "39dfa452f880b274a43fa8724c5f2e5f61fac293"


def test_served_models_passed_their_export_check():
    manifest = json.loads((ROOT / "artifacts" / "manifest.json").read_text())
    config = json.loads((ROOT / "models" / "ventricai.json").read_text())
    for name in config["models"]:
        assert manifest["models"][name]["check"]["pass"] is True
