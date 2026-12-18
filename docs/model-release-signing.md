# Signed release evidence and verification (B3)

A registry digest identifies image bytes. Catalog registration and site candidate
execution also need evidence that those bytes came from the trusted publication
workflow, passed scan policy, and bind B2 eligibility without rebuilding.

This document is the verification contract for **A4** (site worker) and **B4**
(catalog publication). Signing remains **dry-run only** in this change: synthetic
`HMAC-SHA256-DRY-RUN` keys, self-asserted identity fields (not OIDC-proven), no
cosign/KMS credentials, and no registry signature publication.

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
candidate container. Catalog bindings are required on every call:

- `expected_digest`
- `expected_model_id`
- `expected_model_version`
- `expected_source_revision`

Modes `site_candidate`, `mirror`, and `offline_bundle` also require
`expected_platform` and `packaged_weights_sha256`. `expected_reference` remains
optional for tag-conflict checks.

Any of the following is a hard deny:

- verifier process/library unavailable
- policy file missing or unreadable
- trust root missing, empty, or without an acceptable key
- signed bundle missing when signatures are required
- bundle `status` other than `signed`, or `recovery.required`
- tag-only image reference (no `sha256:` digest)
- unexpected signer `keyId`, issuer, repository, workflow, or protected ref
- platform, source revision, model id/version, digest, or tag mismatch
- missing SBOM, provenance, eligibility, scan, or `signatures` sections
- B2 eligibility that is not `kind=model-release-eligibility` with `verdict=eligible`
  (including `binding=b2-placeholder` and any non-eligible verdict)
- scanner `failed` / `error` / `unavailable`, or missing scanner evidence when required
- vulnerability exception missing matching artifact `digest` + `severity`, owner,
  reason, or expiry; exceptions may not exceed `scan.maxExceptionDays` (default 90)
- artifact digest listed in policy `revokedDigests`
- only revoked or expired-retired signatures (see rotation)
- candidate-channel credentials used for stable registration
- packaged weights fingerprint mismatch

Successful verification returns `immutableReference` as `imageRepository@registryDigest`.

Python entrypoint:

```bash
python3 scripts/verify_release_evidence.py signed-bundle.json \
  --policy .github/release-trust-policy.example.json \
  --trust-root /restricted/trust-root.json \
  --mode site_candidate \
  --expected-digest 'sha256:…' \
  --expected-model-id Example \
  --expected-model-version 1.0.1 \
  --expected-source-revision 'bbbb…' \
  --expected-platform linux/amd64 \
  --packaged-weights-sha256 'aaaa…'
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

## Dry-run signing vs cosign

```bash
python3 scripts/sign_release_evidence.py model-release-evidence.json \
  --output signed-bundle.json \
  --key-id test-release-signer-1 \
  --test-key-seed 'fixture-only' \
  --eligibility eligibility.json
```

| | `HMAC-SHA256-DRY-RUN` (this change) | Cosign / OIDC (later) |
| --- | --- | --- |
| Key material | Synthetic seed-derived HMAC | KMS / workload identity |
| Identity | **Self-asserted** fields in the bundle | Proven OIDC claims |
| Registry | Never publishes signatures | Signs and attaches to digest |
| Flags | Always dry-run (`cosignEnabled: false`) | Separate authorized change |

The bundle records `mode: dry-run`, `publishing.cosignEnabled: false`, and
`publishing.registrySignaturePublished: false`. Bundle `status`, `mode`, and
`publishing` are part of the signed HMAC payload so tampering fails crypto.
Eligibility is required at sign time; there is no placeholder default.

## Multi-signature rotation

Bundles carry a `signatures` array. Verification succeeds when **at least one**
signature validates against the trust root:

1. `active` keys are accepted while `now <= notAfter`.
2. `retired` keys remain acceptable during grace (`now <= notAfter`) or when the
   artifact digest is listed in policy `acceptedRetiredDigests`.
3. `revoked` keys always fail.
4. If every signature is revoked or expired-retired, verification fails.

Rotation procedure:

1. Generate new key material in restricted storage (never commit production keys).
2. Add the new key as `active` alongside the previous key.
3. Dual-sign during overlap so sites with either key verify.
4. Set the old key to `retired`, then `revoked` after every site sync.
5. Quarantine digests signed only by revoked keys (`revokedDigests`).

## Catalog recovery

After a catalog outage, retry registration with the **original** signed bundle
bytes (same `canonical_json`):

- same `releaseEvidence` (run id, attempt, digest)
- `rebuildAllowed: false`
- re-verify signature before activation

If signing fails after a successful push, mark the artifact
`ineligible_pending_recovery` (`recovery.required: true`) and keep the version
out of eligibility until a verified recovery completes. Verification rejects
those bundles. Do not retag or publish a duplicate version.

Manual recovery on the protected `Publish inference model image` workflow
(`catalog_recovery_run_id`) is unchanged.

## Pending for #825 (not in this dry-run)

This dry-run contract does **not** yet deliver:

- pinned build inputs / Actions / base image pins for publication
- real SBOM generation for the validated image
- real in-toto provenance attestation
- a real vulnerability scanner (fixtures only)
- private registry access controls for restricted weights

Those remain follow-up work on #825 before protected production signing.

## Compatibility

- Legacy catalog entries without signatures continue to run while
  `RequireReleaseEvidenceVerification` is false.
- Inventory may keep `signatureVerified: false` until sites enable verification.
- B2 eligibility must be real `model-release-eligibility` evidence with
  `verdict: eligible` before signing; nested `source`/`model` is preferred,
  flattened `sourceRevision`/`modelId`/`modelVersion` is accepted.
- B4 publishes catalog metadata separately from site credentials.

## Restricted evidence storage

Store signed bundles, scan reports, SBOMs, and trust roots in site-restricted
locations. Redact token, password, and key material before writing CI summaries
(`redact_secrets`). Never commit patient data or production credentials. Local
fixture outputs such as `signed-bundle.json` and `model-release-evidence.json`
are gitignored.
