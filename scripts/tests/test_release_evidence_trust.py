"""Behavioral tests for B3 signed release evidence (issue #825 / PR #853)."""

from __future__ import annotations

import copy
import importlib.util
import io
import json
import math
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from datetime import datetime, timedelta, timezone
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "release_evidence_trust.py"
WORKFLOW_PATH = REPOSITORY_ROOT / ".github" / "workflows" / "verify-release-evidence.yml"
PUBLISH_WORKFLOW = REPOSITORY_ROOT / ".github" / "workflows" / "publish-model-image.yml"
POLICY_EXAMPLE = REPOSITORY_ROOT / ".github" / "release-trust-policy.example.json"
GITIGNORE_PATH = REPOSITORY_ROOT / ".gitignore"
DOCS_SIGNING = REPOSITORY_ROOT / "docs" / "model-release-signing.md"

VERIFY_PATH_FILTERS = [
    "scripts/release_evidence_trust.py",
    "scripts/sign_release_evidence.py",
    "scripts/verify_release_evidence.py",
    "scripts/tests/test_release_evidence_trust.py",
    ".github/release-trust-policy.example.json",
    ".github/workflows/verify-release-evidence.yml",
    "docs/model-release-signing.md",
]


def load_module():
    spec = importlib.util.spec_from_file_location("pacs_ai_release_evidence_trust", SCRIPT_PATH)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {SCRIPT_PATH}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


TRUST = load_module()

DIGEST = "sha256:" + "d" * 64
OTHER_DIGEST = "sha256:" + "e" * 64
WEIGHTS = "a" * 64
SOURCE_REVISION = "b" * 40
MODEL_ID = "Example"
MODEL_VERSION = "1.0.1"
KEY_ID = "test-release-signer-1"
OTHER_KEY_ID = "unexpected-signer"
SECOND_KEY_ID = "test-release-signer-2"

SECRET_LIKE_PATTERNS = (
    "super-secret",
    "hf_xxx",
    "Bearer abc",
    "dockerhub_token",
    "keyMaterial",
)


def published_evidence(**overrides):
    evidence = {
        "schemaVersion": 2,
        "status": "published",
        "automation": {
            "repository": "HeartWise-AI/pacs-ai-backend",
            "runId": "424242",
            "runAttempt": "1",
        },
        "model": {"id": MODEL_ID, "name": MODEL_ID, "version": MODEL_VERSION},
        "release": {
            "channel": "RELEASE",
            "baseVersion": MODEL_VERSION,
            "workflowRun": "424242",
        },
        "source": {
            "repository": "HeartWise-AI/pacs-ai-backend",
            "revision": SOURCE_REVISION,
        },
        "weights": {
            "repository": "heartwise/example",
            "revision": "c" * 40,
            "path": "release/model.pt",
            "sha256": WEIGHTS,
        },
        "image": {
            "reference": "heartwisehub/pacs-ai-alpha:1.0.1",
            "immutableReference": f"heartwisehub/pacs-ai-alpha@{DIGEST}",
            "registryDigest": DIGEST,
            "localId": "sha256:" + "f" * 64,
            "aliases": [],
        },
    }
    evidence.update(overrides)
    return evidence


def eligible_evidence(**overrides):
    evidence = TRUST.fixture_eligible_evidence(
        SOURCE_REVISION, MODEL_ID, MODEL_VERSION
    )
    evidence.update(overrides)
    return evidence


def make_bundle(*, key_seed: str = "fixture-a", key_id: str = KEY_ID, **kwargs):
    key = TRUST.synthesize_test_key(key_seed)
    identity = kwargs.pop("identity", TRUST.default_identity())
    eligibility = kwargs.pop(
        "eligibility",
        eligible_evidence(),
    )
    keys = kwargs.pop("keys", None)
    params = {
        "release_evidence": kwargs.pop("release_evidence", published_evidence()),
        "identity": identity,
        "eligibility": eligibility,
    }
    if keys is not None:
        params["keys"] = keys
    else:
        params["key_id"] = key_id
        params["key"] = key
    params.update(kwargs)
    return TRUST.build_signed_bundle(**params)


