import os
import shutil
import argparse
import subprocess
from pathlib import Path

PYTORCHVIDEO_REMOTE = "https://github.com/facebookresearch/pytorchvideo.git"
PYTORCHVIDEO_REVISION = "7da857b418b0e05fc4005907038695b247219b3a"
PYTORCHVIDEO_HUB_DIR = Path("facebookresearch/pytorchvideo")


def download_model(token):
    from huggingface_hub import hf_hub_download

    # Retrieve the Hugging Face API key from environment (required at build time)
    if not token:
        raise ValueError("HF_API_KEY environment variable is not set")

    repo_id = "heartwise/DeepRV_x3d"
    file_name = "deeprv_x3d.pt"
    output_dir = "models"

    # Ensure the models directory exists
    os.makedirs(output_dir, exist_ok=True)

    # Download the model file into the models directory
    model_path = hf_hub_download(
        repo_id=repo_id, filename=file_name, token=token, local_dir=output_dir
    )
    print(f"Downloaded model weights to {model_path}")


def pytorchvideo_head(hub_dir: Path = PYTORCHVIDEO_HUB_DIR) -> Path:
    """Return hub_dir if it is the pinned pytorchvideo checkout, so torch.hub.load may import it."""
    # A detached checkout records the commit itself in HEAD; no git binary needed.
    head = (hub_dir / ".git" / "HEAD").read_text(encoding="utf-8").strip()
    if head != PYTORCHVIDEO_REVISION:
        raise ValueError(
            f"pytorchvideo hub repository is at {head!r}, expected {PYTORCHVIDEO_REVISION}"
        )
    if not (hub_dir / "hubconf.py").is_file():
        raise FileNotFoundError(f"pytorchvideo hubconf.py is missing in {hub_dir}")
    return hub_dir


def install_pytorchvideo_hub(hub_dir: Path = PYTORCHVIDEO_HUB_DIR) -> None:
    """Check out the pinned pytorchvideo commit for torch.hub source="local".

    Nothing from the checkout is imported at build time: logic.py builds x3d_m
    without the Kinetics weights, since the DeepRV checkpoint replaces every tensor.
    """
    if hub_dir.exists():
        shutil.rmtree(hub_dir)
    hub_dir.mkdir(parents=True)
    for command in (
        ("git", "init", "--quiet"),
        ("git", "remote", "add", "origin", PYTORCHVIDEO_REMOTE),
        ("git", "fetch", "--quiet", "--depth", "1", "origin", PYTORCHVIDEO_REVISION),
        ("git", "checkout", "--quiet", "--detach", "FETCH_HEAD"),
    ):
        subprocess.run(command, cwd=hub_dir, check=True)
    resolved = subprocess.run(
        ("git", "rev-parse", "HEAD"), cwd=hub_dir, check=True, capture_output=True, text=True
    ).stdout.strip()
    if resolved != PYTORCHVIDEO_REVISION:
        raise ValueError(f"pytorchvideo checkout resolved to {resolved}")
    pytorchvideo_head(hub_dir)
    print(f"Checked out {PYTORCHVIDEO_REMOTE}@{PYTORCHVIDEO_REVISION}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--token", type=str, required=True)
    args = parser.parse_args()
    token = args.token
    
    download_model(token)
    install_pytorchvideo_hub()
