#!/usr/bin/env python3
"""Fetch and verify the DeepCORO-JEPA ProcedureView v2 checkpoint.

Two sources, one identity: the bytes must have the pinned SHA-256 whatever their origin.

* ``--token-file``: the gated Hugging Face repository at the immutable revision named in
  ``data/model_info.json`` ``provenance`` (official release).
* ``--local-file``: a copy on disk or on the NAS (local candidate build, ``Dockerfile.local``).
"""

from __future__ import annotations

import argparse
import hashlib
import re
import shutil
from pathlib import Path

EXPECTED_REPOSITORY = "heartwise/deepcoro_jepa_procedure_view"
EXPECTED_WEIGHTS_PATH = "best.pt"
EXPECTED_WEIGHTS_SHA256 = "5ecd602def41f56b4a169602f2af9584a1587816035b52db3adc77431ade6408"


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as artifact:
        for chunk in iter(lambda: artifact.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def verify_file(path: Path, expected_sha256: str) -> Path:
    if not path.is_file():
        raise FileNotFoundError(f"Expected artifact is missing: {path}")
    actual_sha256 = sha256_file(path)
    if actual_sha256 != expected_sha256:
        raise ValueError(f"SHA-256 mismatch for {path}: expected {expected_sha256}, received {actual_sha256}")
    return path


def require_weights_identity(weights_path: str, weights_sha256: str) -> None:
    if (weights_path, weights_sha256) != (EXPECTED_WEIGHTS_PATH, EXPECTED_WEIGHTS_SHA256):
        raise ValueError(
            "Release metadata does not identify the validated checkpoint "
            f"{EXPECTED_WEIGHTS_PATH} ({EXPECTED_WEIGHTS_SHA256})"
        )


def require_hub_identity(repository: str | None, revision: str | None) -> None:
    if repository != EXPECTED_REPOSITORY:
        raise ValueError(f"The checkpoint repository must be {EXPECTED_REPOSITORY}, not {repository!r}")
    if not re.fullmatch(r"[0-9a-f]{40}", revision or ""):
        raise ValueError("An immutable 40-character Hugging Face commit is required")


def download_from_hub(token: str, repository: str, revision: str, output_dir: Path) -> Path:
    from huggingface_hub import hf_hub_download

    require_hub_identity(repository, revision)
    if not token:
        raise ValueError("A Hugging Face access token is required")
    output_dir.mkdir(parents=True, exist_ok=True)
    hf_hub_download(
        repo_id=repository,
        filename=EXPECTED_WEIGHTS_PATH,
        revision=revision,
        token=token,
        local_dir=str(output_dir),
    )
    return verify_file(output_dir / EXPECTED_WEIGHTS_PATH, EXPECTED_WEIGHTS_SHA256)


def copy_local_file(source: Path, output_dir: Path) -> Path:
    if not source.is_file():
        raise FileNotFoundError(f"Local checkpoint not found: {source}")
    output_dir.mkdir(parents=True, exist_ok=True)
    destination = output_dir / EXPECTED_WEIGHTS_PATH
    temporary = destination.with_suffix(".part")
    try:
        shutil.copyfile(source, temporary)
        verify_file(temporary, EXPECTED_WEIGHTS_SHA256)  # the copied bytes, not the source file
        temporary.replace(destination)
    finally:
        temporary.unlink(missing_ok=True)
    return destination


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository")
    parser.add_argument("--revision")
    parser.add_argument("--weights-path", default=EXPECTED_WEIGHTS_PATH)
    parser.add_argument("--weights-sha256", default=EXPECTED_WEIGHTS_SHA256)
    parser.add_argument("--output-dir", type=Path, default=Path("models"))
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--token-file", type=Path)
    source.add_argument("--local-file", type=Path)
    source.add_argument("--verify-only", action="store_true")
    args = parser.parse_args()

    require_weights_identity(args.weights_path, args.weights_sha256)
    if args.verify_only:
        weights = verify_file(args.output_dir / args.weights_path, args.weights_sha256)
    elif args.local_file:
        weights = copy_local_file(args.local_file, args.output_dir)
    else:
        token = args.token_file.read_text(encoding="utf-8").strip()
        weights = download_from_hub(token, args.repository, args.revision, args.output_dir)
    print(f"Verified {weights} ({args.weights_sha256})")


if __name__ == "__main__":
    main()