def make_policy(**overrides):
    policy = TRUST.default_policy()
    policy.update(overrides)
    return policy


def make_trust_root(
    *,
    key_seed: str = "fixture-a",
    key_id: str = KEY_ID,
    status: str = "active",
    extra_keys=None,
):
    key = TRUST.synthesize_test_key(key_seed)
    document = TRUST.build_trust_root_document(
        key_id=key_id, key=key, status=status, extra_keys=extra_keys
    )
    return _trust_root_from_document(document)


def _trust_root_from_document(document):
    keys = {}
    for entry in document["keys"]:
        keys[entry["keyId"]] = {
            "keyId": entry["keyId"],
            "status": entry["status"],
            "algorithm": entry["algorithm"],
            "keyMaterial": TRUST.decode_key_material(entry["keyMaterial"]),
        }
    return {"schemaVersion": 1, "keys": keys}


def default_verify_params(bundle, policy, trust_root, **overrides):
    params = {
        "mode": "site_candidate",
        "bundle": bundle,
        "policy": policy,
        "trust_root": trust_root,
        "expected_digest": DIGEST,
        "expected_model_id": MODEL_ID,
        "expected_model_version": MODEL_VERSION,
        "expected_reference": "heartwisehub/pacs-ai-alpha:1.0.1",
        "expected_source_revision": SOURCE_REVISION,
        "expected_platform": "linux/amd64",
        "packaged_weights_sha256": WEIGHTS,
    }
    params.update(overrides)
    return params


