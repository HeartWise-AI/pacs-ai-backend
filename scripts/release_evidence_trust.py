#!/usr/bin/env python3
"""Sign and verify immutable model-image release evidence (B3 / issue #825).

Dry-run signing uses synthetic HMAC key material only. No cosign, KMS, or
registry credentials are required or accepted. Production cosign/OIDC wiring
stays disabled until a later authorized change.

A4 (site worker) and registration paths must call verify_before_use and treat
any error, including verifier/policy/trust-root unavailability, as a hard deny.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import json
import re
from collections.abc import Mapping, MutableMapping, Sequence
from copy import deepcopy
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")
GIT_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
KEY_ID_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
SEVERITIES = ("CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN")

SCHEMA_VERSION = 1
SIGNING_ALGORITHM = "HMAC-SHA256"
DEFAULT_PLATFORM = "linux/amd64"
TRUSTED_WORKFLOW_PATH = ".github/workflows/publish-model-image.yml"
DEFAULT_ISSUER = "https://token.actions.githubusercontent.com"

# Modes A4 / registration / recovery must pass through verify_before_use.
VERIFY_MODES = frozenset(
    {
        "registration",
        "site_candidate",
        "catalog_recovery",
        "mirror",
        "offline_bundle",
    }
)


class ReleaseEvidenceTrustError(RuntimeError):
    """Signed release evidence failed policy or cryptographic checks."""


def _utc_now() -> datetime:
    return datetime.now(timezone.utc)


def _parse_time(value: Any, field: str) -> datetime:
    if not isinstance(value, str) or not value.strip():
        raise ReleaseEvidenceTrustError(f"{field} must be an ISO-8601 timestamp")
    text = value.strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    try:
        parsed = datetime.fromisoformat(text)
    except ValueError as exc:
        raise ReleaseEvidenceTrustError(f"{field} is not a valid timestamp") from exc
    if parsed.tzinfo is None:
        raise ReleaseEvidenceTrustError(f"{field} must include a timezone")
    return parsed.astimezone(timezone.utc)


def require_mapping(value: Any, field: str) -> Mapping[str, Any]:
    if not isinstance(value, Mapping):
        raise ReleaseEvidenceTrustError(f"{field} must be an object")
    return value


def require_string(value: Any, field: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise ReleaseEvidenceTrustError(f"{field} must be a non-empty string")
    return value.strip()


def require_digest(value: Any, field: str) -> str:
    digest = require_string(value, field)
    if not DIGEST_PATTERN.fullmatch(digest):
        raise ReleaseEvidenceTrustError(f"{field} must be a lowercase sha256 digest")
    return digest


def load_json_object(path: Path, label: str) -> dict[str, Any]:
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise ReleaseEvidenceTrustError(f"{label} not found: {path}") from exc
    except json.JSONDecodeError as exc:
        raise ReleaseEvidenceTrustError(f"{label} is invalid JSON: {exc}") from exc
    if not isinstance(value, dict):
        raise ReleaseEvidenceTrustError(f"{label} must be a JSON object")
    return value


def write_json(path: Path, value: Mapping[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(
        json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    temporary.replace(path)


def canonical_json(value: Any) -> bytes:
    return json.dumps(
        value, sort_keys=True, separators=(",", ":"), ensure_ascii=True
    ).encode("utf-8")


def sha256_digest(data: bytes) -> str:
    return "sha256:" + hashlib.sha256(data).hexdigest()


def image_repository_from_reference(reference: str) -> str:
    reference = require_string(reference, "image.reference")
    if "@" in reference:
        return reference.split("@", maxsplit=1)[0]
    if ":" in reference:
        name, tag = reference.rsplit(":", maxsplit=1)
        if "/" in tag:
            return reference
        return name
    return reference


def reject_tag_only_reference(reference: str, digest: str | None) -> None:
    reference = require_string(reference, "image.reference")
    if "@" in reference:
        _, ref_digest = reference.split("@", maxsplit=1)
        require_digest(ref_digest, "image.reference digest")
        if digest and ref_digest != digest:
            raise ReleaseEvidenceTrustError(
                "image reference digest conflicts with expected registry digest"
            )
        return
    if not digest or not DIGEST_PATTERN.fullmatch(digest):
        raise ReleaseEvidenceTrustError(
            "tag-only image references are rejected; an immutable registry digest is required"
        )


def synthesize_test_key(seed: str) -> bytes:
    """Derive deterministic synthetic key bytes for fixtures (never production)."""
    if not seed:
        raise ReleaseEvidenceTrustError("test key seed is required")
    return hashlib.sha256(f"pacs-ai-b3-test-key:{seed}".encode("utf-8")).digest()


def encode_key_material(key: bytes) -> str:
    return base64.b64encode(key).decode("ascii")


def decode_key_material(value: str) -> bytes:
    try:
        key = base64.b64decode(value.encode("ascii"), validate=True)
    except (ValueError, TypeError) as exc:
        raise ReleaseEvidenceTrustError("trust root key material is invalid") from exc
    if len(key) < 32:
        raise ReleaseEvidenceTrustError("trust root key material must be at least 32 bytes")
    return key


def build_signing_payload(bundle: Mapping[str, Any]) -> dict[str, Any]:
    artifact = require_mapping(bundle.get("artifact"), "artifact")
    release = require_mapping(bundle.get("releaseEvidence"), "releaseEvidence")
    eligibility = require_mapping(bundle.get("eligibility"), "eligibility")
    sbom = require_mapping(bundle.get("sbom"), "sbom")
    provenance = require_mapping(bundle.get("provenance"), "provenance")
    scan = require_mapping(bundle.get("scan"), "scan")
    identity = require_mapping(
        require_mapping(bundle.get("signature"), "signature").get("identity"),
        "signature.identity",
    )
    return {
        "schemaVersion": SCHEMA_VERSION,
        "artifact": {
            "imageRepository": require_string(
                artifact.get("imageRepository"), "artifact.imageRepository"
            ),
            "imageReference": require_string(
                artifact.get("imageReference"), "artifact.imageReference"
            ),
            "registryDigest": require_digest(
                artifact.get("registryDigest"), "artifact.registryDigest"
            ),
            "platform": require_string(artifact.get("platform"), "artifact.platform"),
            "sourceRepository": require_string(
                artifact.get("sourceRepository"), "artifact.sourceRepository"
            ),
            "sourceRevision": require_string(
                artifact.get("sourceRevision"), "artifact.sourceRevision"
            ),
            "modelId": require_string(artifact.get("modelId"), "artifact.modelId"),
            "modelVersion": require_string(
                artifact.get("modelVersion"), "artifact.modelVersion"
            ),
            "weightsSha256": require_string(
                artifact.get("weightsSha256"), "artifact.weightsSha256"
            ),
        },
        "releaseEvidenceDigest": sha256_digest(canonical_json(release)),
        "eligibilityDigest": sha256_digest(canonical_json(eligibility)),
        "sbomDigest": require_digest(sbom.get("digest"), "sbom.digest"),
        "provenanceDigest": require_digest(provenance.get("digest"), "provenance.digest"),
        "scanDigest": sha256_digest(canonical_json(scan)),
        "identity": {
            "issuer": require_string(identity.get("issuer"), "signature.identity.issuer"),
            "repository": require_string(
                identity.get("repository"), "signature.identity.repository"
            ),
            "workflowPath": require_string(
                identity.get("workflowPath"), "signature.identity.workflowPath"
            ),
            "workflowRef": require_string(
                identity.get("workflowRef"), "signature.identity.workflowRef"
            ),
            "ref": require_string(identity.get("ref"), "signature.identity.ref"),
        },
    }


def sign_payload(payload: Mapping[str, Any], *, key_id: str, key: bytes) -> dict[str, Any]:
    if not KEY_ID_PATTERN.fullmatch(key_id):
        raise ReleaseEvidenceTrustError("signature.keyId is invalid")
    payload_bytes = canonical_json(payload)
    digest = sha256_digest(payload_bytes)
    signature = hmac.new(key, payload_bytes, hashlib.sha256).hexdigest()
    return {
        "algorithm": SIGNING_ALGORITHM,
        "keyId": key_id,
        "payloadDigest": digest,
        "value": signature,
        "signedAt": _utc_now().isoformat().replace("+00:00", "Z"),
    }


def verify_hmac_signature(
    payload: Mapping[str, Any],
    signature: Mapping[str, Any],
    *,
    key: bytes,
) -> None:
    algorithm = require_string(signature.get("algorithm"), "signature.algorithm")
    if algorithm != SIGNING_ALGORITHM:
        raise ReleaseEvidenceTrustError("unexpected signature algorithm")
    expected = hmac.new(key, canonical_json(payload), hashlib.sha256).hexdigest()
    actual = require_string(signature.get("value"), "signature.value")
    if not hmac.compare_digest(expected, actual):
        raise ReleaseEvidenceTrustError("release evidence signature is invalid")
    payload_digest = require_digest(signature.get("payloadDigest"), "signature.payloadDigest")
    if payload_digest != sha256_digest(canonical_json(payload)):
        raise ReleaseEvidenceTrustError("signature.payloadDigest does not match payload")


def load_trust_root(path: Path) -> dict[str, Any]:
    root = load_json_object(path, "Trust root")
    if root.get("schemaVersion") != SCHEMA_VERSION:
        raise ReleaseEvidenceTrustError("unsupported trust root schemaVersion")
    keys = root.get("keys")
    if not isinstance(keys, list) or not keys:
        raise ReleaseEvidenceTrustError("trust root must list at least one key")
    by_id: dict[str, dict[str, Any]] = {}
    for index, entry in enumerate(keys):
        mapping = require_mapping(entry, f"trustRoot.keys[{index}]")
        key_id = require_string(mapping.get("keyId"), f"trustRoot.keys[{index}].keyId")
        if not KEY_ID_PATTERN.fullmatch(key_id):
            raise ReleaseEvidenceTrustError(f"trustRoot.keys[{index}].keyId is invalid")
        if key_id in by_id:
            raise ReleaseEvidenceTrustError(f"duplicate trust root keyId {key_id}")
        status = require_string(mapping.get("status"), f"trustRoot.keys[{index}].status")
        if status not in {"active", "retired", "revoked"}:
            raise ReleaseEvidenceTrustError(
                f"trustRoot.keys[{index}].status must be active, retired, or revoked"
            )
        material = decode_key_material(
            require_string(mapping.get("keyMaterial"), f"trustRoot.keys[{index}].keyMaterial")
        )
        by_id[key_id] = {
            "keyId": key_id,
            "status": status,
            "keyMaterial": material,
            "algorithm": require_string(
                mapping.get("algorithm", SIGNING_ALGORITHM),
                f"trustRoot.keys[{index}].algorithm",
            ),
        }
    return {"schemaVersion": SCHEMA_VERSION, "keys": by_id}


def load_verifier_policy(path: Path) -> dict[str, Any]:
    policy = load_json_object(path, "Verifier policy")
    if policy.get("schemaVersion") != SCHEMA_VERSION:
        raise ReleaseEvidenceTrustError("unsupported verifier policy schemaVersion")
    identity = require_mapping(policy.get("identity"), "policy.identity")
    scan = require_mapping(policy.get("scan"), "policy.scan")
    allowed_severities = scan.get("blockSeverities", ["CRITICAL", "HIGH"])
    if not isinstance(allowed_severities, list) or not allowed_severities:
        raise ReleaseEvidenceTrustError("policy.scan.blockSeverities must be a non-empty list")
    for severity in allowed_severities:
        if severity not in SEVERITIES:
            raise ReleaseEvidenceTrustError(f"unsupported block severity {severity}")
    return {
        "schemaVersion": SCHEMA_VERSION,
        "requireSignature": bool(policy.get("requireSignature", True)),
        "allowUnsignedLegacy": bool(policy.get("allowUnsignedLegacy", False)),
        "allowedPlatforms": [
            require_string(item, "policy.allowedPlatforms[]")
            for item in policy.get("allowedPlatforms", [DEFAULT_PLATFORM])
        ],
        "identity": {
            "issuer": require_string(identity.get("issuer"), "policy.identity.issuer"),
            "repository": require_string(
                identity.get("repository"), "policy.identity.repository"
            ),
            "workflowPath": require_string(
                identity.get("workflowPath"), "policy.identity.workflowPath"
            ),
            "ref": require_string(identity.get("ref"), "policy.identity.ref"),
        },
        "scan": {
            "policyId": require_string(scan.get("policyId"), "policy.scan.policyId"),
            "blockSeverities": [str(item) for item in allowed_severities],
            "requireScannerEvidence": bool(scan.get("requireScannerEvidence", True)),
        },
        "rejectCandidateForStable": bool(policy.get("rejectCandidateForStable", True)),
    }


def build_artifact_from_release_evidence(
    evidence: Mapping[str, Any],
    *,
    platform: str = DEFAULT_PLATFORM,
) -> dict[str, Any]:
    model = require_mapping(evidence.get("model"), "releaseEvidence.model")
    source = require_mapping(evidence.get("source"), "releaseEvidence.source")
    weights = require_mapping(evidence.get("weights"), "releaseEvidence.weights")
    image = require_mapping(evidence.get("image"), "releaseEvidence.image")
    digest = require_digest(image.get("registryDigest"), "releaseEvidence.image.registryDigest")
    reference = require_string(image.get("reference"), "releaseEvidence.image.reference")
    reject_tag_only_reference(reference, digest)
    repository = image_repository_from_reference(reference)
    immutable = image.get("immutableReference")
    if immutable != f"{repository}@{digest}":
        raise ReleaseEvidenceTrustError(
            "releaseEvidence.image.immutableReference must equal repository@digest"
        )
    revision = require_string(source.get("revision"), "releaseEvidence.source.revision")
    if not GIT_REVISION_PATTERN.fullmatch(revision):
        raise ReleaseEvidenceTrustError("releaseEvidence.source.revision must be a full Git SHA")
    return {
        "imageRepository": repository,
        "imageReference": reference,
        "registryDigest": digest,
        "platform": platform,
        "sourceRepository": require_string(
            source.get("repository"), "releaseEvidence.source.repository"
        ),
        "sourceRevision": revision,
        "modelId": require_string(model.get("id"), "releaseEvidence.model.id"),
        "modelVersion": require_string(model.get("version"), "releaseEvidence.model.version"),
        "weightsSha256": require_string(weights.get("sha256"), "releaseEvidence.weights.sha256"),
    }


def default_eligibility_placeholder(
    *,
    source_revision: str,
    model_id: str,
    model_version: str,
) -> dict[str, Any]:
    """B2 binds real Unit-tests evidence; B3 only requires a digestable object."""
    return {
        "schemaVersion": 1,
        "verdict": "eligible",
        "sourceRevision": source_revision,
        "modelId": model_id,
        "modelVersion": model_version,
        "binding": "b2-placeholder",
        "note": "Replace with B2 eligibility evidence before protected publication.",
    }


def default_fixture_scan(
    *,
    policy_id: str,
    status: str = "passed",
    findings: Sequence[Mapping[str, Any]] | None = None,
    exceptions: Sequence[Mapping[str, Any]] | None = None,
) -> dict[str, Any]:
    return {
        "scanner": "fixture-scanner",
        "policyId": policy_id,
        "status": status,
        "completedAt": _utc_now().isoformat().replace("+00:00", "Z"),
        "findings": [dict(item) for item in (findings or ())],
        "exceptions": [dict(item) for item in (exceptions or ())],
    }


def evaluate_scan_policy(
    scan: Mapping[str, Any],
    policy: Mapping[str, Any],
    *,
    now: datetime | None = None,
) -> None:
    scan_policy = require_mapping(policy.get("scan"), "policy.scan")
    if scan_policy.get("requireScannerEvidence") and not scan:
        raise ReleaseEvidenceTrustError("scanner evidence is required")
    status = require_string(scan.get("status"), "scan.status").lower()
    if status in {"failed", "error", "unavailable"}:
        raise ReleaseEvidenceTrustError("scanner evidence reports failure")
    if status != "passed":
        raise ReleaseEvidenceTrustError("scanner evidence must report passed")
    require_equal = require_string(scan.get("policyId"), "scan.policyId")
    if require_equal != scan_policy.get("policyId"):
        raise ReleaseEvidenceTrustError("scan.policyId does not match verifier policy")

    findings = scan.get("findings", [])
    if not isinstance(findings, list):
        raise ReleaseEvidenceTrustError("scan.findings must be a list")
    exceptions = scan.get("exceptions", [])
    if not isinstance(exceptions, list):
        raise ReleaseEvidenceTrustError("scan.exceptions must be a list")

    active_exceptions: dict[str, Mapping[str, Any]] = {}
    clock = now or _utc_now()
    for index, entry in enumerate(exceptions):
        mapping = require_mapping(entry, f"scan.exceptions[{index}]")
        cve = require_string(mapping.get("cve"), f"scan.exceptions[{index}].cve")
        owner = require_string(mapping.get("owner"), f"scan.exceptions[{index}].owner")
        reason = require_string(mapping.get("reason"), f"scan.exceptions[{index}].reason")
        expires = _parse_time(mapping.get("expiresAt"), f"scan.exceptions[{index}].expiresAt")
        if expires <= clock:
            raise ReleaseEvidenceTrustError(
                f"scan exception for {cve} expired (owner={owner})"
            )
        if not reason:
            raise ReleaseEvidenceTrustError(f"scan exception for {cve} lacks a reason")
        active_exceptions[cve] = mapping

    blocked = set(scan_policy.get("blockSeverities") or ())
    for index, finding in enumerate(findings):
        mapping = require_mapping(finding, f"scan.findings[{index}]")
        severity = require_string(mapping.get("severity"), f"scan.findings[{index}].severity")
        severity = severity.upper()
        cve = require_string(mapping.get("cve"), f"scan.findings[{index}].cve")
        if severity in blocked and cve not in active_exceptions:
            raise ReleaseEvidenceTrustError(
                f"scan finding {cve} at severity {severity} is blocked by policy"
            )


def assert_identity_matches_policy(
    identity: Mapping[str, Any], policy: Mapping[str, Any]
) -> None:
    expected = require_mapping(policy.get("identity"), "policy.identity")
    for field in ("issuer", "repository", "workflowPath", "ref"):
        actual = require_string(identity.get(field), f"signature.identity.{field}")
        if actual != expected.get(field):
            raise ReleaseEvidenceTrustError(
                f"signature.identity.{field} does not match verifier policy"
            )
    workflow_ref = require_string(identity.get("workflowRef"), "signature.identity.workflowRef")
    expected_ref = (
        f"{expected['workflowPath']}@{expected['ref']}"
    )
    if workflow_ref != expected_ref:
        raise ReleaseEvidenceTrustError(
            "signature.identity.workflowRef does not match pinned workflow and ref"
        )


def build_signed_bundle(
    *,
    release_evidence: Mapping[str, Any],
    key_id: str,
    key: bytes,
    identity: Mapping[str, Any],
    eligibility: Mapping[str, Any] | None = None,
    sbom_digest: str | None = None,
    provenance_digest: str | None = None,
    scan: Mapping[str, Any] | None = None,
    platform: str = DEFAULT_PLATFORM,
    signing_enabled: bool = False,
) -> dict[str, Any]:
    """Assemble and optionally sign a release-evidence bundle.

    signing_enabled must stay False outside authorized production key material.
    Dry-run still produces a signature over synthetic keys for fixture tests.
    """
    if release_evidence.get("status") != "published":
        raise ReleaseEvidenceTrustError(
            "signing requires published release evidence with a registry digest"
        )
    artifact = build_artifact_from_release_evidence(release_evidence, platform=platform)
    eligibility_object = dict(
        eligibility
        or default_eligibility_placeholder(
            source_revision=artifact["sourceRevision"],
            model_id=artifact["modelId"],
            model_version=artifact["modelVersion"],
        )
    )
    sbom = {
        "format": "cyclonedx-json",
        "digest": require_digest(
            sbom_digest or sha256_digest(b"fixture-sbom"),
            "sbom.digest",
        ),
    }
    provenance = {
        "format": "in-toto-statement",
        "digest": require_digest(
            provenance_digest or sha256_digest(b"fixture-provenance"),
            "provenance.digest",
        ),
    }
    scan_object = dict(
        scan
        or default_fixture_scan(policy_id="default-v1")
    )
    bundle: dict[str, Any] = {
        "schemaVersion": SCHEMA_VERSION,
        "status": "signed" if signing_enabled or key else "unsigned",
        "mode": "dry-run",
        "artifact": artifact,
        "releaseEvidence": deepcopy(dict(release_evidence)),
        "eligibility": eligibility_object,
        "sbom": sbom,
        "provenance": provenance,
        "scan": scan_object,
        "signature": {
            "identity": {
                "issuer": require_string(identity.get("issuer"), "identity.issuer"),
                "repository": require_string(
                    identity.get("repository"), "identity.repository"
                ),
                "workflowPath": require_string(
                    identity.get("workflowPath"), "identity.workflowPath"
                ),
                "workflowRef": require_string(
                    identity.get("workflowRef"), "identity.workflowRef"
                ),
                "ref": require_string(identity.get("ref"), "identity.ref"),
            }
        },
        "publishing": {
            "registrySignaturePublished": False,
            "cosignEnabled": False,
            "note": "Signing path is dry-run only; no registry signature is published.",
        },
    }
    payload = build_signing_payload(bundle)
    signed = sign_payload(payload, key_id=key_id, key=key)
    bundle["signature"] = {
        **signed,
        "identity": bundle["signature"]["identity"],
    }
    bundle["status"] = "signed"
    if not signing_enabled:
        bundle["mode"] = "dry-run"
    return bundle


def verify_before_use(
    *,
    mode: str,
    bundle: Mapping[str, Any] | None,
    policy: Mapping[str, Any] | None,
    trust_root: Mapping[str, Any] | None,
    expected_digest: str | None = None,
    expected_reference: str | None = None,
    expected_source_revision: str | None = None,
    expected_platform: str | None = None,
    packaged_weights_sha256: str | None = None,
    now: datetime | None = None,
    verifier_available: bool = True,
) -> dict[str, Any]:
    """Fail-closed verification contract for registration and site candidate use.

    A4 must call this (or the Go mirror) before creating a candidate container.
    Any missing dependency or check failure raises ReleaseEvidenceTrustError.
    """
    if mode not in VERIFY_MODES:
        raise ReleaseEvidenceTrustError(f"unsupported verification mode {mode}")
    if not verifier_available:
        raise ReleaseEvidenceTrustError(
            "release evidence verifier is unavailable; refusing image use"
        )
    if policy is None:
        raise ReleaseEvidenceTrustError(
            "verifier policy is unavailable; refusing image use"
        )
    if trust_root is None:
        raise ReleaseEvidenceTrustError(
            "trust root is unavailable; refusing image use"
        )
    if bundle is None:
        if policy.get("allowUnsignedLegacy") and not policy.get("requireSignature"):
            raise ReleaseEvidenceTrustError(
                "legacy unsigned path requires an explicit local allowlist entry"
            )
        raise ReleaseEvidenceTrustError(
            "release evidence bundle is missing; refusing image use"
        )

    if bundle.get("schemaVersion") != SCHEMA_VERSION:
        raise ReleaseEvidenceTrustError("unsupported signed evidence schemaVersion")

    artifact = require_mapping(bundle.get("artifact"), "artifact")
    digest = require_digest(artifact.get("registryDigest"), "artifact.registryDigest")
    reference = require_string(artifact.get("imageReference"), "artifact.imageReference")
    reject_tag_only_reference(reference, digest)
    if expected_digest and digest != require_digest(expected_digest, "expectedDigest"):
        raise ReleaseEvidenceTrustError("conflicting registry digest")
    if expected_reference and reference != require_string(
        expected_reference, "expectedReference"
    ):
        raise ReleaseEvidenceTrustError("substituted or conflicting image tag/reference")
    platform = require_string(artifact.get("platform"), "artifact.platform")
    allowed_platforms = policy.get("allowedPlatforms") or [DEFAULT_PLATFORM]
    if platform not in allowed_platforms:
        raise ReleaseEvidenceTrustError("unexpected image platform")
    if expected_platform and platform != expected_platform:
        raise ReleaseEvidenceTrustError("platform does not match verification request")

    source_revision = require_string(
        artifact.get("sourceRevision"), "artifact.sourceRevision"
    )
    if expected_source_revision and source_revision != expected_source_revision:
        raise ReleaseEvidenceTrustError("source revision does not match verification request")

    release = require_mapping(bundle.get("releaseEvidence"), "releaseEvidence")
    if release.get("status") != "published":
        raise ReleaseEvidenceTrustError("release evidence is not published")
    image = require_mapping(release.get("image"), "releaseEvidence.image")
    if image.get("registryDigest") != digest:
        raise ReleaseEvidenceTrustError(
            "release evidence digest conflicts with signed artifact digest"
        )
    if packaged_weights_sha256 is not None:
        expected_weights = require_string(
            artifact.get("weightsSha256"), "artifact.weightsSha256"
        )
        if packaged_weights_sha256 != expected_weights:
            raise ReleaseEvidenceTrustError(
                "packaged weights fingerprint does not match signed evidence"
            )

    release_channel = require_mapping(release.get("release"), "releaseEvidence.release")
    channel = require_string(release_channel.get("channel"), "releaseEvidence.release.channel")
    if (
        policy.get("rejectCandidateForStable")
        and mode == "registration"
        and channel.upper() == "CANDIDATE"
    ):
        raise ReleaseEvidenceTrustError(
            "candidate credentials cannot promote a stable registration"
        )

    for required in ("eligibility", "sbom", "provenance", "scan", "signature"):
        if required not in bundle:
            raise ReleaseEvidenceTrustError(f"missing evidence section: {required}")

    evaluate_scan_policy(require_mapping(bundle.get("scan"), "scan"), policy, now=now)

    signature = require_mapping(bundle.get("signature"), "signature")
    identity = require_mapping(signature.get("identity"), "signature.identity")
    assert_identity_matches_policy(identity, policy)

    key_id = require_string(signature.get("keyId"), "signature.keyId")
    keys = require_mapping(trust_root.get("keys"), "trustRoot.keys")
    key_entry = keys.get(key_id)
    if not isinstance(key_entry, Mapping):
        raise ReleaseEvidenceTrustError("unexpected signer keyId")
    if key_entry.get("status") != "active":
        raise ReleaseEvidenceTrustError("signer keyId is not active")
    key = key_entry.get("keyMaterial")
    if not isinstance(key, (bytes, bytearray)):
        raise ReleaseEvidenceTrustError("trust root key material is unavailable")

    payload = build_signing_payload(bundle)
    verify_hmac_signature(payload, signature, key=bytes(key))

    publishing = bundle.get("publishing")
    if bundle.get("mode") == "dry-run" and isinstance(publishing, Mapping):
        if publishing.get("registrySignaturePublished") or publishing.get("cosignEnabled"):
            raise ReleaseEvidenceTrustError(
                "dry-run bundles must not claim registry signature publication"
            )

    return {
        "verified": True,
        "mode": mode,
        "registryDigest": digest,
        "imageReference": reference,
        "keyId": key_id,
        "sourceRevision": source_revision,
        "platform": platform,
    }


def mark_ineligible_pending_recovery(bundle: MutableMapping[str, Any], reason: str) -> None:
    bundle["status"] = "ineligible_pending_recovery"
    bundle["recovery"] = {
        "required": True,
        "reason": require_string(reason, "reason"),
        "rebuildAllowed": False,
        "duplicateVersionAllowed": False,
    }


def catalog_recovery_inputs(bundle: Mapping[str, Any]) -> dict[str, Any]:
    """Extract the original evidence a catalog retry must reuse unchanged."""
    release = require_mapping(bundle.get("releaseEvidence"), "releaseEvidence")
    automation = require_mapping(release.get("automation"), "releaseEvidence.automation")
    image = require_mapping(release.get("image"), "releaseEvidence.image")
    return {
        "releaseEvidence": deepcopy(dict(release)),
        "registryDigest": require_digest(
            image.get("registryDigest"), "releaseEvidence.image.registryDigest"
        ),
        "runId": require_string(automation.get("runId"), "releaseEvidence.automation.runId"),
        "runAttempt": require_string(
            automation.get("runAttempt"), "releaseEvidence.automation.runAttempt"
        ),
        "rebuildAllowed": False,
        "signatureKeyId": require_string(
            require_mapping(bundle.get("signature"), "signature").get("keyId"),
            "signature.keyId",
        ),
    }


def redact_secrets(value: Any) -> Any:
    """Drop credential-shaped fields from fixture/history outputs."""
    blocked = {
        "token",
        "password",
        "secret",
        "keymaterial",
        "hf_token",
        "dockerhub_token",
        "authorization",
        "sudo",
    }
    if isinstance(value, Mapping):
        redacted: dict[str, Any] = {}
        for key, item in value.items():
            lowered = str(key).lower().replace("-", "").replace("_", "")
            if any(part in lowered for part in blocked):
                redacted[str(key)] = "[redacted]"
            else:
                redacted[str(key)] = redact_secrets(item)
        return redacted
    if isinstance(value, list):
        return [redact_secrets(item) for item in value]
    return value


def default_identity(
    *,
    repository: str = "HeartWise-AI/pacs-ai-backend",
    workflow_path: str = TRUSTED_WORKFLOW_PATH,
    ref: str = "refs/heads/master",
    issuer: str = DEFAULT_ISSUER,
) -> dict[str, Any]:
    return {
        "issuer": issuer,
        "repository": repository,
        "workflowPath": workflow_path,
        "workflowRef": f"{workflow_path}@{ref}",
        "ref": ref,
    }


def default_policy(
    *,
    repository: str = "HeartWise-AI/pacs-ai-backend",
    workflow_path: str = TRUSTED_WORKFLOW_PATH,
    ref: str = "refs/heads/master",
    issuer: str = DEFAULT_ISSUER,
    policy_id: str = "default-v1",
) -> dict[str, Any]:
    return {
        "schemaVersion": SCHEMA_VERSION,
        "requireSignature": True,
        "allowUnsignedLegacy": False,
        "allowedPlatforms": [DEFAULT_PLATFORM],
        "rejectCandidateForStable": True,
        "identity": {
            "issuer": issuer,
            "repository": repository,
            "workflowPath": workflow_path,
            "ref": ref,
        },
        "scan": {
            "policyId": policy_id,
            "blockSeverities": ["CRITICAL", "HIGH"],
            "requireScannerEvidence": True,
        },
    }


def build_trust_root_document(
    *,
    key_id: str,
    key: bytes,
    status: str = "active",
) -> dict[str, Any]:
    return {
        "schemaVersion": SCHEMA_VERSION,
        "keys": [
            {
                "keyId": key_id,
                "status": status,
                "algorithm": SIGNING_ALGORITHM,
                "keyMaterial": encode_key_material(key),
            }
        ],
        "rotation": {
            "procedure": (
                "Add a new active key, dual-sign during overlap, retire the old key, "
                "then revoke it after all sites sync. Keep material in restricted storage."
            )
        },
    }


def parse_sign_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Dry-run sign published model release evidence (no registry publish)."
    )
    parser.add_argument("evidence", help="Published model-release-evidence.json")
    parser.add_argument("--output", required=True, help="Signed bundle output path")
    parser.add_argument("--key-id", required=True, help="Synthetic signer key id")
    parser.add_argument(
        "--test-key-seed",
        required=True,
        help="Synthetic seed used to derive fixture HMAC key material",
    )
    parser.add_argument(
        "--policy-id",
        default="default-v1",
        help="Scan policy id recorded in fixture scanner evidence",
    )
    parser.add_argument(
        "--enable-signing",
        action="store_true",
        help=(
            "Reserved for future authorized production signing. "
            "Still uses synthetic keys and never publishes registry signatures."
        ),
    )
    return parser.parse_args(argv)


def sign_main(argv: Sequence[str] | None = None) -> int:
    args = parse_sign_args(argv)
    try:
        evidence = load_json_object(Path(args.evidence), "Release evidence")
        key = synthesize_test_key(args.test_key_seed)
        bundle = build_signed_bundle(
            release_evidence=evidence,
            key_id=args.key_id,
            key=key,
            identity=default_identity(),
            scan=default_fixture_scan(policy_id=args.policy_id),
            signing_enabled=bool(args.enable_signing),
        )
        write_json(Path(args.output), bundle)
    except ReleaseEvidenceTrustError as exc:
        print(f"[release-evidence-sign] {exc}")
        return 1
    print(f"[release-evidence-sign] Wrote dry-run signed bundle to {args.output}")
    return 0


def parse_verify_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Verify signed release evidence before registration or site use."
    )
    parser.add_argument("bundle", help="Signed release evidence bundle JSON")
    parser.add_argument("--policy", required=True, help="Verifier policy JSON")
    parser.add_argument("--trust-root", required=True, help="Trust root JSON")
    parser.add_argument(
        "--mode",
        required=True,
        choices=sorted(VERIFY_MODES),
        help="Verification mode (A4 uses site_candidate)",
    )
    parser.add_argument("--expected-digest", help="Expected registry digest")
    parser.add_argument("--expected-reference", help="Expected versioned image reference")
    parser.add_argument("--expected-source-revision", help="Expected source Git SHA")
    parser.add_argument("--expected-platform", help="Expected OCI platform")
    parser.add_argument(
        "--packaged-weights-sha256",
        help="Independently measured packaged weights fingerprint",
    )
    parser.add_argument(
        "--verifier-unavailable",
        action="store_true",
        help="Simulate verifier outage (must fail closed)",
    )
    return parser.parse_args(argv)


def verify_main(argv: Sequence[str] | None = None) -> int:
    args = parse_verify_args(argv)
    try:
        if args.verifier_unavailable:
            verify_before_use(
                mode=args.mode,
                bundle=None,
                policy=None,
                trust_root=None,
                verifier_available=False,
            )
        bundle = load_json_object(Path(args.bundle), "Signed bundle")
        policy = load_verifier_policy(Path(args.policy))
        trust_root = load_trust_root(Path(args.trust_root))
        result = verify_before_use(
            mode=args.mode,
            bundle=bundle,
            policy=policy,
            trust_root=trust_root,
            expected_digest=args.expected_digest,
            expected_reference=args.expected_reference,
            expected_source_revision=args.expected_source_revision,
            expected_platform=args.expected_platform,
            packaged_weights_sha256=args.packaged_weights_sha256,
        )
    except ReleaseEvidenceTrustError as exc:
        print(f"[release-evidence-verify] {exc}")
        return 1
    print(
        "[release-evidence-verify] verified "
        f"mode={result['mode']} digest={result['registryDigest']} keyId={result['keyId']}"
    )
    return 0
