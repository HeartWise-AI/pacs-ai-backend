"""Behavioral tests for B3 signed release evidence (issue #825)."""

from __future__ import annotations

import copy
import importlib.util
import json
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPOSITORY_ROOT / "scripts" / "release_evidence_trust.py"
WORKFLOW_PATH = REPOSITORY_ROOT / ".github" / "workflows" / "verify-release-evidence.yml"
PUBLISH_WORKFLOW = REPOSITORY_ROOT / ".github" / "workflows" / "publish-model-image.yml"
POLICY_EXAMPLE = REPOSITORY_ROOT / ".github" / "release-trust-policy.example.json"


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
KEY_ID = "test-release-signer-1"
OTHER_KEY_ID = "unexpected-signer"


def published_evidence(**overrides):
    evidence = {
        "schemaVersion": 2,
        "status": "published",
        "automation": {
            "repository": "HeartWise-AI/pacs-ai-backend",
            "runId": "424242",
            "runAttempt": "1",
        },
        "model": {"id": "Example", "name": "Example", "version": "1.0.1"},
        "release": {
            "channel": "RELEASE",
            "baseVersion": "1.0.1",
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


def make_bundle(*, key_seed: str = "fixture-a", key_id: str = KEY_ID, **kwargs):
    key = TRUST.synthesize_test_key(key_seed)
    identity = kwargs.pop("identity", TRUST.default_identity())
    return TRUST.build_signed_bundle(
        release_evidence=kwargs.pop("release_evidence", published_evidence()),
        key_id=key_id,
        key=key,
        identity=identity,
        **kwargs,
    )


def make_policy(**overrides):
    policy = TRUST.default_policy()
    policy.update(overrides)
    return policy


def make_trust_root(*, key_seed: str = "fixture-a", key_id: str = KEY_ID, status: str = "active"):
    key = TRUST.synthesize_test_key(key_seed)
    document = TRUST.build_trust_root_document(key_id=key_id, key=key, status=status)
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


class ReleaseEvidenceTrustTests(unittest.TestCase):
    def setUp(self):
        self.bundle = make_bundle()
        self.policy = make_policy()
        self.trust_root = make_trust_root()

    def verify(self, **overrides):
        params = {
            "mode": "site_candidate",
            "bundle": self.bundle,
            "policy": self.policy,
            "trust_root": self.trust_root,
            "expected_digest": DIGEST,
            "expected_reference": "heartwisehub/pacs-ai-alpha:1.0.1",
            "expected_source_revision": SOURCE_REVISION,
            "expected_platform": "linux/amd64",
            "packaged_weights_sha256": WEIGHTS,
        }
        params.update(overrides)
        return TRUST.verify_before_use(**params)

    def test_trusted_bundle_verifies_for_site_candidate(self):
        result = self.verify()
        self.assertTrue(result["verified"])
        self.assertEqual(DIGEST, result["registryDigest"])
        self.assertEqual(KEY_ID, result["keyId"])

    def test_substituted_tag_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "substituted|conflicting"):
            self.verify(expected_reference="heartwisehub/pacs-ai-alpha:9.9.9")

    def test_unexpected_signer_fails(self):
        other_root = make_trust_root(key_seed="fixture-b", key_id=OTHER_KEY_ID)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "unexpected signer"):
            self.verify(trust_root=other_root)

    def test_conflicting_digest_fails(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "conflicting registry digest"):
            self.verify(expected_digest=OTHER_DIGEST)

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
                    "owner": "security-owner",
                    "reason": "temporary allow",
                    "expiresAt": expired,
                }
            ],
        )
        bundle = make_bundle(scan=scan)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "expired"):
            self.verify(bundle=bundle)

    def test_catalog_retry_reuses_identical_evidence_without_rebuild(self):
        recovery = TRUST.catalog_recovery_inputs(self.bundle)
        self.assertFalse(recovery["rebuildAllowed"])
        self.assertEqual(DIGEST, recovery["registryDigest"])
        self.assertEqual("424242", recovery["runId"])
        self.assertEqual("1", recovery["runAttempt"])
        retry_bundle = make_bundle(release_evidence=recovery["releaseEvidence"])
        result = self.verify(bundle=retry_bundle)
        self.assertTrue(result["verified"])
        self.assertEqual(
            TRUST.sha256_digest(TRUST.canonical_json(self.bundle["releaseEvidence"])),
            TRUST.sha256_digest(TRUST.canonical_json(retry_bundle["releaseEvidence"])),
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
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "signature is invalid"):
            self.verify(bundle=tampered, expected_digest=OTHER_DIGEST)

    def test_missing_evidence_section_fails(self):
        for section in ("eligibility", "sbom", "provenance", "scan", "signature"):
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
                verifier_available=False,
            )

    def test_missing_policy_fails_closed(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "policy is unavailable"):
            TRUST.verify_before_use(
                mode="registration",
                bundle=self.bundle,
                policy=None,
                trust_root=self.trust_root,
            )

    def test_missing_trust_root_fails_closed(self):
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "trust root is unavailable"):
            TRUST.verify_before_use(
                mode="registration",
                bundle=self.bundle,
                policy=self.policy,
                trust_root=None,
            )

    def test_candidate_channel_rejected_for_stable_registration(self):
        evidence = published_evidence()
        evidence["release"]["channel"] = "CANDIDATE"
        evidence["release"]["sourceBranch"] = "feature/x"
        evidence["release"]["pullRequest"] = 1
        evidence["model"]["version"] = "1.0.1-rc.1.bbbbbbbbbbbb"
        evidence["image"]["reference"] = "heartwisehub/pacs-ai-alpha:1.0.1-rc.1.bbbbbbbbbbbb"
        bundle = make_bundle(release_evidence=evidence)
        with self.assertRaisesRegex(TRUST.ReleaseEvidenceTrustError, "candidate credentials"):
            self.verify(mode="registration", bundle=bundle, expected_reference=evidence["image"]["reference"])

    def test_signing_failure_marks_ineligible_pending_recovery(self):
        bundle = copy.deepcopy(self.bundle)
        TRUST.mark_ineligible_pending_recovery(bundle, "signature upload failed after push")
        self.assertEqual("ineligible_pending_recovery", bundle["status"])
        self.assertFalse(bundle["recovery"]["rebuildAllowed"])
        self.assertFalse(bundle["recovery"]["duplicateVersionAllowed"])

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

    def test_dry_run_never_claims_registry_publication(self):
        self.assertFalse(self.bundle["publishing"]["registrySignaturePublished"])
        self.assertFalse(self.bundle["publishing"]["cosignEnabled"])
        self.assertEqual("dry-run", self.bundle["mode"])

    def test_sign_and_verify_cli_round_trip(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            evidence_path = root / "evidence.json"
            bundle_path = root / "bundle.json"
            policy_path = root / "policy.json"
            trust_path = root / "trust.json"
            evidence_path.write_text(json.dumps(published_evidence()), encoding="utf-8")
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
                    "owner": "model-owners",
                    "reason": "no upstream fix yet",
                    "expiresAt": expires,
                }
            ],
        )
        bundle = make_bundle(scan=scan)
        result = self.verify(bundle=bundle)
        self.assertTrue(result["verified"])

    def test_workflow_is_credential_free_and_not_on_pull_request(self):
        text = WORKFLOW_PATH.read_text(encoding="utf-8")
        self.assertIn("workflow_dispatch:", text)
        self.assertNotIn("pull_request:", text)
        self.assertNotIn("pull_request_target:", text)
        self.assertNotIn("id-token:", text)
        self.assertNotIn("${{ secrets.", text)
        self.assertNotIn("secrets:", text)
        self.assertNotIn("pacs-ai-release", text)
        self.assertNotIn("environment: model-release", text)
        self.assertIn("contents: read", text)

    def test_publish_workflow_manual_recovery_inputs_unchanged(self):
        text = PUBLISH_WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("catalog_recovery_run_id", text)
        self.assertIn("validate_catalog_recovery.py", text)
        self.assertIn("workflow_dispatch:", text)

    def test_policy_example_matches_default_contract(self):
        example = json.loads(POLICY_EXAMPLE.read_text(encoding="utf-8"))
        self.assertEqual(1, example["schemaVersion"])
        self.assertTrue(example["requireSignature"])
        self.assertEqual(
            ".github/workflows/publish-model-image.yml",
            example["identity"]["workflowPath"],
        )


if __name__ == "__main__":
    unittest.main()
