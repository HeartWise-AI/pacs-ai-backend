#!/usr/bin/env python3
"""List the models whose version in the repository is not on Docker Hub.

Every current model under ``inference-models/`` must have the version of its ``data/model_info.json`` published.
Deprecated and local-only models are left out. The command prints one line per missing image and exits 3 when there is
one, 2 when the check itself could not be done. 1 is never used: it is what Python returns for a crash.

    python3 scripts/unpublished_models.py                       # every current model
    python3 scripts/unpublished_models.py --changed-since <sha> # only models whose manifest changed since that commit
    python3 scripts/unpublished_models.py --directories         # only the directories the workflow can publish now
"""

from __future__ import annotations

import argparse
import subprocess
import sys
import urllib.error
import urllib.request
from collections.abc import Callable, Sequence
from pathlib import Path
from typing import NamedTuple

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPOSITORY_ROOT / "scripts"))

from model_deprecation import DeprecationError, deprecation_entry, load_manifest  # noqa: E402
from model_image_repository import ModelImageRepositoryError, load_repository_mapping  # noqa: E402

HUB = "https://hub.docker.com/v2/repositories"
EXIT_MISSING = 3
EXIT_UNCHECKED = 2


class Missing(NamedTuple):
    directory: str
    repository: str
    version: str
    blocked: str  # why the workflow cannot publish it yet; empty when it can


def hub_has(path: str) -> bool:
    """Whether a public Docker Hub page exists. Any answer other than yes or 404 raises."""
    try:
        with urllib.request.urlopen(f"{HUB}/{path}", timeout=30):
            return True
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            return False
        raise


def missing_models(root: Path, exists: Callable[[str], bool] = hub_has, only: set[str] | None = None) -> list[Missing]:
    found = []
    mapping = load_repository_mapping(root / ".github" / "model-image-repositories.json")
    listed = {path.parents[1].relative_to(root).as_posix() for path in root.glob("inference-models/**/data/model_info.json")}
    for directory in sorted(listed | set(mapping)):
        if only is not None and directory not in only:
            continue
        manifest = load_manifest(root / directory)
        if deprecation_entry(manifest) is not None or manifest.get("releaseChannel") == "local":
            continue
        version = manifest.get("version")
        if not isinstance(version, str) or not version:
            raise DeprecationError(f"{directory}: no version in data/model_info.json")
        repository = mapping.get(directory)
        if repository is None:
            found.append(Missing(directory, "Docker Hub", version, "no entry in .github/model-image-repositories.json"))
            continue
        if exists(f"{repository}/tags/{version}"):
            continue
        blocked = ""
        if not manifest.get("provenance"):
            blocked = "no provenance in data/model_info.json"
        elif not exists(repository):
            blocked = "no public Docker Hub repository: a person creates it and chooses who can see it"
        found.append(Missing(directory, repository, version, blocked))
    return found


def changed_directories(root: Path, since: str) -> set[str]:
    """Model directories whose manifest differs between ``since`` and the checked-out commit."""
    names = subprocess.run(
        ["git", "-C", str(root), "diff", "--name-only", since, "HEAD", "--", "inference-models/"],
        check=True, capture_output=True, text=True,
    ).stdout.splitlines()
    suffix = "/data/model_info.json"
    return {name.removesuffix(suffix) for name in names if name.endswith(suffix)}


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="List current models whose version is not on Docker Hub.")
    parser.add_argument("--changed-since", metavar="SHA", help="Only models whose manifest changed since this commit")
    parser.add_argument("--directories", action="store_true", help="Print only directories that can be published now")
    args = parser.parse_args(argv)
    try:
        only = changed_directories(REPOSITORY_ROOT, args.changed_since) if args.changed_since else None
        missing = missing_models(REPOSITORY_ROOT, only=only)
    except (DeprecationError, ModelImageRepositoryError, OSError, subprocess.CalledProcessError) as exc:
        print(f"Could not check the published models: {exc}", file=sys.stderr)
        return EXIT_UNCHECKED
    for item in missing:
        if not args.directories:
            print(f"{item.directory} {item.version}: not on {item.repository}" + (f" ({item.blocked})" if item.blocked else ""))
        elif not item.blocked:
            print(item.directory)
    return EXIT_MISSING if missing else 0


if __name__ == "__main__":
    raise SystemExit(main())
