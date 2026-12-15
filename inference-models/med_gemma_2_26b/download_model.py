#!/usr/bin/env python3
"""Download and verify the immutable MedGemma 2 26B MoE artifacts from Hugging Face (pinned revision, sha256).

google/medgemma-2-26B-A4B-it is a gated repository: the token comes from the BuildKit secret
/run/secrets/hf_token (never an ARG or ENV). Nothing is committed to git; the Docker build
fetches every file at the pinned revision and checks its sha256.
"""
from __future__ import annotations

import argparse
import hashlib
import shutil
import urllib.request
from pathlib import Path

EXPECTED_REPOSITORY = "google/medgemma-2-26B-A4B-it"
EXPECTED_REVISION = "7b3cfd24a9016d61812993108993b225c840f38e"
EXPECTED_WEIGHTS_PATH = "model-00001-of-00002.safetensors"
# Every other file from_pretrained needs, from the same revision.
COMPANION_FILES = {
    "model-00002-of-00002.safetensors": "5a2b57639c1d71f64f7baa31a99b76dd3564d7c76547928e2b631431b3254e2b",
    "chat_template.jinja": "ae53464bf3be25802b3a5b37def7fd89667067d7577049b3b2d74c4d8de4c6d4",
    "config.json": "fc19d1cc21f109712e35840e80e824030070fba24e74756d375ae218a65ed7e8",
    "generation_config.json": "098fa7dccb5c1cc397998b9ec6110e6ecf4863301b9d9ed3de46cdd5578a1ff8",
    "model.safetensors.index.json": "803b9a166db8ba18f7e465ae4c1351b4f432647530dd8dac8289e01107afd299",
    "processor_config.json": "8abe3a25412c8cc353b1eec6b333423f0e1d6f114b709dfe9981d81bcab1fefb",
    "tokenizer.json": "cc8d3a0ce36466ccc1278bf987df5f71db1719b9ca6b4118264f45cb627bfe0f",
    "tokenizer_config.json": "e1362ea24e613159d88c857b109c03d0f4e9e5134d3f6dbdc46a2a45caa8becf",
}
USER_AGENT = "PACS-AI-model-release/1.0"
TOKEN_FILE = Path("/run/secrets/hf_token")


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as artifact:
        for chunk in iter(lambda: artifact.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def verify_file(path: Path, expected_sha256: str) -> Path:
    if not path.is_file():
        raise FileNotFoundError(f"Expected MedGemma artifact was not downloaded: {path}")
    actual = sha256_file(path)
    if actual != expected_sha256:
        raise ValueError(f"SHA-256 mismatch for {path.name}: expected {expected_sha256}, received {actual}")
    return path


def _token() -> str | None:
    if TOKEN_FILE.is_file():
        return TOKEN_FILE.read_text(encoding="utf-8").strip() or None
    return None


def download(url: str, destination: Path, expected_sha256: str, token: str | None,
             source: Path | None = None) -> Path:
    """Fetch one pinned file into ``destination`` and verify its sha256. With ``source`` (a local copy of the
    same revision, e.g. the lab NAS folder) the file is copied from there instead of downloaded."""
    destination.parent.mkdir(parents=True, exist_ok=True)
    temporary = destination.with_suffix(destination.suffix + ".part")
    try:
        if source is not None:
            shutil.copyfile(source, temporary)
        else:
            headers = {"User-Agent": USER_AGENT}
            if token:
                headers["Authorization"] = f"Bearer {token}"
            request = urllib.request.Request(url, headers=headers)
            with urllib.request.urlopen(request) as response, temporary.open("wb") as output:
                shutil.copyfileobj(response, output, length=1024 * 1024)
        verify_file(temporary, expected_sha256)
        temporary.replace(destination)
    finally:
        temporary.unlink(missing_ok=True)
    return destination


def resolve_url(repository: str, revision: str, path: str) -> str:
    return f"https://huggingface.co/{repository}/resolve/{revision}/{path}"


def download_model(repository: str, revision: str, weights_path: str, weights_sha256: str,
                   output_dir: Path, source_dir: Path | None = None) -> list[Path]:
    if (repository, revision, weights_path) != (EXPECTED_REPOSITORY, EXPECTED_REVISION, EXPECTED_WEIGHTS_PATH):
        raise ValueError("MedGemma release metadata does not identify the validated artifacts")
    token = None if source_dir else _token()
    local = (lambda path: source_dir / path) if source_dir else (lambda path: None)
    files = [download(resolve_url(repository, revision, weights_path), output_dir / weights_path, weights_sha256, token,
                      local(weights_path))]
    for path, sha in COMPANION_FILES.items():
        files.append(download(resolve_url(repository, revision, path), output_dir / path, sha, token, local(path)))
    origin = f"local copy {source_dir}" if source_dir else "Hugging Face"
    print(f"Verified {repository}@{revision}:{weights_path} ({weights_sha256}) and {len(COMPANION_FILES)} companion files from {origin}")
    return files


def verify_artifacts(output_dir: Path, weights_path: str, weights_sha256: str) -> list[Path]:
    files = [verify_file(output_dir / Path(weights_path).name, weights_sha256)]
    files += [verify_file(output_dir / path, sha) for path, sha in COMPANION_FILES.items()]
    return files


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--repository", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--weights-path", required=True)
    parser.add_argument("--weights-sha256", required=True)
    parser.add_argument("--output-dir", type=Path, default=Path("models"))
    parser.add_argument("--verify-only", action="store_true", help="Only verify the packaged artifacts")
    parser.add_argument("--source-dir", type=Path,
                        help="Copy the pinned files from this local copy of the same revision (e.g. the lab NAS) "
                             "instead of downloading them; every file is still checked against its pinned sha256")
    args = parser.parse_args()
    if args.verify_only:
        verify_artifacts(args.output_dir, args.weights_path, args.weights_sha256)
        print("Verified packaged MedGemma artifacts")
        return
    source_dir = args.source_dir if args.source_dir and any(args.source_dir.iterdir()) else None
    download_model(args.repository, args.revision, args.weights_path, args.weights_sha256, args.output_dir, source_dir)


if __name__ == "__main__":
    main()
