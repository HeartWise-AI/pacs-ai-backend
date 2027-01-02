#!/usr/bin/env python3
"""The one validation of ``deprecated`` in a model's data/model_info.json.

    "deprecated": {"since": "YYYY-MM-DD", "replacedBy": "<modelName of another model>", "reason": "<one sentence>"}

Absent: the model is current. A key that is present is never "current": null, true, a malformed entry or a
misspelled key (Deprecated, isDeprecated) is an error. verify-model.py, release-model.py, deploy-model.sh, the publish
workflow and validate_catalog_recovery.py all read the entry through this module, so they agree.

Command line, for the shell callers:

    python3 scripts/model_deprecation.py <model-dir or model_info.json> [--refuse-deprecated]

prints ``current`` or ``deprecated<TAB>since<TAB>replacedBy`` and exits 0; exits 2 with the reason when the manifest
is unreadable or the entry is invalid; with ``--refuse-deprecated`` exits 3 for a validly deprecated model.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from collections.abc import Mapping, Sequence
from datetime import datetime
from pathlib import Path
from typing import Any

DEPRECATED_FIELD = "deprecated"
DEPRECATED_KEYS = ("since", "replacedBy", "reason")
_SINCE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")

EXIT_INVALID = 2
EXIT_DEPRECATED = 3


class DeprecationError(ValueError):
    """The manifest cannot be read, or its ``deprecated`` entry is not valid."""


def misspelled_deprecation_keys(manifest: Mapping[str, Any]) -> list[str]:
    """Top-level manifest keys that look like ``deprecated`` and are not it: read as "current" otherwise."""
    return sorted(
        str(key) for key in manifest
        if key != DEPRECATED_FIELD and isinstance(key, str) and "deprecat" in key.lower()
    )


def deprecation_entry(manifest: Mapping[str, Any]) -> dict[str, str] | None:
    """The checked ``deprecated`` entry of a manifest, or None for a current model (key absent)."""
    misspelled = misspelled_deprecation_keys(manifest)
    if misspelled:
        raise DeprecationError(f"{', '.join(misspelled)}: not a manifest key; the key is {DEPRECATED_FIELD}")
    if DEPRECATED_FIELD not in manifest:
        return None
    entry = manifest[DEPRECATED_FIELD]
    if not isinstance(entry, dict):
        raise DeprecationError(
            f"{DEPRECATED_FIELD} must be an object with {', '.join(DEPRECATED_KEYS)}; "
            "leave it out (not null) for a current model"
        )
    unknown = sorted(str(key) for key in set(entry) - set(DEPRECATED_KEYS))
    if unknown:
        raise DeprecationError(f"{DEPRECATED_FIELD} has unknown keys: {', '.join(unknown)}")
    for key in DEPRECATED_KEYS:
        value = entry.get(key)
        if not isinstance(value, str) or not value or value.strip() != value:
            raise DeprecationError(f"{DEPRECATED_FIELD}.{key} must be a non-empty text")
    since = entry["since"]
    try:
        valid = bool(_SINCE.fullmatch(since)) and bool(datetime.strptime(since, "%Y-%m-%d"))
    except ValueError:
        valid = False
    if not valid:
        raise DeprecationError(f"{DEPRECATED_FIELD}.since must be a date written YYYY-MM-DD, got {since!r}")
    if entry["replacedBy"] in (manifest.get("modelName"), manifest.get("modelId")):
        raise DeprecationError(f"{DEPRECATED_FIELD}.replacedBy names the model itself")
    return dict(entry)


def load_manifest(path: Path) -> dict[str, Any]:
    """The manifest of a model directory, or of the file given."""
    manifest_path = path / "data" / "model_info.json" if path.is_dir() else path
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except OSError as exc:
        raise DeprecationError(f"Cannot read {manifest_path}: {exc.strerror or exc}") from exc
    except (json.JSONDecodeError, UnicodeDecodeError) as exc:
        raise DeprecationError(f"Invalid JSON in {manifest_path}: {exc}") from exc
    if not isinstance(manifest, dict):
        raise DeprecationError(f"Expected a JSON object in {manifest_path}")
    return manifest


def deprecation_of(path: Path) -> dict[str, str] | None:
    """:func:`deprecation_entry` of the manifest at ``path`` (a model directory or its model_info.json)."""
    return deprecation_entry(load_manifest(path))


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Check the deprecated entry of a model manifest.")
    parser.add_argument("path", help="Model directory, or its data/model_info.json")
    parser.add_argument("--refuse-deprecated", action="store_true", help="Exit 3 for a deprecated model")
    args = parser.parse_args(argv)
    try:
        entry = deprecation_of(Path(args.path))
    except DeprecationError as exc:
        print(f"Invalid model manifest: {exc}", file=sys.stderr)
        return EXIT_INVALID
    if entry is None:
        print("current")
        return 0
    print(f"deprecated\t{entry['since']}\t{entry['replacedBy']}")
    if args.refuse_deprecated:
        print(
            f"Deprecated model (since {entry['since']}, replaced by {entry['replacedBy']}): not published or registered",
            file=sys.stderr,
        )
        return EXIT_DEPRECATED
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
