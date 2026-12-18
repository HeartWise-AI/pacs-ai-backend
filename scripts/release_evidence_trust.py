#!/usr/bin/env python3
"""Sign and verify immutable model-image release evidence (B3 / issue #825).

Dry-run signing uses synthetic HMAC-SHA256-DRY-RUN key material only. No cosign,
KMS, or registry credentials are required or accepted. Signature identity fields
are self-asserted for dry-run fixtures (not OIDC-proven). Production cosign/OIDC
wiring stays disabled until a later authorized change.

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
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")
GIT_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
KEY_ID_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
SEVERITIES = ("CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN")

SCHEMA_VERSION = 1
SIGNING_ALGORITHM = "HMAC-SHA256-DRY-RUN"
DEFAULT_PLATFORM = "linux/amd64"
TRUSTED_WORKFLOW_PATH = ".github/workflows/publish-model-image.yml"
ELIGIBILITY_WORKFLOW_PATH = ".github/workflows/evaluate-release-eligibility.yml"
DEFAULT_ISSUER = "https://token.actions.githubusercontent.com"
DEFAULT_SIGNATURE_VALIDITY_DAYS = 90
DEFAULT_MAX_EXCEPTION_DAYS = 90
ELIGIBILITY_KIND = "model-release-eligibility"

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

# Modes that also require platform + packaged weights catalog bindings.
STRICT_BINDING_MODES = frozenset({"site_candidate", "mirror", "offline_bundle"})


class ReleaseEvidenceTrustError(RuntimeError):
    """Signed release evidence failed policy or cryptographic checks."""


def _utc_now() -> datetime:
    return datetime.now(timezone.utc)


def _format_time(value: datetime) -> str:
    return value.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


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


def _reject_duplicate_keys(pairs: Sequence[tuple[Any, Any]]) -> dict[str, Any]:
    result: dict[str, Any] = {}
    for key, value in pairs:
        if key in result:
            raise ReleaseEvidenceTrustError(f"duplicate JSON object key: {key}")
        result[str(key)] = value
    return result


def load_json_object(path: Path, label: str) -> dict[str, Any]:
    try:
        value = json.loads(
            path.read_text(encoding="utf-8"),
            object_pairs_hook=_reject_duplicate_keys,
        )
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
        json.dumps(value, indent=2, sort_keys=True, allow_nan=False) + "\n",
        encoding="utf-8",
    )
    temporary.replace(path)


def canonical_json(value: Any) -> bytes:
    return json.dumps(
        value,
        sort_keys=True,
        separators=(",", ":"),
        ensure_ascii=True,
        allow_nan=False,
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


def normalize_identity(identity: Mapping[str, Any], *, field: str = "identity") -> dict[str, Any]:
    return {
        "issuer": require_string(identity.get("issuer"), f"{field}.issuer"),
        "repository": require_string(identity.get("repository"), f"{field}.repository"),
        "workflowPath": require_string(
            identity.get("workflowPath"), f"{field}.workflowPath"
        ),
        "workflowRef": require_string(identity.get("workflowRef"), f"{field}.workflowRef"),
        "ref": require_string(identity.get("ref"), f"{field}.ref"),
        "assertion": require_string(
            identity.get("assertion", "self-asserted-dry-run"),
            f"{field}.assertion",
        ),
    }


def build_signing_payload(bundle: Mapping[str, Any]) -> dict[str, Any]:
    artifact = require_mapping(bundle.get("artifact"), "artifact")
    release = require_mapping(bundle.get("releaseEvidence"), "releaseEvidence")
    eligibility = require_mapping(bundle.get("eligibility"), "eligibility")
    sbom = require_mapping(bundle.get("sbom"), "sbom")
    provenance = require_mapping(bundle.get("provenance"), "provenance")
    scan = require_mapping(bundle.get("scan"), "scan")
    publishing = require_mapping(bundle.get("publishing"), "publishing")
    identity = normalize_identity(
        require_mapping(bundle.get("identity"), "identity"),
        field="identity",
    )
    return {
        "schemaVersion": SCHEMA_VERSION,
        "status": require_string(bundle.get("status"), "status"),
        "mode": require_string(bundle.get("mode"), "mode"),
        "issuedAt": require_string(bundle.get("issuedAt"), "issuedAt"),
        "notAfter": require_string(bundle.get("notAfter"), "notAfter"),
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
        "publishing": {
            "registrySignaturePublished": bool(
                publishing.get("registrySignaturePublished", False)
            ),
            "cosignEnabled": bool(publishing.get("cosignEnabled", False)),
        },
        "identity": identity,
    }


def sign_payload(
    payload: Mapping[str, Any],
    *,
    key_id: str,
    key: bytes,
    identity: Mapping[str, Any],
    issued_at: str,
    not_after: str,
) -> dict[str, Any]:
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
        "issuedAt": issued_at,
        "notAfter": not_after,
        "identity": normalize_identity(identity, field="signature.identity"),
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
    revoked_digests = policy.get("revokedDigests", [])
    if not isinstance(revoked_digests, list):
        raise ReleaseEvidenceTrustError("policy.revokedDigests must be a list")
    accepted_retired = policy.get("acceptedRetiredDigests", [])
    if not isinstance(accepted_retired, list):
        raise ReleaseEvidenceTrustError("policy.acceptedRetiredDigests must be a list")
    max_exception_days = scan.get("maxExceptionDays", DEFAULT_MAX_EXCEPTION_DAYS)
    if not isinstance(max_exception_days, int) or max_exception_days <= 0:
        raise ReleaseEvidenceTrustError("policy.scan.maxExceptionDays must be a positive integer")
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
            "maxExceptionDays": max_exception_days,
        },
        "rejectCandidateForStable": bool(policy.get("rejectCandidateForStable", True)),
        "revokedDigests": [
            require_digest(item, "policy.revokedDigests[]") for item in revoked_digests
        ],
        "acceptedRetiredDigests": [
            require_digest(item, "policy.acceptedRetiredDigests[]")
            for item in accepted_retired
        ],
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


def fixture_eligible_evidence(
    source_revision: str,
    model_id: str,
    model_version: str,
    *,
    repository: str = "HeartWise-AI/pacs-ai-backend",
) -> dict[str, Any]:
    """B2-shaped eligible evidence for tests/fixtures only (not a silent sign default)."""
    revision = require_string(source_revision, "source_revision")
    if not GIT_REVISION_PATTERN.fullmatch(revision):
        raise ReleaseEvidenceTrustError("fixture eligibility source revision must be a full Git SHA")
    return {
        "schemaVersion": SCHEMA_VERSION,
        "kind": ELIGIBILITY_KIND,
        "verdict": "eligible",
        "source": {
            "repository": repository,
            "revision": revision,
        },
        "model": {
            "id": require_string(model_id, "model_id"),
            "version": require_string(model_version, "model_version"),
        },
        "producer": {
            "eventName": "push",
            "runId": "1",
            "runAttempt": "1",
            "workflowPath": ELIGIBILITY_WORKFLOW_PATH,
            "workflowFile": ELIGIBILITY_WORKFLOW_PATH,
            "ref": "refs/heads/master",
        },
    }


def _eligibility_source_revision(eligibility: Mapping[str, Any]) -> str:
    if "sourceRevision" in eligibility:
        return require_string(eligibility.get("sourceRevision"), "eligibility.sourceRevision")
    source = require_mapping(eligibility.get("source"), "eligibility.source")
    return require_string(source.get("revision"), "eligibility.source.revision")


def _eligibility_model_id(eligibility: Mapping[str, Any]) -> str:
    if "modelId" in eligibility:
        return require_string(eligibility.get("modelId"), "eligibility.modelId")
    model = require_mapping(eligibility.get("model"), "eligibility.model")
    return require_string(model.get("id"), "eligibility.model.id")


def _eligibility_model_version(eligibility: Mapping[str, Any]) -> str:
    if "modelVersion" in eligibility:
        return require_string(eligibility.get("modelVersion"), "eligibility.modelVersion")
    model = require_mapping(eligibility.get("model"), "eligibility.model")
    return require_string(model.get("version"), "eligibility.model.version")


def validate_eligibility(
    eligibility: Mapping[str, Any],
    *,
    source_revision: str,
    model_id: str,
    model_version: str,
) -> None:
    if eligibility.get("binding") == "b2-placeholder":
        raise ReleaseEvidenceTrustError("b2-placeholder eligibility is rejected")
    kind = require_string(eligibility.get("kind"), "eligibility.kind")
    if kind != ELIGIBILITY_KIND:
        raise ReleaseEvidenceTrustError(
            f"eligibility.kind must be {ELIGIBILITY_KIND}"
        )
    verdict = require_string(eligibility.get("verdict"), "eligibility.verdict")
    if verdict != "eligible":
        raise ReleaseEvidenceTrustError(
            f"eligibility verdict must be eligible (got {verdict})"
        )
    actual_revision = _eligibility_source_revision(eligibility)
    if actual_revision != source_revision:
        raise ReleaseEvidenceTrustError(
            "eligibility source revision does not match artifact"
        )
    if _eligibility_model_id(eligibility) != model_id:
        raise ReleaseEvidenceTrustError("eligibility model id does not match artifact")
    if _eligibility_model_version(eligibility) != model_version:
        raise ReleaseEvidenceTrustError(
            "eligibility model version does not match artifact"
        )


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
        "completedAt": _format_time(_utc_now()),
        "findings": [dict(item) for item in (findings or ())],
        "exceptions": [dict(item) for item in (exceptions or ())],
    }


def evaluate_scan_policy(
    scan: Mapping[str, Any],
    policy: Mapping[str, Any],
    *,
    artifact_digest: str,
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

    max_days = int(scan_policy.get("maxExceptionDays") or DEFAULT_MAX_EXCEPTION_DAYS)
    clock = now or _utc_now()
    active_exceptions: dict[tuple[str, str, str], Mapping[str, Any]] = {}
    for index, entry in enumerate(exceptions):
        mapping = require_mapping(entry, f"scan.exceptions[{index}]")
        cve = require_string(mapping.get("cve"), f"scan.exceptions[{index}].cve")
        owner = require_string(mapping.get("owner"), f"scan.exceptions[{index}].owner")
        require_string(mapping.get("reason"), f"scan.exceptions[{index}].reason")
        severity = require_string(
            mapping.get("severity"), f"scan.exceptions[{index}].severity"
        ).upper()
        exception_digest = require_digest(
            mapping.get("digest"), f"scan.exceptions[{index}].digest"
        )
        if exception_digest != artifact_digest:
            raise ReleaseEvidenceTrustError(
                f"scan exception for {cve} digest does not match artifact registry digest"
            )
        expires = _parse_time(mapping.get("expiresAt"), f"scan.exceptions[{index}].expiresAt")
        if expires <= clock:
            raise ReleaseEvidenceTrustError(
                f"scan exception for {cve} expired (owner={owner})"
            )
        if "issuedAt" in mapping and mapping.get("issuedAt") is not None:
            issued = _parse_time(mapping.get("issuedAt"), f"scan.exceptions[{index}].issuedAt")
            lifetime = expires - issued
        else:
            lifetime = expires - clock
        if lifetime > timedelta(days=max_days):
            raise ReleaseEvidenceTrustError(
                f"scan exception for {cve} exceeds maxExceptionDays={max_days}"
            )
        active_exceptions[(cve, exception_digest, severity)] = mapping

    blocked = set(scan_policy.get("blockSeverities") or ())
    for index, finding in enumerate(findings):
        mapping = require_mapping(finding, f"scan.findings[{index}]")
        severity = require_string(
            mapping.get("severity"), f"scan.findings[{index}].severity"
        ).upper()
        cve = require_string(mapping.get("cve"), f"scan.findings[{index}].cve")
        if severity in blocked and (cve, artifact_digest, severity) not in active_exceptions:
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
    expected_ref = f"{expected['workflowPath']}@{expected['ref']}"
    if workflow_ref != expected_ref:
        raise ReleaseEvidenceTrustError(
            "signature.identity.workflowRef does not match pinned workflow and ref"
        )


def _normalize_signing_keys(
    *,
    key_id: str | None,
    key: bytes | None,
    keys: Sequence[Mapping[str, Any]] | None,
) -> list[tuple[str, bytes]]:
    normalized: list[tuple[str, bytes]] = []
    if keys is not None:
        if not keys:
            raise ReleaseEvidenceTrustError("keys must include at least one signer")
        for index, entry in enumerate(keys):
            mapping = require_mapping(entry, f"keys[{index}]")
            entry_id = require_string(mapping.get("keyId"), f"keys[{index}].keyId")
            material = mapping.get("key")
            if not isinstance(material, (bytes, bytearray)):
                raise ReleaseEvidenceTrustError(f"keys[{index}].key must be bytes")
            normalized.append((entry_id, bytes(material)))
        return normalized
    if key_id is None or key is None:
        raise ReleaseEvidenceTrustError("key_id and key are required when keys is omitted")
    return [(key_id, key)]


def build_signed_bundle(
    *,
    release_evidence: Mapping[str, Any],
    identity: Mapping[str, Any],
    eligibility: Mapping[str, Any],
    key_id: str | None = None,
    key: bytes | None = None,
    keys: Sequence[Mapping[str, Any]] | None = None,
    sbom_digest: str | None = None,
    provenance_digest: str | None = None,
    scan: Mapping[str, Any] | None = None,
    platform: str = DEFAULT_PLATFORM,
    validity_days: int = DEFAULT_SIGNATURE_VALIDITY_DAYS,
    now: datetime | None = None,
) -> dict[str, Any]:
    """Assemble and dry-run sign a release-evidence bundle.

    Always uses HMAC-SHA256-DRY-RUN synthetic material. Never enables cosign or
    registry signature publication. eligibility is required (no placeholder).
    """
    if release_evidence.get("status") != "published":
        raise ReleaseEvidenceTrustError(
            "signing requires published release evidence with a registry digest"
        )
    if eligibility is None:
        raise ReleaseEvidenceTrustError("eligibility evidence is required")
    eligibility_object = dict(require_mapping(eligibility, "eligibility"))
    artifact = build_artifact_from_release_evidence(release_evidence, platform=platform)
    validate_eligibility(
        eligibility_object,
        source_revision=artifact["sourceRevision"],
        model_id=artifact["modelId"],
        model_version=artifact["modelVersion"],
    )
    signer_keys = _normalize_signing_keys(key_id=key_id, key=key, keys=keys)
    clock = now or _utc_now()
    if validity_days <= 0:
        raise ReleaseEvidenceTrustError("validity_days must be positive")
    issued_at = _format_time(clock)
    not_after = _format_time(clock + timedelta(days=validity_days))
    normalized_identity = normalize_identity(identity)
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
    scan_object = dict(scan or default_fixture_scan(policy_id="default-v1"))
    publishing = {
        "registrySignaturePublished": False,
        "cosignEnabled": False,
        "note": (
            "Signing path is HMAC-SHA256-DRY-RUN only; identity is self-asserted; "
            "no registry signature is published."
        ),
    }
    bundle: dict[str, Any] = {
        "schemaVersion": SCHEMA_VERSION,
        "status": "signed",
        "mode": "dry-run",
        "issuedAt": issued_at,
        "notAfter": not_after,
        "artifact": artifact,
        "releaseEvidence": deepcopy(dict(release_evidence)),
        "eligibility": eligibility_object,
        "sbom": sbom,
        "provenance": provenance,
        "scan": scan_object,
        "identity": normalized_identity,
        "publishing": publishing,
        "signatures": [],
    }
    payload = build_signing_payload(bundle)
    signatures: list[dict[str, Any]] = []
    for signer_id, signer_key in signer_keys:
        signatures.append(
            sign_payload(
                payload,
                key_id=signer_id,
                key=signer_key,
                identity=normalized_identity,
                issued_at=issued_at,
                not_after=not_after,
            )
        )
    bundle["signatures"] = signatures
    return bundle


def _require_binding(value: Any, field: str) -> str:
    if value is None:
        raise ReleaseEvidenceTrustError(f"{field} is required")
    return require_string(value, field)


def _collect_signatures(bundle: Mapping[str, Any]) -> list[Mapping[str, Any]]:
    signatures = bundle.get("signatures")
    if not isinstance(signatures, list) or not signatures:
        raise ReleaseEvidenceTrustError("missing evidence section: signatures")
    return [require_mapping(entry, f"signatures[{index}]") for index, entry in enumerate(signatures)]


def _signature_key_acceptable(
    *,
    key_status: str,
    signature: Mapping[str, Any],
    artifact_digest: str,
    accepted_retired: Sequence[str],
    now: datetime,
) -> bool:
    if key_status == "revoked":
        return False
    not_after = _parse_time(signature.get("notAfter"), "signature.notAfter")
    if key_status == "active":
        return now <= not_after
    if key_status == "retired":
        if now <= not_after:
            return True
        return artifact_digest in set(accepted_retired)
    return False


def verify_before_use(
    *,
    mode: str,
    bundle: Mapping[str, Any] | None,
    policy: Mapping[str, Any] | None,
    trust_root: Mapping[str, Any] | None,
    expected_digest: str | None = None,
    expected_model_id: str | None = None,
    expected_model_version: str | None = None,
    expected_source_revision: str | None = None,
    expected_reference: str | None = None,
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

    required_digest = require_digest(
        _require_binding(expected_digest, "expectedDigest"), "expectedDigest"
    )
    required_model_id = _require_binding(expected_model_id, "expectedModelId")
    required_model_version = _require_binding(expected_model_version, "expectedModelVersion")
    required_source_revision = _require_binding(
        expected_source_revision, "expectedSourceRevision"
    )
    if mode in STRICT_BINDING_MODES:
        required_platform = _require_binding(expected_platform, "expectedPlatform")
        required_weights = _require_binding(
            packaged_weights_sha256, "packagedWeightsSha256"
        )
    else:
        required_platform = (
            require_string(expected_platform, "expectedPlatform")
            if expected_platform is not None
            else None
        )
        required_weights = (
            require_string(packaged_weights_sha256, "packagedWeightsSha256")
            if packaged_weights_sha256 is not None
            else None
        )

    if bundle.get("schemaVersion") != SCHEMA_VERSION:
        raise ReleaseEvidenceTrustError("unsupported signed evidence schemaVersion")
    if bundle.get("status") != "signed":
        raise ReleaseEvidenceTrustError(
            "release evidence bundle is ineligible; status must be signed"
        )
    recovery = bundle.get("recovery")
    if isinstance(recovery, Mapping) and recovery.get("required") is True:
        raise ReleaseEvidenceTrustError(
            "release evidence requires recovery and cannot be used"
        )

    for required in ("eligibility", "sbom", "provenance", "scan", "signatures", "publishing"):
        if required not in bundle:
            raise ReleaseEvidenceTrustError(f"missing evidence section: {required}")

    artifact = require_mapping(bundle.get("artifact"), "artifact")
    digest = require_digest(artifact.get("registryDigest"), "artifact.registryDigest")
    if digest != required_digest:
        raise ReleaseEvidenceTrustError("conflicting registry digest")
    if digest in set(policy.get("revokedDigests") or ()):
        raise ReleaseEvidenceTrustError("artifact digest is revoked by policy")

    reference = require_string(artifact.get("imageReference"), "artifact.imageReference")
    reject_tag_only_reference(reference, digest)
    if expected_reference is not None and reference != require_string(
        expected_reference, "expectedReference"
    ):
        raise ReleaseEvidenceTrustError("substituted or conflicting image tag/reference")

    platform = require_string(artifact.get("platform"), "artifact.platform")
    allowed_platforms = policy.get("allowedPlatforms") or [DEFAULT_PLATFORM]
    if platform not in allowed_platforms:
        raise ReleaseEvidenceTrustError("unexpected image platform")
    if required_platform is not None and platform != required_platform:
        raise ReleaseEvidenceTrustError("platform does not match verification request")

    source_revision = require_string(
        artifact.get("sourceRevision"), "artifact.sourceRevision"
    )
    if source_revision != required_source_revision:
        raise ReleaseEvidenceTrustError("source revision does not match verification request")

    model_id = require_string(artifact.get("modelId"), "artifact.modelId")
    model_version = require_string(artifact.get("modelVersion"), "artifact.modelVersion")
    if model_id != required_model_id:
        raise ReleaseEvidenceTrustError("model id does not match verification request")
    if model_version != required_model_version:
        raise ReleaseEvidenceTrustError("model version does not match verification request")

    image_repository = require_string(
        artifact.get("imageRepository"), "artifact.imageRepository"
    )
    immutable_reference = f"{image_repository}@{digest}"

    release = require_mapping(bundle.get("releaseEvidence"), "releaseEvidence")
    if release.get("status") != "published":
        raise ReleaseEvidenceTrustError("release evidence is not published")
    image = require_mapping(release.get("image"), "releaseEvidence.image")
    if image.get("registryDigest") != digest:
        raise ReleaseEvidenceTrustError(
            "release evidence digest conflicts with signed artifact digest"
        )
    weights = require_string(artifact.get("weightsSha256"), "artifact.weightsSha256")
    if required_weights is not None and required_weights != weights:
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

    eligibility = require_mapping(bundle.get("eligibility"), "eligibility")
    validate_eligibility(
        eligibility,
        source_revision=source_revision,
        model_id=model_id,
        model_version=model_version,
    )

    clock = now or _utc_now()
    evaluate_scan_policy(
        require_mapping(bundle.get("scan"), "scan"),
        policy,
        artifact_digest=digest,
        now=clock,
    )

    bundle_identity = normalize_identity(
        require_mapping(bundle.get("identity"), "identity"),
        field="identity",
    )
    assert_identity_matches_policy(bundle_identity, policy)

    payload = build_signing_payload(bundle)
    keys = require_mapping(trust_root.get("keys"), "trustRoot.keys")
    accepted_retired = [
        require_digest(item, "policy.acceptedRetiredDigests[]")
        for item in (policy.get("acceptedRetiredDigests") or ())
    ]
    accepted_key_id: str | None = None
    signature_errors: list[str] = []
    for index, signature in enumerate(_collect_signatures(bundle)):
        key_id = require_string(signature.get("keyId"), f"signatures[{index}].keyId")
        key_entry = keys.get(key_id)
        if not isinstance(key_entry, Mapping):
            signature_errors.append(f"{key_id}: unexpected signer keyId")
            continue
        key_status = require_string(
            key_entry.get("status"), f"trustRoot.keys[{key_id}].status"
        )
        if key_status == "revoked":
            signature_errors.append(f"{key_id}: signer keyId is revoked")
            continue
        if not _signature_key_acceptable(
            key_status=key_status,
            signature=signature,
            artifact_digest=digest,
            accepted_retired=accepted_retired,
            now=clock,
        ):
            signature_errors.append(f"{key_id}: signer keyId is not acceptable")
            continue
        try:
            sig_identity = normalize_identity(
                require_mapping(signature.get("identity"), f"signatures[{index}].identity"),
                field=f"signatures[{index}].identity",
            )
            assert_identity_matches_policy(sig_identity, policy)
            if sig_identity != bundle_identity:
                raise ReleaseEvidenceTrustError(
                    "signature identity does not match bundle identity"
                )
            issued_at = require_string(
                signature.get("issuedAt"), f"signatures[{index}].issuedAt"
            )
            not_after = require_string(
                signature.get("notAfter"), f"signatures[{index}].notAfter"
            )
            if issued_at != require_string(bundle.get("issuedAt"), "issuedAt"):
                raise ReleaseEvidenceTrustError(
                    "signature.issuedAt does not match bundle issuedAt"
                )
            if not_after != require_string(bundle.get("notAfter"), "notAfter"):
                raise ReleaseEvidenceTrustError(
                    "signature.notAfter does not match bundle notAfter"
                )
            key = key_entry.get("keyMaterial")
            if not isinstance(key, (bytes, bytearray)):
                raise ReleaseEvidenceTrustError("trust root key material is unavailable")
            verify_hmac_signature(payload, signature, key=bytes(key))
        except ReleaseEvidenceTrustError as exc:
            signature_errors.append(f"{key_id}: {exc}")
            continue
        accepted_key_id = key_id
        break

    if accepted_key_id is None:
        detail = "; ".join(signature_errors) if signature_errors else "no signatures"
        raise ReleaseEvidenceTrustError(
            f"no acceptable release evidence signature ({detail})"
        )

    publishing = require_mapping(bundle.get("publishing"), "publishing")
    if bundle.get("mode") == "dry-run":
        if publishing.get("registrySignaturePublished") or publishing.get("cosignEnabled"):
            raise ReleaseEvidenceTrustError(
                "dry-run bundles must not claim registry signature publication"
            )

    return {
        "verified": True,
        "mode": mode,
        "registryDigest": digest,
        "imageReference": reference,
        "immutableReference": immutable_reference,
        "keyId": accepted_key_id,
        "sourceRevision": source_revision,
        "modelId": model_id,
        "modelVersion": model_version,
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
    signatures = _collect_signatures(bundle)
    first = signatures[0]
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
        "signatureKeyId": require_string(first.get("keyId"), "signatures[0].keyId"),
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
        "assertion": "self-asserted-dry-run",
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
        "revokedDigests": [],
        "acceptedRetiredDigests": [],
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
            "maxExceptionDays": DEFAULT_MAX_EXCEPTION_DAYS,
        },
    }


def build_trust_root_document(
    *,
    key_id: str,
    key: bytes,
    status: str = "active",
    extra_keys: Sequence[Mapping[str, Any]] | None = None,
) -> dict[str, Any]:
    entries: list[dict[str, Any]] = [
        {
            "keyId": key_id,
            "status": status,
            "algorithm": SIGNING_ALGORITHM,
            "keyMaterial": encode_key_material(key),
        }
    ]
    for index, entry in enumerate(extra_keys or ()):
        mapping = require_mapping(entry, f"extra_keys[{index}]")
        material = mapping.get("key")
        if not isinstance(material, (bytes, bytearray)):
            raise ReleaseEvidenceTrustError(f"extra_keys[{index}].key must be bytes")
        entries.append(
            {
                "keyId": require_string(mapping.get("keyId"), f"extra_keys[{index}].keyId"),
                "status": require_string(
                    mapping.get("status", "active"), f"extra_keys[{index}].status"
                ),
                "algorithm": require_string(
                    mapping.get("algorithm", SIGNING_ALGORITHM),
                    f"extra_keys[{index}].algorithm",
                ),
                "keyMaterial": encode_key_material(bytes(material)),
            }
        )
    return {
        "schemaVersion": SCHEMA_VERSION,
        "keys": entries,
        "rotation": {
            "procedure": (
                "Add a new active key, dual-sign during overlap, retire the old key "
                "(accepted within notAfter grace or acceptedRetiredDigests), then "
                "revoke it after all sites sync. Revoked keys always fail. Keep "
                "material in restricted storage."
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
        "--eligibility",
        required=True,
        help="B2 model-release-eligibility JSON (verdict=eligible required)",
    )
    parser.add_argument(
        "--policy-id",
        default="default-v1",
        help="Scan policy id recorded in fixture scanner evidence",
    )
    return parser.parse_args(argv)


def sign_main(argv: Sequence[str] | None = None) -> int:
    args = parse_sign_args(argv)
    try:
        evidence = load_json_object(Path(args.evidence), "Release evidence")
        eligibility = load_json_object(Path(args.eligibility), "Eligibility evidence")
        key = synthesize_test_key(args.test_key_seed)
        bundle = build_signed_bundle(
            release_evidence=evidence,
            key_id=args.key_id,
            key=key,
            identity=default_identity(),
            eligibility=eligibility,
            scan=default_fixture_scan(policy_id=args.policy_id),
        )
        write_json(Path(args.output), redact_secrets(bundle))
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
    parser.add_argument(
        "--expected-digest",
        required=True,
        help="Expected registry digest (required catalog binding)",
    )
    parser.add_argument(
        "--expected-model-id",
        required=True,
        help="Expected model id (required catalog binding)",
    )
    parser.add_argument(
        "--expected-model-version",
        required=True,
        help="Expected model version (required catalog binding)",
    )
    parser.add_argument(
        "--expected-source-revision",
        required=True,
        help="Expected source Git SHA (required catalog binding)",
    )
    parser.add_argument(
        "--expected-reference",
        help="Expected versioned image reference (optional tag conflict check)",
    )
    parser.add_argument(
        "--expected-platform",
        help="Expected OCI platform (required for site_candidate/mirror/offline_bundle)",
    )
    parser.add_argument(
        "--packaged-weights-sha256",
        help="Independently measured packaged weights fingerprint "
        "(required for site_candidate/mirror/offline_bundle)",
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
                expected_digest=args.expected_digest,
                expected_model_id=args.expected_model_id,
                expected_model_version=args.expected_model_version,
                expected_source_revision=args.expected_source_revision,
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
            expected_model_id=args.expected_model_id,
            expected_model_version=args.expected_model_version,
            expected_source_revision=args.expected_source_revision,
            expected_reference=args.expected_reference,
            expected_platform=args.expected_platform,
            packaged_weights_sha256=args.packaged_weights_sha256,
        )
    except ReleaseEvidenceTrustError as exc:
        print(f"[release-evidence-verify] {exc}")
        return 1
    print(
        "[release-evidence-verify] verified "
        f"mode={result['mode']} digest={result['registryDigest']} "
        f"immutableReference={result['immutableReference']} keyId={result['keyId']}"
    )
    return 0
