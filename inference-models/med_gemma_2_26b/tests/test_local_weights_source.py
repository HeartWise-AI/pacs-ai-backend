"""download_model.py --source-dir: copy the pinned files from a local copy (the lab NAS) and verify sha256."""
import hashlib
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

import download_model as dm  # noqa: E402


def _fake_release(tmp_path, monkeypatch, corrupt: str | None = None) -> Path:
    """A local folder with one weights file and two companions whose sha256 the module is told to expect."""
    source = tmp_path / "nas"
    source.mkdir()
    names = [dm.EXPECTED_WEIGHTS_PATH, "config.json", "tokenizer.json"]
    shas = {}
    for name in names:
        data = f"bytes of {name}".encode()
        shas[name] = hashlib.sha256(data).hexdigest()
        (source / name).write_bytes(b"tampered" if name == corrupt else data)
    monkeypatch.setattr(dm, "COMPANION_FILES", {n: shas[n] for n in names[1:]})
    monkeypatch.setattr(dm.urllib.request, "urlopen",
                        lambda *a, **k: pytest.fail("must not download when a local source is given"))
    return source, shas[dm.EXPECTED_WEIGHTS_PATH]


def test_local_source_copies_and_verifies_every_file_without_network(tmp_path, monkeypatch):
    source, weights_sha = _fake_release(tmp_path, monkeypatch)
    out = tmp_path / "models"
    files = dm.download_model(dm.EXPECTED_REPOSITORY, dm.EXPECTED_REVISION, dm.EXPECTED_WEIGHTS_PATH, weights_sha,
                              out, source)
    assert sorted(p.name for p in files) == sorted(p.name for p in source.iterdir())
    assert dm.verify_artifacts(out, dm.EXPECTED_WEIGHTS_PATH, weights_sha)
    assert not list(out.glob("*.part"))


def test_local_source_with_a_wrong_file_is_refused(tmp_path, monkeypatch):
    source, weights_sha = _fake_release(tmp_path, monkeypatch, corrupt="config.json")
    with pytest.raises(ValueError, match="SHA-256 mismatch for config.json"):
        dm.download_model(dm.EXPECTED_REPOSITORY, dm.EXPECTED_REVISION, dm.EXPECTED_WEIGHTS_PATH, weights_sha,
                          tmp_path / "models", source)
    assert not (tmp_path / "models" / "config.json").exists()


def test_empty_source_dir_falls_back_to_the_pinned_download(tmp_path, monkeypatch):
    empty = tmp_path / "nas-weights"
    empty.mkdir()
    calls = {}
    monkeypatch.setattr(dm, "download_model", lambda *a: calls.setdefault("args", a))
    monkeypatch.setattr(sys, "argv", ["download_model.py", "--repository", dm.EXPECTED_REPOSITORY,
                                      "--revision", dm.EXPECTED_REVISION, "--weights-path", dm.EXPECTED_WEIGHTS_PATH,
                                      "--weights-sha256", "0" * 64, "--source-dir", str(empty)])
    dm.main()
    assert calls["args"][-1] is None  # empty build-context stage -> Hugging Face


def test_dockerfile_offers_the_nas_build_context_and_keeps_the_token_secret():
    dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
    assert "FROM scratch AS nas-weights" in dockerfile
    assert "--mount=type=bind,from=nas-weights,target=/nas-weights" in dockerfile
    assert "--mount=type=secret,id=hf_token" in dockerfile and "--source-dir /nas-weights" in dockerfile
