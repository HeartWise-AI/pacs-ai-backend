"""Checkpoint identity: downloader pins, provenance file, manifest and served contract agree. No weights needed."""

import hashlib
import json
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import download_model  # noqa: E402
from utils.diagnostic_contract import verified_preprocessing_contract  # noqa: E402


def _json(relative):
    return json.loads((ROOT / relative).read_text(encoding="utf-8"))


MANIFEST, CONFIG, SOURCES = _json("data/model_info.json"), _json("models/config.json"), _json("data/weights_provenance.json")
CONTRACT = MANIFEST["preprocessingContract"]


def test_every_record_names_the_same_checkpoint():
    pinned = download_model.EXPECTED_WEIGHTS_SHA256
    assert pinned == CONTRACT["weightsSha256"] == SOURCES["weights"]["sha256"]
    assert download_model.EXPECTED_WEIGHTS_PATH == CONFIG["model_path"] == SOURCES["weights"]["file"]
    assert download_model.EXPECTED_REPOSITORY == SOURCES["weights"]["intendedRepository"]


def test_manifest_provenance_is_absent_or_complete():
    """No placeholder: the block is added with the real Hugging Face commit once the weights are uploaded."""
    if "provenance" not in MANIFEST:
        assert "Not uploaded" in SOURCES["weights"]["publication"]
        return
    provenance = MANIFEST["provenance"]
    assert provenance["sourceRepository"] == "HeartWise-AI/pacs-ai-backend" and provenance["sourceRevision"] is None
    download_model.require_hub_identity(provenance["modelRepository"], provenance["modelRevision"])
    download_model.require_weights_identity(provenance["weightsPath"], provenance["weightsSha256"])


def test_contract_pins_the_committed_class_mapping_and_the_phase_rule():
    mapping = (ROOT / "models" / CONFIG["class_mapping"]).read_bytes()
    assert hashlib.sha256(mapping).hexdigest() == CONTRACT["classMappingSha256"]
    assert CONTRACT["phaseRule"] == {
        "notCoronaryThreshold": 0.5, "deviceThresholdContrast": 0.1878, "deviceThresholdNoContrast": 0.9967}
    assert list(CONFIG["phase_rule"].values()) == [0.5, 0.1878, 0.9967]


def test_vendored_files_exist_and_sources_have_checksums():
    for name, sources in SOURCES["vendored"].items():
        assert (ROOT / name).is_file()
        assert sources and all(re.fullmatch(r"[0-9a-f]{64}", digest) for digest in sources.values())
    license_sha = hashlib.sha256((ROOT / "models/ECHOJEPA_LICENSE").read_bytes()).hexdigest()
    assert license_sha in SOURCES["vendored"]["models/ECHOJEPA_LICENSE"].values()


@pytest.fixture
def synthetic_weights(tmp_path, monkeypatch):
    source = tmp_path / "nas" / "best.pt"
    source.parent.mkdir()
    source.write_bytes(b"synthetic weights")
    monkeypatch.setattr(download_model, "EXPECTED_WEIGHTS_SHA256", hashlib.sha256(b"synthetic weights").hexdigest())
    return source


def test_local_file_is_copied_only_when_its_bytes_match(synthetic_weights, tmp_path):
    output = tmp_path / "models"
    assert download_model.copy_local_file(synthetic_weights, output).read_bytes() == b"synthetic weights"
    (output / "best.pt").unlink()
    synthetic_weights.write_bytes(b"changed")
    with pytest.raises(ValueError, match="SHA-256 mismatch"):
        download_model.copy_local_file(synthetic_weights, output)
    assert list(output.iterdir()) == []


def test_hub_download_requires_the_pinned_repository_and_an_immutable_commit(synthetic_weights, tmp_path, monkeypatch):
    import types
    calls = []

    def hf_hub_download(**kwargs):
        calls.append(kwargs)
        Path(kwargs["local_dir"], kwargs["filename"]).write_bytes(synthetic_weights.read_bytes())

    monkeypatch.setitem(sys.modules, "huggingface_hub", types.SimpleNamespace(hf_hub_download=hf_hub_download))
    repository, revision = download_model.EXPECTED_REPOSITORY, "a" * 40
    for bad in [("heartwise/VasoVision", revision), (repository, "main"), (repository, None)]:
        with pytest.raises(ValueError):
            download_model.download_from_hub("token", *bad, tmp_path)
    assert not calls
    download_model.download_from_hub("token", repository, revision, tmp_path)
    assert calls[0]["revision"] == revision
    synthetic_weights.write_bytes(b"changed")
    with pytest.raises(ValueError, match="SHA-256 mismatch"):
        download_model.download_from_hub("token", repository, revision, tmp_path)


def test_other_weights_identities_are_refused():
    download_model.require_weights_identity("best.pt", download_model.EXPECTED_WEIGHTS_SHA256)
    for identity in [("best.pt", "0" * 64), ("vaso_vision.pt", download_model.EXPECTED_WEIGHTS_SHA256)]:
        with pytest.raises(ValueError):
            download_model.require_weights_identity(*identity)


def test_served_contract_requires_actual_hashes_and_a_pinned_source(tmp_path):
    models = tmp_path / "models"
    models.mkdir()
    (models / "weights.pt").write_bytes(b"weights")
    (models / "mapping.json").write_bytes(b"mapping")
    declared = {**CONTRACT, "weightsSha256": hashlib.sha256(b"weights").hexdigest(),
                "classMappingSha256": hashlib.sha256(b"mapping").hexdigest()}
    verified = verified_preprocessing_contract(tmp_path, declared, "weights.pt", "mapping.json", "a" * 40)
    assert verified == {**declared, "sourceRevision": "a" * 40}
    with pytest.raises(ValueError, match="source revision"):
        verified_preprocessing_contract(tmp_path, declared, "weights.pt", "mapping.json", None)
    (models / "weights.pt").write_bytes(b"changed")
    with pytest.raises(ValueError, match="does not match"):
        verified_preprocessing_contract(tmp_path, declared, "weights.pt", "mapping.json", "a" * 40)
