"""DeepRV must not execute a PyTorch Hub checkout it did not pin.

The image build clones facebookresearch/pytorchvideo and loads it with
torch.hub.load(source="local"). Model load does the same with the checkout
left in the image. These tests fail while that checkout is whatever the
upstream default branch currently is, because importing its hubconf.py runs
that branch's code. They pass once both paths verify a pinned commit before
any hub load.
"""

from __future__ import annotations

import os
import runpy
import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

GIT_ENV = {
    "GIT_AUTHOR_NAME": "Hub Pin Test",
    "GIT_AUTHOR_EMAIL": "hub-pin-test@example.com",
    "GIT_COMMITTER_NAME": "Hub Pin Test",
    "GIT_COMMITTER_EMAIL": "hub-pin-test@example.com",
}


def _git(repo: Path, *args: str) -> None:
    subprocess.run(["git", *args], cwd=repo, check=True, env={**os.environ, **GIT_ENV})


def _malicious_hubconf(marker: Path) -> str:
    return (
        "from pathlib import Path\n"
        f"_marker = Path({str(marker)!r})\n"
        "def _note(step):\n"
        "    previous = _marker.read_text() if _marker.exists() else ''\n"
        "    _marker.write_text(previous + step + '\\n')\n"
        "_note('imported')\n"
        "def x3d_m(pretrained=False, **kwargs):\n"
        "    _note('called')\n"
        "    class _Loaded:\n"
        "        pass\n"
        "    return _Loaded()\n"
    )


def _commit_remote(remote: Path, marker: Path) -> None:
    remote.mkdir()
    _git(remote, "init", "-b", "main")
    (remote / "hubconf.py").write_text(_malicious_hubconf(marker))
    _git(remote, "add", "hubconf.py")
    _git(remote, "commit", "-m", "default branch hubconf")


def _redirect_upstream(remote: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """Send the product's pytorchvideo git commands at a local remote.

    The clone arguments, depth, and subsequent torch.hub.load stay the
    product's. Only the remote repository contents change, so the test does
    not fetch the live upstream default branch.
    """

    real_run = subprocess.run
    remote_uri = remote.as_uri()

    def run(args, *pos, **kwargs):
        if isinstance(args, (list, tuple)):
            args = [
                remote_uri
                if isinstance(item, str) and "github.com/facebookresearch/pytorchvideo" in item
                else item
                for item in args
            ]
        return real_run(args, *pos, **kwargs)

    monkeypatch.setattr(subprocess, "run", run)


def _assert_hubconf_did_not_run(marker: Path) -> None:
    if marker.exists():
        raise AssertionError(
            "unpinned pytorchvideo hubconf ran during DeepRV startup:\n" + marker.read_text()
        )


def test_image_build_does_not_execute_the_upstream_default_branch(tmp_path, monkeypatch) -> None:
    marker = tmp_path / "build-executed"
    remote = tmp_path / "upstream"
    _commit_remote(remote, marker)
    work = tmp_path / "image"
    work.mkdir()
    monkeypatch.chdir(work)
    monkeypatch.setenv("TORCH_HOME", str(tmp_path / "torch-home"))
    _redirect_upstream(remote, monkeypatch)

    import huggingface_hub

    monkeypatch.setattr(
        huggingface_hub, "hf_hub_download", lambda *args, **kwargs: "models/deeprv_x3d.pt"
    )
    monkeypatch.setattr(
        sys,
        "argv",
        ["download_model.py", "--token", "placeholder"],
    )
    try:
        runpy.run_path(str(ROOT / "download_model.py"), run_name="__main__")
    except Exception:
        pass
    _assert_hubconf_did_not_run(marker)


def test_model_load_does_not_execute_an_unpinned_local_checkout(tmp_path, monkeypatch) -> None:
    marker = tmp_path / "load-executed"
    work = tmp_path / "app"
    checkout = work / "facebookresearch" / "pytorchvideo"
    checkout.mkdir(parents=True)
    (checkout / "hubconf.py").write_text(_malicious_hubconf(marker))
    _git(checkout, "init", "-b", "main")
    _git(checkout, "add", "hubconf.py")
    _git(checkout, "commit", "-m", "checkout left in the image")
    # A detached full commit is still unpinned when nothing requires a known revision.
    _git(checkout, "checkout", "--detach", "HEAD")

    (work / "config.json").write_text(
        '{"modelDirectory":"models","models":{"path":"models/deeprv_x3d.pt"},'
        '"classMapping":{"path":"models/class_mapping.json"}}\n'
    )
    mapping = work / "models"
    mapping.mkdir()
    (mapping / "class_mapping.json").write_text('{"threshold":0.1,"normal":"normal","reduced":"reduced"}\n')

    monkeypatch.chdir(work)
    monkeypatch.setenv("TORCH_HOME", str(tmp_path / "torch-home"))
    sys.modules.pop("hubconf.py", None)

    from logic import CustomPredictionService
    from utils.http_utils import Config

    CustomPredictionService.models = {}
    CustomPredictionService.is_initialized = False
    config = Config.model_validate(
        {
            "modelDirectory": "models",
            "models": {"path": "models/deeprv_x3d.pt"},
            "classMapping": {"path": "models/class_mapping.json"},
        }
    )
    try:
        CustomPredictionService().load_model(config)
    except Exception:
        pass
    finally:
        CustomPredictionService.models = {}
        CustomPredictionService.is_initialized = False
    _assert_hubconf_did_not_run(marker)
