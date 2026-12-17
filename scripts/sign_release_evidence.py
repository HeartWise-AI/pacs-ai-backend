#!/usr/bin/env python3
"""CLI: dry-run sign published model release evidence (issue #825 / B3).

Requires explicit B2 --eligibility evidence. Always HMAC-SHA256-DRY-RUN;
identity is self-asserted and no registry signature is published.
"""

from __future__ import annotations

from collections.abc import Sequence

try:
    from scripts.release_evidence_trust import sign_main
except ModuleNotFoundError:  # Direct execution adds scripts/, not its parent.
    from release_evidence_trust import sign_main


def main(argv: Sequence[str] | None = None) -> int:
    return sign_main(argv)


if __name__ == "__main__":
    raise SystemExit(main())
