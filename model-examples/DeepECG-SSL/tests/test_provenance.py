"""DeepECG-SSL artifact identity and build verification."""
import hashlib
import importlib.util
import json
import shutil
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import download_model  # noqa: E402

# DeepECG_Docker models/manifest.json at a4791308 (the revisions its tests pin).
DEEPECG_DOCKER_MANIFEST = {
    "wcr_77_classes": "1a29567e09e8ba38c6ad830e94b8e01f1057989f",
    "wcr_lvef_equal_under_40": "ebd9ecc4400504088831e5263747ab2cc355b924",
    "wcr_lvef_under_50": "f279a3692c575cb13b35d03024557975fe6da7cf",
    "wcr_afib_5y": "c3051308bded0d94cd76b0e34c39f3dc8d63882a",
}
BASE_SSL_SHA256 = "39985e904bfcc4e3fa58f3e631d84598c7228bfa821a3279109dc2e05f54383c"


def _config() -> dict:
    return json.loads((ROOT / "models/config.json").read_text(encoding="utf-8"))


def _manifest() -> dict:
    return json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))


def test_manifest_names_the_77_pattern_checkpoint_of_the_pinned_configuration():
    config, manifest = _config(), _manifest()
    head = config["Checkpoints"]["wcr_77_classes"]
    assert manifest["version"] == "1.0.0"
    assert manifest["provenance"] == {
        "sourceRepository": "HeartWise-AI/pacs-ai-backend",
        "sourceRevision": None,
        "modelRepository": head["repository"],
        "modelRevision": head["revision"],
        "weightsPath": head["file"],
        "weightsSha256": head["sha256"],
    }
    assert {name: entry["revision"] for name, entry in config["Checkpoints"].items()} == DEEPECG_DOCKER_MANIFEST
    assert all(entry["repository"] == f"heartwise/{name}" and entry["file"] == f"{name}.pt"
               and entry["path"] == f"{name}/{name}.pt" for name, entry in config["Checkpoints"].items())
    assert config["BaseCheckpoint"] == {"repository": "heartwise/wcr_77_classes",
                                        "revision": DEEPECG_DOCKER_MANIFEST["wcr_77_classes"],
                                        "file": "base_ssl.pt", "path": "wcr_77_classes/base_ssl.pt",
                                        "sha256": BASE_SSL_SHA256}
    assert list(config["Checkpoints"]) == list(json.loads((ROOT / "models/class_mapping.json").read_text()))
    if not (ROOT / "Dockerfile.local").is_file():
        return   # inside the image; the source checkout runs the rest of this test
    local = (ROOT / "Dockerfile.local").read_text()
    for key, value in [("MODEL_REPOSITORY", head["repository"]), ("MODEL_REVISION", head["revision"]),
                       ("WEIGHTS_PATH", head["file"]), ("WEIGHTS_SHA256", head["sha256"]),
                       ("MODEL_VERSION", manifest["version"])]:
        assert f'PACS_AI_{key}="{value}"' in local


def _fake_release(tmp_path: Path) -> Path:
    """models/ with the real config.json and stand-in checkpoints pinned by their hashes."""
    config = _config()
    for entry in [config["BaseCheckpoint"], *config["Checkpoints"].values()]:
        path = tmp_path / entry["path"]
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(entry["path"].encode())
        entry["sha256"] = hashlib.sha256(entry["path"].encode()).hexdigest()
    (tmp_path / "config.json").write_text(json.dumps(config))
    return tmp_path


def _manifest_args(models: Path) -> tuple:
    head = json.loads((models / "config.json").read_text())["Checkpoints"]["wcr_77_classes"]
    return head["repository"], head["revision"], head["file"], head["sha256"]


def test_verify_all_checks_the_five_files(tmp_path):
    models = _fake_release(tmp_path)
    verified = download_model.verify_all(models, *_manifest_args(models))
    assert sorted(p.relative_to(models).as_posix() for p in verified) == sorted(
        ["wcr_77_classes/base_ssl.pt"] + [f"{h}/{h}.pt" for h in DEEPECG_DOCKER_MANIFEST])
    (models / "wcr_afib_5y/wcr_afib_5y.pt").write_bytes(b"changed")
    with pytest.raises(ValueError, match="SHA-256 mismatch"):
        download_model.verify_all(models, *_manifest_args(models))
    (models / "wcr_afib_5y/wcr_afib_5y.pt").unlink()
    with pytest.raises(FileNotFoundError):
        download_model.verify_all(models, *_manifest_args(models))


@pytest.mark.parametrize("field", [0, 1, 2, 3])
def test_a_manifest_checkpoint_outside_the_configuration_is_refused(tmp_path, field):
    models = _fake_release(tmp_path)
    args = list(_manifest_args(models))
    args[field] = {0: "heartwise/other", 1: "0" * 40, 2: "other.pt", 3: "f" * 64}[field]
    with pytest.raises(ValueError, match="is not a checkpoint"):
        download_model.verify_all(models, *args)


def test_download_fetches_each_pinned_file_into_its_path(tmp_path, monkeypatch):
    models = _fake_release(tmp_path)
    source = tmp_path / "hub"
    calls = []

    def fake_download(repo_id, revision, filename, token, local_dir):
        calls.append((repo_id, revision, filename, token))
        target = Path(local_dir) / filename
        if not target.exists():
            shutil.copy(source / repo_id / filename, target)
        return str(target)

    config = json.loads((models / "config.json").read_text())
    for entry in [config["BaseCheckpoint"], *config["Checkpoints"].values()]:
        (source / entry["repository"]).mkdir(parents=True, exist_ok=True)
        shutil.move(models / entry["path"], source / entry["repository"] / entry["file"])
    import huggingface_hub
    monkeypatch.setattr(huggingface_hub, "hf_hub_download", fake_download)
    verified = download_model.download_model(None, *_manifest_args(models), output_dir=models)
    assert len(verified) == 5
    assert {(c[0], c[1], c[2]) for c in calls} == {
        (e["repository"], e["revision"], e["file"]) for e in [config["BaseCheckpoint"], *config["Checkpoints"].values()]}
    assert all(c[3] is None for c in calls)   # public repositories: no token needed


def test_token_file_is_optional(tmp_path):
    assert download_model.read_token(None) is None
    assert download_model.read_token(str(tmp_path / "absent")) is None
    (tmp_path / "empty").write_text("\n")
    assert download_model.read_token(str(tmp_path / "empty")) is None
    (tmp_path / "token").write_text("secret\n")
    assert download_model.read_token(str(tmp_path / "token")) == "secret"


def test_official_dockerfile_meets_the_release_contract():
    release_script = ROOT.parent.parent / "scripts" / "release-model.py"
    if not release_script.is_file():
        pytest.skip("release-model.py is not in this checkout (running inside the image)")
    spec = importlib.util.spec_from_file_location("release_model_for_test", release_script)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module   # its dataclasses look their module up here
    sys.path.insert(0, str(release_script.parent))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(release_script.parent))
        sys.modules.pop(spec.name, None)
    dockerfile, uses_secret = module.validate_dockerfile_contract(ROOT)
    assert dockerfile.name == "Dockerfile" and uses_secret
