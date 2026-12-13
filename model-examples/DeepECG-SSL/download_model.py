"""Download and verify the DeepECG-SSL (WCR) checkpoints.

The release manifest (data/model_info.json provenance) names one checkpoint: the 77-pattern head of
heartwise/wcr_77_classes (``--repository``/``--revision``/``--weights-path``/``--weights-sha256``). The
other heads come from their own Hugging Face repositories, each pinned in models/config.json
(repository, revision, file, SHA-256); the SSL backbone all four heads were fine-tuned from
(``base_ssl.pt``, byte-identical in the four repositories) is taken once from heartwise/wcr_77_classes.
These are the repositories and revisions of DeepECG_Docker models/manifest.json. A missing file or a
different byte fails the build.

Local layout under --output-dir (models/): <head>/<head>.pt and wcr_77_classes/base_ssl.pt.
"""
import argparse
import hashlib
import json
from pathlib import Path

CONFIG_NAME = "config.json"


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as checkpoint:
        for chunk in iter(lambda: checkpoint.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def verify_weights(output_dir: Path, path: str, expected_sha256: str) -> Path:
    weights = output_dir / path
    if not weights.is_file():
        raise FileNotFoundError(f"Expected checkpoint was not downloaded: {weights}")
    actual = sha256_file(weights)
    if actual != expected_sha256:
        raise ValueError(f"Checkpoint SHA-256 mismatch for {weights}: expected {expected_sha256}, received {actual}")
    return weights


def pinned_files(output_dir: Path, repository: str, revision: str, weights_path: str,
                 weights_sha256: str) -> list[dict]:
    """Every file the service loads, as {repository, revision, file, path, sha256}. The manifest
    checkpoint must be one of them, with the same repository, revision and hash."""
    config = json.loads((output_dir / CONFIG_NAME).read_text(encoding="utf-8"))
    entries = [config["BaseCheckpoint"], *config["Checkpoints"].values()]
    manifest = {"repository": repository, "revision": revision, "file": weights_path, "sha256": weights_sha256}
    if not any(all(entry[key] == value for key, value in manifest.items()) for entry in config["Checkpoints"].values()):
        raise ValueError(f"{repository}@{revision}:{weights_path} with SHA-256 {weights_sha256} "
                         f"is not a checkpoint of models/{CONFIG_NAME}")
    return entries


def verify_all(output_dir: Path, repository: str, revision: str, weights_path: str, weights_sha256: str) -> list[Path]:
    return [verify_weights(output_dir, entry["path"], entry["sha256"])
            for entry in pinned_files(output_dir, repository, revision, weights_path, weights_sha256)]


def download_model(token: str | None, repository: str, revision: str, weights_path: str, weights_sha256: str,
                   output_dir: Path = Path("models")) -> list[Path]:
    from huggingface_hub import hf_hub_download

    for entry in pinned_files(output_dir, repository, revision, weights_path, weights_sha256):
        target = output_dir / entry["path"]
        target.parent.mkdir(parents=True, exist_ok=True)
        downloaded = Path(hf_hub_download(repo_id=entry["repository"], revision=entry["revision"],
                                          filename=entry["file"], token=token or None,
                                          local_dir=str(target.parent)))
        if downloaded.resolve() != target.resolve():
            downloaded.replace(target)
    verified = verify_all(output_dir, repository, revision, weights_path, weights_sha256)
    for path in verified:
        print(f"Verified {path.relative_to(output_dir)}")
    return verified


def read_token(token_file: str | None) -> str | None:
    """The token from the BuildKit secret. The WCR repositories are public, so an absent or empty
    secret downloads anonymously."""
    if not token_file:
        return None
    path = Path(token_file)
    return path.read_text(encoding="utf-8").strip() or None if path.is_file() else None


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--repository", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--weights-path", required=True)
    parser.add_argument("--weights-sha256", required=True)
    parser.add_argument("--output-dir", type=Path, default=Path("models"))
    parser.add_argument("--verify-only", action="store_true")
    parser.add_argument("--token-file")
    args = parser.parse_args()
    if args.verify_only:
        for path in verify_all(args.output_dir, args.repository, args.revision, args.weights_path, args.weights_sha256):
            print(f"Verified {path}")
    else:
        download_model(read_token(args.token_file), args.repository, args.revision, args.weights_path,
                       args.weights_sha256, args.output_dir)