class ReleaseEvidenceTrustTests(unittest.TestCase):
    def setUp(self):
        self.bundle = make_bundle()
        self.policy = make_policy()
        self.trust_root = make_trust_root()

    def verify(self, **overrides):
        return TRUST.verify_before_use(
            **default_verify_params(self.bundle, self.policy, self.trust_root, **overrides)
        )

    def test_trusted_bundle_verifies_for_site_candidate(self):
        result = self.verify()
        self.assertTrue(result["verified"])
        self.assertEqual(DIGEST, result["registryDigest"])
        self.assertEqual(KEY_ID, result["keyId"])
        self.assertEqual(f"heartwisehub/pacs-ai-alpha@{DIGEST}", result["immutableReference"])
        self.assertEqual(TRUST.SIGNING_ALGORITHM, "HMAC-SHA256-DRY-RUN")
        self.assertEqual("HMAC-SHA256-DRY-RUN", self.bundle["signatures"][0]["algorithm"])
        self.assertEqual(
            "self-asserted-dry-run",
            self.bundle["signatures"][0]["identity"]["assertion"],
        )

    def test_substituted_tag_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "substituted|conflicting"):
            self.verify(expected_reference="heartwisehub/pacs-ai-alpha:9.9.9")

    def test_unexpected_signer_fails(self):
        other_root = make_trust_root(key_seed="fixture-b", key_id=OTHER_KEY_ID)
        with self.assertRaisesRegex(
            TRUST.ReleaseEvidenceTrustError, "unexpected signer|no acceptable"
        ):
            self.verify(trust_root=other_root)

    def test_conflicting_digest_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "conflicting registry digest"):
            self.verify(expected_digest=OTHER_DIGEST)

    def test_missing_required_bindings_fail(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expectedDigest"):
            TRUST.verify_before_use(
                mode="registration",
                bundle=self.bundle,
                policy=self.policy,
                trust_root=self.trust_root,
                expected_digest=None,
                expected_model_id=MODEL_ID,
                expected_model_version=MODEL_VERSION,
                expected_source_revision=SOURCE_REVISION,
            )
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expectedModelId"):
            self.verify(expected_model_id=None)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expectedModelVersion"):
            self.verify(expected_model_version=None)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expectedSourceRevision"):
            self.verify(expected_source_revision=None)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expectedPlatform"):
            self.verify(expected_platform=None)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "packagedWeightsSha256"):
            self.verify(packaged_weights_sha256=None)

    def test_model_binding_mismatch_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "model id"):
            self.verify(expected_model_id="Other")
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "model version"):
            self.verify(expected_model_version="9.9.9")

    def test_version_downgrade_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "model version"):
            self.verify(expected_model_version="2.0.0")

    def test_expired_exception_fails(self):
        expired = (datetime.now(timezone.utc) - timedelta(days=1)).isoformat().replace(
            "+00:00", "Z"
        )
        scan = TRUST.default_fixture_scan(
            policy_id="default-v1",
            findings=[{"cve": "CVE-2020-0001", "severity": "CRITICAL"}],
            exceptions=[
                {
                    "cve": "CVE-2020-0001",
                    "digest": DIGEST,
                    "severity": "CRITICAL",
                    "owner": "security-owner",
                    "reason": "temporary allow",
                    "expiresAt": expired,
                }
            ],
        )
        bundle = make_bundle(scan=scan)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expired"):
            self.verify(bundle=bundle)

    def test_scan_exception_requires_matching_digest_and_severity(self):
        expires = (datetime.now(timezone.utc) + timedelta(days=7)).isoformat().replace(
            "+00:00", "Z"
        )
        scan = TRUST.default_fixture_scan(
            policy_id="default-v1",
            findings=[{"cve": "CVE-2020-0003", "severity": "CRITICAL"}],
            exceptions=[
                {
                    "cve": "CVE-2020-0003",
                    "digest": OTHER_DIGEST,
                    "severity": "CRITICAL",
                    "owner": "security-owner",
                    "reason": "wrong digest",
                    "expiresAt": expires,
                }
            ],
        )
        bundle = make_bundle(scan=scan)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "digest"):
            self.verify(bundle=bundle)

        scan_missing_digest = TRUST.default_fixture_scan(
            policy_id="default-v1",
            findings=[{"cve": "CVE-2020-0003", "severity": "CRITICAL"}],
            exceptions=[
                {
                    "cve": "CVE-2020-0003",
                    "severity": "CRITICAL",
                    "owner": "security-owner",
                    "reason": "missing digest",
                    "expiresAt": expires,
                }
            ],
        )
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "digest"):
            self.verify(bundle=make_bundle(scan=scan_missing_digest))

    def test_scan_exception_lifetime_exceeds_max_days_fails(self):
        now = datetime.now(timezone.utc)
        issued = now.isoformat().replace("+00:00", "Z")
        expires = (now + timedelta(days=120)).isoformat().replace("+00:00", "Z")
        scan = TRUST.default_fixture_scan(
            policy_id="default-v1",
            findings=[{"cve": "CVE-2020-0004", "severity": "HIGH"}],
            exceptions=[
                {
                    "cve": "CVE-2020-0004",
                    "digest": DIGEST,
                    "severity": "HIGH",
                    "owner": "security-owner",
                    "reason": "too long",
                    "issuedAt": issued,
                    "expiresAt": expires,
                }
            ],
        )
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "maxExceptionDays"):
            self.verify(bundle=make_bundle(scan=scan), now=now)

    def test_catalog_retry_reuses_identical_evidence_without_rebuild(self):
        recovery = TRUST.catalog_recovery_inputs(self.bundle)
        self.assertFalse(recovery["rebuildAllowed"])
        self.assertEqual(DIGEST, recovery["registryDigest"])
        self.assertEqual("424242", recovery["runId"])
        self.assertEqual("1", recovery["runAttempt"])
        self.assertEqual(KEY_ID, recovery["signatureKeyId"])
        original_bytes = TRUST.canonical_json(self.bundle)
        # Catalog retry must reuse the original signed bundle bytes, not resign.
        result = self.verify(mode="catalog_recovery", bundle=self.bundle)
        self.assertTrue(result["verified"])
        self.assertEqual(original_bytes, TRUST.canonical_json(self.bundle))
        self.assertEqual(
            TRUST.sha256_digest(TRUST.canonical_json(self.bundle["releaseEvidence"])),
            TRUST.sha256_digest(TRUST.canonical_json(recovery["releaseEvidence"])),
        )

    def test_wrong_issuer_fails(self):
        identity = TRUST.default_identity(issuer="https://evil.example")
        bundle = make_bundle(identity=identity)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "issuer"):
            self.verify(bundle=bundle)

    def test_wrong_workflow_fails(self):
        identity = TRUST.default_identity(workflow_path=".github/workflows/untrusted.yml")
        bundle = make_bundle(identity=identity)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "workflow"):
            self.verify(bundle=bundle)

    def test_wrong_platform_fails(self):
        bundle = make_bundle(platform="linux/arm64")
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "platform"):
            self.verify(bundle=bundle)

    def test_wrong_source_revision_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "source revision"):
            self.verify(expected_source_revision="c" * 40)

    def test_changed_digest_in_bundle_fails_signature(self):
        tampered = copy.deepcopy(self.bundle)
        tampered["artifact"]["registryDigest"] = OTHER_DIGEST
        tampered["releaseEvidence"]["image"]["registryDigest"] = OTHER_DIGEST
        tampered["releaseEvidence"]["image"]["immutableReference"] = (
            f"heartwisehub/pacs-ai-alpha@{OTHER_DIGEST}"
        )
        with self.assertRaisesRegex(
            TRUST.ReleaseEvidenceTrustError, "signature is invalid|no acceptable"
        ):
            self.verify(bundle=tampered, expected_digest=OTHER_DIGEST)

    def test_status_or_publishing_tamper_fails_signature(self):
        tampered_status = copy.deepcopy(self.bundle)
        # Keep status signed for the status check, but corrupt publishing flags
        # that are covered by the HMAC payload.
        tampered_status["publishing"]["cosignEnabled"] = True
        with self.assertRaisesRegex(
            TRUST.ReleaseEvidenceTrustError, "signature is invalid|no acceptable|dry-run"
        ):
            self.verify(bundle=tampered_status)

    def test_missing_evidence_section_fails(self):
        for section in ("eligibility", "sbom", "provenance", "scan", "signatures"):
            with self.subTest(section=section):
                incomplete = copy.deepcopy(self.bundle)
                del incomplete[section]
                with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "missing evidence"):
                    self.verify(bundle=incomplete)

    def test_scanner_failure_fails(self):
        scan = TRUST.default_fixture_scan(policy_id="default-v1", status="failed")
        bundle = make_bundle(scan=scan)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "scanner"):
            self.verify(bundle=bundle)

    def test_missing_scanner_policy_blocks_promotion(self):
        bundle = make_bundle(
            scan={
                "scanner": "fixture-scanner",
                "status": "passed",
                "policyId": "other-policy",
                "findings": [],
                "exceptions": [],
            }
        )
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "policyId"):
            self.verify(bundle=bundle)

    def test_conflicting_tag_fails_before_activation(self):
        evidence = published_evidence()
        evidence["image"]["reference"] = "heartwisehub/pacs-ai-alpha:1.0.2"
        evidence["image"]["immutableReference"] = f"heartwisehub/other-model@{DIGEST}"
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "immutableReference"):
            make_bundle(release_evidence=evidence)

    def test_mismatched_packaged_bytes_fail_before_activation(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "packaged weights"):
            self.verify(packaged_weights_sha256="0" * 64)

    def test_tag_only_reference_rejected(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "tag-only"):
            TRUST.reject_tag_only_reference("heartwisehub/pacs-ai-alpha:1.0.1", None)

    def test_verifier_unavailable_fails_closed(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "unavailable"):
            TRUST.verify_before_use(
                mode="site_candidate",
                bundle=self.bundle,
                policy=self.policy,
                trust_root=self.trust_root,
                expected_digest=DIGEST,
                expected_model_id=MODEL_ID,
                expected_model_version=MODEL_VERSION,
                expected_source_revision=SOURCE_REVISION,
                expected_platform="linux/amd64",
                packaged_weights_sha256=WEIGHTS,
                verifier_available=False,
            )

    def test_missing_policy_fails_closed(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "policy is unavailable"):
            TRUST.verify_before_use(
                mode="registration",
                bundle=self.bundle,
                policy=None,
                trust_root=self.trust_root,
                expected_digest=DIGEST,
                expected_model_id=MODEL_ID,
                expected_model_version=MODEL_VERSION,
                expected_source_revision=SOURCE_REVISION,
            )

    def test_missing_trust_root_fails_closed(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "trust root is unavailable"):
            TRUST.verify_before_use(
                mode="registration",
                bundle=self.bundle,
                policy=self.policy,
                trust_root=None,
                expected_digest=DIGEST,
                expected_model_id=MODEL_ID,
                expected_model_version=MODEL_VERSION,
                expected_source_revision=SOURCE_REVISION,
            )

    def test_candidate_channel_rejected_for_stable_registration(self):
        evidence = published_evidence()
        evidence["release"]["channel"] = "CANDIDATE"
        evidence["release"]["sourceBranch"] = "feature/x"
        evidence["release"]["pullRequest"] = 1
        evidence["model"]["version"] = "1.0.1-rc.1.bbbbbbbbbbbb"
        evidence["image"]["reference"] = "heartwisehub/pacs-ai-alpha:1.0.1-rc.1.bbbbbbbbbbbb"
        eligibility = eligible_evidence()
        eligibility["model"]["version"] = "1.0.1-rc.1.bbbbbbbbbbbb"
        bundle = make_bundle(release_evidence=evidence, eligibility=eligibility)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "candidate credentials"):
            self.verify(
                mode="registration",
                bundle=bundle,
                expected_reference=evidence["image"]["reference"],
                expected_model_version="1.0.1-rc.1.bbbbbbbbbbbb",
            )

    def test_signing_failure_marks_ineligible_and_verify_rejects(self):
        bundle = copy.deepcopy(self.bundle)
        TRUST.mark_ineligible_pending_recovery(bundle, "signature upload failed after push")
        self.assertEqual("ineligible_pending_recovery", bundle["status"])
        self.assertTrue(bundle["recovery"]["required"])
        self.assertFalse(bundle["recovery"]["rebuildAllowed"])
        self.assertFalse(bundle["recovery"]["duplicateVersionAllowed"])
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "ineligible|recovery"):
            self.verify(bundle=bundle)

    def test_b2_placeholder_and_non_eligible_verdicts_rejected(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "b2-placeholder"):
            make_bundle(
                eligibility={
                    "schemaVersion": 1,
                    "kind": "model-release-eligibility",
                    "verdict": "eligible",
                    "binding": "b2-placeholder",
                    "source": {"repository": "HeartWise-AI/pacs-ai-backend", "revision": SOURCE_REVISION},
                    "model": {"id": MODEL_ID, "version": MODEL_VERSION},
                }
            )
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "eligible"):
            make_bundle(
                eligibility={
                    "schemaVersion": 1,
                    "kind": "model-release-eligibility",
                    "verdict": "ineligible",
                    "source": {"repository": "HeartWise-AI/pacs-ai-backend", "revision": SOURCE_REVISION},
                    "model": {"id": MODEL_ID, "version": MODEL_VERSION},
                }
            )

    def test_eligibility_required_for_sign(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "eligibility"):
            TRUST.build_signed_bundle(
                release_evidence=published_evidence(),
                key_id=KEY_ID,
                key=TRUST.synthesize_test_key("fixture-a"),
                identity=TRUST.default_identity(),
                eligibility=None,  # type: ignore[arg-type]
            )

    def test_flattened_eligibility_fields_accepted(self):
        eligibility = {
            "schemaVersion": 1,
            "kind": "model-release-eligibility",
            "verdict": "eligible",
            "sourceRevision": SOURCE_REVISION,
            "modelId": MODEL_ID,
            "modelVersion": MODEL_VERSION,
        }
        bundle = make_bundle(eligibility=eligibility)
        result = self.verify(bundle=bundle)
        self.assertTrue(result["verified"])

    def test_multi_signature_dual_sign_verifies(self):
        key_a = TRUST.synthesize_test_key("fixture-a")
        key_b = TRUST.synthesize_test_key("fixture-b")
        bundle = make_bundle(
            keys=[
                {"keyId": KEY_ID, "key": key_a},
                {"keyId": SECOND_KEY_ID, "key": key_b},
            ]
        )
        self.assertEqual(2, len(bundle["signatures"]))
        root = make_trust_root(
            extra_keys=[{"keyId": SECOND_KEY_ID, "key": key_b, "status": "active"}]
        )
        result = self.verify(bundle=bundle, trust_root=root)
        self.assertTrue(result["verified"])
        self.assertIn(result["keyId"], {KEY_ID, SECOND_KEY_ID})

    def test_retired_key_within_not_after_grace_accepted(self):
        now = datetime.now(timezone.utc)
        bundle = make_bundle(now=now, validity_days=30)
        retired_root = make_trust_root(status="retired")
        result = self.verify(bundle=bundle, trust_root=retired_root, now=now + timedelta(days=1))
        self.assertTrue(result["verified"])

    def test_retired_key_expired_rejected_unless_accepted_digest(self):
        now = datetime.now(timezone.utc)
        bundle = make_bundle(now=now - timedelta(days=10), validity_days=1)
        retired_root = make_trust_root(status="retired")
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "no acceptable"):
            self.verify(bundle=bundle, trust_root=retired_root, now=now)
        policy = make_policy(acceptedRetiredDigests=[DIGEST])
        result = self.verify(
            bundle=bundle, trust_root=retired_root, policy=policy, now=now
        )
        self.assertTrue(result["verified"])

    def test_revoked_key_always_rejected(self):
        revoked_root = make_trust_root(status="revoked")
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "revoked|no acceptable"):
            self.verify(trust_root=revoked_root)

    def test_revoked_digests_policy_rejects_artifact(self):
        policy = make_policy(revokedDigests=[DIGEST])
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "revoked"):
            self.verify(policy=policy)

    def test_outputs_redact_secret_shaped_fields(self):
        dirty = {
            "image": {"registryDigest": DIGEST},
            "dockerhub_token": "super-secret",
            "history": [{"Authorization": "Bearer abc", "digest": DIGEST}],
            "nested": {"hf_token": "hf_xxx", "ok": True},
        }
        redacted = TRUST.redact_secrets(dirty)
        self.assertEqual("[redacted]", redacted["dockerhub_token"])
        self.assertEqual("[redacted]", redacted["history"][0]["Authorization"])
        self.assertEqual("[redacted]", redacted["nested"]["hf_token"])
        self.assertEqual(DIGEST, redacted["image"]["registryDigest"])
        self.assertTrue(redacted["nested"]["ok"])

    def test_sign_and_verify_cli_output_redacts_secret_like_tokens(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            evidence_path = root / "model-release-evidence.json"
            eligibility_path = root / "eligibility.json"
            bundle_path = root / "signed-bundle.json"
            policy_path = root / "policy.json"
            trust_path = root / "trust.json"
            evidence_path.write_text(json.dumps(published_evidence()), encoding="utf-8")
            eligibility_path.write_text(json.dumps(eligible_evidence()), encoding="utf-8")
            policy_path.write_text(json.dumps(TRUST.default_policy()), encoding="utf-8")
            key = TRUST.synthesize_test_key("fixture-a")
            trust_doc = TRUST.build_trust_root_document(key_id=KEY_ID, key=key)
            trust_path.write_text(json.dumps(trust_doc), encoding="utf-8")

            sign_buffer = io.StringIO()
            with redirect_stdout(sign_buffer):
                code = TRUST.sign_main(
                    [
                        str(evidence_path),
                        "--output",
                        str(bundle_path),
                        "--key-id",
                        KEY_ID,
                        "--test-key-seed",
                        "fixture-a",
                        "--eligibility",
                        str(eligibility_path),
                    ]
                )
            self.assertEqual(0, code)
            sign_text = sign_buffer.getvalue()
            for token in SECRET_LIKE_PATTERNS:
                self.assertNotIn(token, sign_text)
            self.assertNotIn(trust_doc["keys"][0]["keyMaterial"], sign_text)

            verify_buffer = io.StringIO()
            with redirect_stdout(verify_buffer):
                code = TRUST.verify_main(
                    [
                        str(bundle_path),
                        "--policy",
                        str(policy_path),
                        "--trust-root",
                        str(trust_path),
                        "--mode",
                        "site_candidate",
                        "--expected-digest",
                        DIGEST,
                        "--expected-model-id",
                        MODEL_ID,
                        "--expected-model-version",
                        MODEL_VERSION,
                        "--expected-source-revision",
                        SOURCE_REVISION,
                        "--expected-platform",
                        "linux/amd64",
                        "--packaged-weights-sha256",
                        WEIGHTS,
                    ]
                )
            self.assertEqual(0, code)
            verify_text = verify_buffer.getvalue()
            for token in SECRET_LIKE_PATTERNS:
                self.assertNotIn(token, verify_text)
            self.assertNotIn(trust_doc["keys"][0]["keyMaterial"], verify_text)
            self.assertIn("immutableReference=", verify_text)

    def test_verify_cli_requires_bindings_beyond_digest(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            bundle_path = root / "signed-bundle.json"
            policy_path = root / "policy.json"
            trust_path = root / "trust.json"
            bundle_path.write_text(json.dumps(self.bundle), encoding="utf-8")
            policy_path.write_text(json.dumps(TRUST.default_policy()), encoding="utf-8")
            key = TRUST.synthesize_test_key("fixture-a")
            trust_path.write_text(
                json.dumps(TRUST.build_trust_root_document(key_id=KEY_ID, key=key)),
                encoding="utf-8",
            )
            with self.assertRaises(SystemExit):
                TRUST.verify_main(
                    [
                        str(bundle_path),
                        "--policy",
                        str(policy_path),
                        "--trust-root",
                        str(trust_path),
                        "--mode",
                        "site_candidate",
                        "--expected-digest",
                        DIGEST,
                    ]
                )

    def test_dry_run_never_claims_registry_publication(self):
        self.assertFalse(self.bundle["publishing"]["registrySignaturePublished"])
        self.assertFalse(self.bundle["publishing"]["cosignEnabled"])
        self.assertEqual("dry-run", self.bundle["mode"])
        self.assertNotIn("--enable-signing", Path(SCRIPT_PATH).read_text(encoding="utf-8"))

    def test_sign_and_verify_cli_round_trip(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            evidence_path = root / "evidence.json"
            eligibility_path = root / "eligibility.json"
            bundle_path = root / "bundle.json"
            policy_path = root / "policy.json"
            trust_path = root / "trust.json"
            evidence_path.write_text(json.dumps(published_evidence()), encoding="utf-8")
            eligibility_path.write_text(json.dumps(eligible_evidence()), encoding="utf-8")
            policy_path.write_text(json.dumps(TRUST.default_policy()), encoding="utf-8")
            key = TRUST.synthesize_test_key("fixture-a")
            trust_path.write_text(
                json.dumps(TRUST.build_trust_root_document(key_id=KEY_ID, key=key)),
                encoding="utf-8",
            )
            self.assertEqual(
                0,
                TRUST.sign_main(
                    [
                        str(evidence_path),
                        "--output",
                        str(bundle_path),
                        "--key-id",
                        KEY_ID,
                        "--test-key-seed",
                        "fixture-a",
                        "--eligibility",
                        str(eligibility_path),
                    ]
                ),
            )
            self.assertEqual(
                0,
                TRUST.verify_main(
                    [
                        str(bundle_path),
                        "--policy",
                        str(policy_path),
                        "--trust-root",
                        str(trust_path),
                        "--mode",
                        "site_candidate",
                        "--expected-digest",
                        DIGEST,
                        "--expected-model-id",
                        MODEL_ID,
                        "--expected-model-version",
                        MODEL_VERSION,
                        "--expected-source-revision",
                        SOURCE_REVISION,
                        "--expected-platform",
                        "linux/amd64",
                        "--packaged-weights-sha256",
                        WEIGHTS,
                    ]
                ),
            )
            self.assertEqual(
                1,
                TRUST.verify_main(
                    [
                        str(bundle_path),
                        "--policy",
                        str(policy_path),
                        "--trust-root",
                        str(trust_path),
                        "--mode",
                        "site_candidate",
                        "--expected-digest",
                        DIGEST,
                        "--expected-model-id",
                        MODEL_ID,
                        "--expected-model-version",
                        MODEL_VERSION,
                        "--expected-source-revision",
                        SOURCE_REVISION,
                        "--expected-platform",
                        "linux/amd64",
                        "--packaged-weights-sha256",
                        WEIGHTS,
                        "--verifier-unavailable",
                    ]
                ),
            )

    def test_active_exception_allows_blocked_severity_until_expiry(self):
        expires = (datetime.now(timezone.utc) + timedelta(days=7)).isoformat().replace(
            "+00:00", "Z"
        )
        scan = TRUST.default_fixture_scan(
            policy_id="default-v1",
            findings=[{"cve": "CVE-2020-0002", "severity": "HIGH"}],
            exceptions=[
                {
                    "cve": "CVE-2020-0002",
                    "digest": DIGEST,
                    "severity": "HIGH",
                    "owner": "model-owners",
                    "reason": "no upstream fix yet",
                    "expiresAt": expires,
                }
            ],
        )
        bundle = make_bundle(scan=scan)
        result = self.verify(bundle=bundle)
        self.assertTrue(result["verified"])

    def test_canonical_json_rejects_nan(self):
        with self.assertRaises(ValueError):
            TRUST.canonical_json({"value": math.nan})

    def test_load_json_object_rejects_duplicate_keys(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "dup.json"
            path.write_text('{"a": 1, "a": 2}\n', encoding="utf-8")
            with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "duplicate"):
                TRUST.load_json_object(path, "Dup")

    def test_workflow_is_path_filtered_and_credential_free(self):
        text = WORKFLOW_PATH.read_text(encoding="utf-8")
        self.assertIn("pull_request:", text)
        self.assertIn("push:", text)
        self.assertNotIn("workflow_dispatch:", text)
        self.assertNotIn("pull_request_target:", text)
        self.assertNotIn("id-token:", text)
        self.assertNotIn("${{ secrets.", text)
        self.assertNotIn("\nsecrets:", text)
        self.assertNotIn("pacs-ai-release", text)
        self.assertNotIn("environment: model-release", text)
        self.assertIn("contents: read", text)
        for path in VERIFY_PATH_FILTERS:
            self.assertIn(path, text)
        self.assertIn("python3 -m unittest scripts.tests.test_release_evidence_trust", text)

    def test_publish_workflow_manual_recovery_inputs_unchanged(self):
        text = PUBLISH_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("catalog_recovery_run_id", text)
        self.assertIn("validate_catalog_recovery.py", text)
        self.assertIn("workflow_dispatch:", text)

    def test_policy_example_matches_default_contract(self):
        example = json.loads(POLICY_EXAMPLE.read_text(encoding="utf-8"))
        self.assertEqual(1, example["schemaVersion"])
        self.assertTrue(example["requireSignature"])
        self.assertEqual([], example["revokedDigests"])
        self.assertEqual([], example["acceptedRetiredDigests"])
        self.assertEqual(90, example["scan"]["maxExceptionDays"])
        self.assertEqual(
            ".github/workflows/publish-model-image.yml",
            example["identity"]["workflowPath"],
        )

    def test_gitignore_and_docs_match_dry_run_contract(self):
        ignore = GITIGNORE_PATH.read_text(encoding="utf-8")
        self.assertIn("signed-bundle.json", ignore)
        self.assertIn("model-release-evidence.json", ignore)
        docs = DOCS_SIGNING.read_text(encoding="utf-8")
        self.assertIn("HMAC-SHA256-DRY-RUN", docs)
        self.assertIn("self-asserted", docs)
        self.assertIn("acceptedRetiredDigests", docs)
        self.assertIn("pinned build inputs", docs.lower())
        self.assertIn("--eligibility", docs)


if __name__ == "__main__":
    unittest.main()
