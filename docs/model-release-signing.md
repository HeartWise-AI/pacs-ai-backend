# Signed release evidence and verification (B3)

A registry digest identifies image bytes. Catalog registration and site candidate
execution also need evidence that those bytes came from the trusted publication
workflow, passed scan policy, and bind B2 eligibility without rebuilding.

This document is the verification contract for **A4** (site worker) and **B4**
(catalog publication). Signing remains **dry-run only** in this change: synthetic
HMAC keys, no cosign/KMS credentials, and no registry signature publication.

## Components

| Path | Role |
| --- | --- |
| `scripts/release_evidence_trust.py` | Canonical payload, dry-run sign, fail-closed verify |
| `scripts/sign_release_evidence.py` | CLI for dry-run signing of published evidence |
| `scripts/verify_release_evidence.py` | CLI A4/registration should mirror before use |
| `.github/release-trust-policy.example.json` | Pinned issuer, workflow, ref, scan policy |
| `api-pacs/.../modelupgrade/release_evidence.go` | Go gate: fail closed when verification is required |

## Verification interface (fail closed)

Callers must invoke verification **before** pulling for activation or creating a
candidate container. Any of the following is a hard deny:

- verifier process/library unavailable
- policy file missing or unreadable
- trust root missing, empty, or without an active key
- signed bundle missing when signatures are required
- tag-only image reference (no `sha256:` digest)
- unexpected signer `keyId`, issuer, repository, workflow, or protected ref
- platform, source revision, digest, or tag mismatch
- missing SBOM, provenance, eligibility, or scan sections
- scanner `failed` / `error` / `unavailable`, or missing scanner evidence when required
- expired vulnerability exception (exceptions need owner, reason, expiry)
- candidate-channel credentials used for stable registration
- packaged weights fingerprint mismatch

Python entrypoint:

```bash
python3 scripts/verify_release_evidence.py bundle.json \
  --policy .github/release-trust-policy.example.json \
  --trust-root /restricted/trust-root.json \
  --mode site_candidate \
  --expected-digest 'sha256:…'
```

Modes: `registration`, `site_candidate`, `catalog_recovery`, `mirror`,
`offline_bundle`.

Go mirror (A4):

```go
err := modelupgrade.VerifyReleaseEvidenceBeforeUse(ctx, verifier, require, request)
```

`CoordinatorConfig.RequireReleaseEvidenceVerification` defaults to **false** so
existing unsigned workloads are not stopped. When set true, a nil verifier fails
closed and never reaches `CreateCandidateContainer`.

## Dry-run signing

```bash
python3 scripts/sign_release_evidence.py model-release-evidence.json \
  --output signed-bundle.json \
  --key-id test-release-signer-1 \
  --test-key-seed 'fixture-only'
```

The bundle records `mode: dry-run`, `publishing.cosignEnabled: false`, and
`publishing.registrySignaturePublished: false`. Production cosign/OIDC wiring is
out of scope until separately authorized.

## Catalog recovery

After a catalog outage, retry registration with the **original** signed bundle:

- same `releaseEvidence` (run id, attempt, digest)
- `rebuildAllowed: false`
- re-verify signature before activation

If signing fails after a successful push, mark the artifact
`ineligible_pending_recovery` and keep the version out of eligibility until a
verified recovery completes. Do not retag or publish a duplicate version.

Manual recovery on the protected `Publish inference model image` workflow
(`catalog_recovery_run_id`) is unchanged.

## Trust-root rotation

1. Generate new key material in restricted storage (never commit production keys).
2. Add the new key as `active` alongside the previous key.
3. Dual-sign during overlap so sites with either key verify.
4. Set the old key to `retired`, then `revoked` after every site syncs.
5. Quarantine digests signed only by revoked keys.

Keep trust roots and site evidence outside GitHub. Fixture keys in tests are
synthetic HMAC material derived from seeds.

## Compatibility

- Legacy catalog entries without signatures continue to run while
  `RequireReleaseEvidenceVerification` is false.
- Inventory may keep `signatureVerified: false` until sites enable verification.
- B2 eligibility objects are digested into the signed payload; replace the
  placeholder with real B2 evidence before protected publication.
- B4 publishes catalog metadata separately from site credentials.

## Restricted evidence storage

Store signed bundles, scan reports, SBOMs, and trust roots in site-restricted
locations. Redact token, password, and key material before writing CI summaries
(`redact_secrets`). Never commit patient data or production credentials.
