#!/usr/bin/env python3
"""CLI: verify signed release evidence before use (issue #825 / B3).

A4 site workers and registration must fail closed when verification fails or
when the verifier/policy/trust root is unavailable. Catalog bindings
(--expected-digest, --expected-model-id, --expected-model-version,
--expected-source-revision) are required; site_candidate/mirror/offline_bundle
also require --expected-platform and --packaged-weights-sha256.
"""

from __future__ import annotations

from collections.abc import Sequence

try:
    from scripts.release_evidence_trust import verify_main
except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent.
    from release_evidence_trust import verify_main


def main(argv: Sequence[str] | None = None) -> int:
    return verify_main(argv)


if __name__ == "__main__":
    raise SystemExit(main())
