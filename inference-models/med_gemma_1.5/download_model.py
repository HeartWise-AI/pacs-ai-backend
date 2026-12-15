#!/usr/bin/env python3
"""Download and verify the immutable MedGemma 1.5 artifacts from Hugging Face (pinned revision, sha256).

google/medgemma-1.5-4b-it is a gated repository: the token comes from the BuildKit secret
/run/secrets/hf_token (never an ARG or ENV). Nothing is committed to git; the Docker build
fetches every file at the pinned revision and checks its sha256.
"""
from __future__ import annotations

import argparse
import hashlib
import shutil
import urllib.request
from pathlib import Path

EXPECTED_REPOSITORY = "google/medgemma-1.5-4b-it"
EXPECTED_REVISION = "91850547d9f0b2fdd21aa7c5f4f3d1a8a52c243b"
EXPECTED_WEIGHTS_PATH = "model-00001-of-00002.safetensors"
# Every other file from_pretrained needs, from the same revision.
COMPANION_FILES = {
    "model-00002-of-00002.safetensors": "958e39df78c35ddb812fbcb8b5e7f46e07f1b153c1589f2d3f0b41c3b0748d30",
    "model.safetensors.index.json": "77f4b67de084c31c7bcd373b039908108eee6c6181607e6d53da730e5f0bc659",
    "config.json": "300c724c2c1fcdea39f1e21865cb1b14a605f1e3bb5ef50550faaa48da944fc8",
    "generation_config.json": "921a391e0d387377b4c4a05273a68b7bc2196cf2a272ee605007853ea37f3224",
    "preprocessor_config.json": "5b2f684b616a25f3cd4a700e5e471a07fcaabc5ec07871d2231b7e376e8648ce",
    "processor_config.json": "3ffd5f11778dc73e2b69b3c00535e4121e1badf7018136263cd17b5b34fbaa53",
    "tokenizer.json": "7d4046bf0505a327dd5a0abbb427ecd4fc82f99c2ceaa170bc61ecde12809b0c",
    "tokenizer.model": "1299c11d7cf632ef3b4e11937501358ada021bbdf7c47638d13c0ee982f2e79c",
    "tokenizer_config.json": "88269475414d45d3e59892d3519b0d4e28ec6416fecf6b523fb986cbe452075f",
    "special_tokens_map.json": "2f7b0adf4fb469770bb1490e3e35df87b1dc578246c5e7e6fc76ecf33213a397",
    "added_tokens.json": "50b2f405ba56a26d4913fd772089992252d7f942123cc0a034d96424221ba946",
    "chat_template.jinja": "7de1c58e208eda46e9c7f86397df37ec49883aeece39fb961e0a6b24088dd3c4",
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


def download(url: str, destination: Path, expected_sha256: str, token: str | None) -> Path:
    destination.parent.mkdir(parents=True, exist_ok=True)
    temporary = destination.with_suffix(destination.suffix + ".part")
    headers = {"User-Agent": USER_AGENT}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    request = urllib.request.Request(url, headers=headers)
    try:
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
                   output_dir: Path) -> list[Path]:
    if (repository, revision, weights_path) != (EXPECTED_REPOSITORY, EXPECTED_REVISION, EXPECTED_WEIGHTS_PATH):
        raise ValueError("MedGemma release metadata does not identify the validated artifacts")
    token = _token()
    files = [download(resolve_url(repository, revision, weights_path), output_dir / weights_path, weights_sha256, token)]
    for path, sha in COMPANION_FILES.items():
        files.append(download(resolve_url(repository, revision, path), output_dir / path, sha, token))
    print(f"Verified {repository}@{revision}:{weights_path} ({weights_sha256}) and {len(COMPANION_FILES)} companion files")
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
    args = parser.parse_args()
    if args.verify_only:
        verify_artifacts(args.output_dir, args.weights_path, args.weights_sha256)
        print("Verified packaged MedGemma artifacts")
        return
    download_model(args.repository, args.revision, args.weights_path, args.weights_sha256, args.output_dir)


if __name__ == "__main__":
    main()
