# Reproducible model image releases

PACS-AI builds an inference image once, identifies it by registry digest, and promotes that same artifact between environments. Protected candidate workflows may publish prerelease images for controlled pre-merge validation. Official stable publication happens only after merge through the protected `Publish inference model image` workflow.

## Trust boundary

The release job runs on a HeartWise-controlled GitHub Actions runner labeled `pacs-ai-release`. GitHub schedules the job, but the Hugging Face and Docker Hub credentials remain in host-managed files on that runner:

```text
/etc/pacs-ai-release/secrets/hf_token
/etc/pacs-ai-release/secrets/dockerhub_username
/etc/pacs-ai-release/secrets/dockerhub_token
/etc/pacs-ai-release/secrets/firebase_superuser_key
```

Use a dedicated, read-only Hugging Face token with access only to the required gated repositories. The Docker Hub token should be limited to the `heartwisehub` publication scope. Give the files to the runner service account with mode `0600`; they must never be placed in the repository or workspace.

The workflow creates a temporary Docker configuration, authenticates with `--password-stdin`, and removes that configuration after the job. Hugging Face credentials are supplied to Docker with a BuildKit secret and are not stored in image layers, build arguments, logs, or release evidence.

Because model weights are embedded in the image, gated or restricted weights must be published only to a registry repository with equivalent access controls.

The runner must belong to the `pacs-model-release-approved` runner group and provide Linux, Docker with BuildKit, Python 3.9 or newer, outbound access to Hugging Face, Docker Hub, and the PACS-AI catalog API. Give it the labels `self-hosted`, `linux`, `x64`, `sd4health`, and `pacs-ai-release`, and restrict the runner group to the trusted publication workflow. Configure the GitHub `model-release` environment with required reviewers, an HTTPS `PACS_AI_CATALOG_API_URL` environment variable, and an optional positive-integer `PACS_AI_RELEASE_MIN_FREE_GIB` variable (default: `25`) so a queued publication cannot access the runner until an authorized person approves it. Protect `master` and restrict who can dispatch release workflows.

The workflow checks free disk space before building. If free space is below the configured minimum, it removes only unused Docker build cache older than 24 hours while retaining 10 GB of cache, then checks space again. It never prunes images, containers, or volumes during this recovery. If space is still insufficient, expand the runner filesystem or inspect its usage; the build remains blocked. The workflow removes only local image references stamped with the workflow's exact Git revision, and deletes its temporary Docker credentials. It deliberately preserves BuildKit cache for subsequent releases. Configure a size or age limit for that cache on the dedicated runner; do not use an unrestricted system-wide prune on a machine that hosts other Docker workloads. Release evidence is uploaded even when the later catalog-registration step fails, allowing registration to be retried without rebuilding the image.

`.github/model-image-repositories.json` is the authoritative model-directory to Docker Hub repository allowlist. Release workflows resolve the repository from this file and never accept a caller-selected destination. A local `--image-repository` argument is only an assertion and must match the mapped value exactly.

## Manifest contract

An official release requires complete provenance in `data/model_info.json`. `sourceRevision` may remain `null` in Git because the workflow stamps the exact checked-out commit:

```json
{
  "version": "6.0.0",
  "provenance": {
    "sourceRepository": "HeartWise-AI/pacs-ai-backend",
    "sourceRevision": null,
    "modelRepository": "heartwise/deepcoro_clip_cardiosyntax",
    "modelRevision": "1ffb38cfc10fa10c4b60f44746063feb860eeba0",
    "weightsPath": "v6_20260929-203527/models/best_model_epoch_19.pt",
    "weightsSha256": "856f5d6523c25a45c62886bf6cd1d351297821f60c3465a20b962aa46fa08ec0"
  }
}
```

The official Dockerfile consumes the corresponding `PACS_AI_*` build arguments. A downloader may use `snapshot_download`, `hf_hub_download`, or model-specific logic, but it must download the declared immutable revision and fail when the declared checkpoint does not match `weightsSha256`.

## Pull request checks

A model release PR establishes the release inputs and tests without receiving publication credentials. It must verify:

- semantic model version and complete provenance;
- immutable Hugging Face revision and safe checkpoint path;
- checkpoint fingerprint behavior using controlled fixtures;
- Dockerfile BuildKit-secret usage and provenance build arguments;
- runtime resource and model-info contracts;
- model-specific startup and inference behavior.

Do not publish an official release from a pull-request commit. A protected candidate workflow may publish a clearly identified prerelease using restricted credentials. The official `sourceRevision` is the reviewed commit reachable from `master` that is actually checked out for the stable release.

## Local candidate build

Use the same release command without `--publish` to build and verify a candidate from a clean checkout:

```bash
python3 scripts/release-model.py \
  inference-models/DeepCORO-SYNTAX \
  --image-repository heartwisehub/pacs-ai-deepcoro-syntax \
  --hf-token-file /secure/path/hf_token \
  --evidence release-evidence.json
```

This operation:

1. validates the manifest, image namespace, Git state, and Dockerfile contract;
2. stamps the exact Git commit and manifest provenance into build arguments and OCI labels;
3. mounts the Hugging Face token only for the download instruction;
4. builds the semantic-version tag without creating `latest`;
5. inspects the local image labels and independently re-hashes the packaged checkpoint;
6. starts a temporary container and compares `/inference/model-info` with the release inputs;
7. writes build evidence without a registry digest.

`Dockerfile.local` is a development-only path for weights already present on disk. It must verify those bytes before use, carry the `ai.heartwise.release.channel=local` label, and use a visibly local tag. It is never accepted by `release-model.py` and must not publish an official version.

### Local-only source trees

Some model directories are intentionally not publishable yet (for example private development fits). Mark them in `data/model_info.json` with:

```json
{
  "releaseChannel": "local"
}
```

A local-only tree keeps the usual source checks (`manifest`, helpers, OpenAPI, artifacts, model tests) and must ship `Dockerfile.local` instead of an official `Dockerfile`. Source verification **skips** the image-repository approval and the official release Dockerfile contract with an explicit skip reason. It is an error for a local-only tree to declare `provenance`, appear in `.github/model-image-repositories.json`, or be accepted by `scripts/release-model.py` / the publish workflow. Omit `releaseChannel` for normal release candidates.

## Post-merge release plan (B1)

After a merge to `master`, the credential-free `Plan model releases` workflow
(`.github/workflows/plan-model-releases.yml`) compares the exact before/after
commit range and writes a deterministic review plan. It runs on `ubuntu-latest`
with `contents: read` only. It does not use the `model-release` environment, the
`pacs-model-release-approved` runner group, catalog credentials, or image
registry credentials, and it never dispatches publication.

Selection rules:

- Documentation-only changes (`docs/`, top-level guides, model `README.md`
  files, and similar) produce a `noop` plan and publish nothing.
- Known no-impact roots (`api-pacs/`, site services, most non-release scripts and
  workflows, planner/dev config such as `.pre-commit-config.yaml`, `.vscode/`,
  and `inference-models/tests/`) also produce a `noop` for publication.
- Paths under `inference-models/<Model>/` select that model. Nested family
  directories use the approved mapping key when present. Files directly under
  `inference-models/` (other than documentation) are undetermined impact and
  block the plan.
- Shared runtime, packaging, mapping, or protected publish-path changes
  (`inference-model-template/**`, `scripts/release-model.py`,
  `.github/model-image-repositories.json`,
  `.github/workflows/publish-model-image.yml`, and related release scripts)
  select every mapped publishable model. When those models lack reviewed
  version bumps, the plan outcome is `blocked` (not a silent skip); with bumps
  it becomes a review list.
- Any other path is an undetermined impact: the plan is `blocked` with the
  unknown paths listed. Silent skips are not allowed.
- `releaseChannel: "local"` trees are excluded from publication.
- Unmapped directories cannot resolve a caller-selected registry; they stay off
  the publish matrix.
- An affected mapped model must carry a reviewed semantic version increase and
  complete immutable provenance (`modelRevision`, `weightsPath`,
  `weightsSha256`, …). Missing bumps or incomplete provenance block the plan so
  publication cannot proceed silently.
- Automatic publication remains disabled until a trusted behavior job exists and
  B3 signs eligibility evidence. B2 fetches live Unit-tests proof on master push
  (`--fetch-ci`) and records `--eligibility-evidence` per model/version. The
  planner ignores `--unit-tests-verified` (never prints Unit tests verified as
  true) and rejects `--allow-auto-publish`. The planner's producer check reads
  self-declared `producer` fields on the evidence JSON and is advisory only
  until B3 signing; auto-publish stays locked. Planner/`workflow_dispatch`
  artifacts are not trusted.
- The planner never edits `version` or provenance. Models stay `review_ready`
  for the protected manual workflow until B3–B4.
- Absent history (all-zero base SHA) or a base that is not an ancestor of the
  planned head fails visibly. Manual `workflow_dispatch` runs also require the
  planned head to be reachable from `origin/master` so unreviewed commits cannot
  be planned.
- The plan pins `baseRevision`, `headRevision`, model versions, and mapped image
  repositories so a later merge cannot rewrite a recorded plan’s inputs.
- Each push/dispatch gets its own planner run (no shared concurrency queue) so a
  pending before..after range is never cancelled by a later push.

Dry-run locally:

```bash
python3 scripts/plan_model_releases.py \
  --base <exclusive-base-sha> \
  --head HEAD \
  --json model-release-plan.json \
  --summary model-release-plan.md
```

Manual recovery of catalog registration from saved release evidence stays on the
protected `Publish inference model image` workflow (`catalog_recovery_run_id`)
and does not rebuild.

## Release eligibility evidence

B2 binds a reviewed `master` revision to live GitHub Unit-tests evidence (and
optional behavior JSON) before a candidate may advance. The evaluator
(`scripts/evaluate_release_eligibility.py`) and workflow
(`.github/workflows/evaluate-release-eligibility.yml`) use `GITHUB_TOKEN` with
`contents: read`, `actions: read`, `checks: read`, and `pull-requests: read`
only. No registry login, catalog secrets, `id-token`, `pull_request_target`, or
publish dispatch. The workflow’s path-filtered `pull_request` job runs only the
Python eligibility/planner `unit-tests` (no `--fetch-ci`); release eligibility
evaluation itself runs on `master` pushes (and `workflow_dispatch`). Live CI
verification failures still write `needs_trusted_rerun` JSON/summary evidence
and fail closed. They never modify `self-hosted-unit-tests*.yml` or
`publish-model-image.yml`.

### Live CI fetch (master push)

On push to `master`, the workflow fetches the merged PR head into the checkout,
then runs `--fetch-ci` against `github.sha`:

1. `GET /commits/{sha}/pulls` → merged PR whose `merge_commit_sha` equals the
   reviewed commit; record `head.sha` and approvals (recorded, not invented).
   The workflow also `git fetch`es that head so squash/rebase trees resolve.
2. Paginated `GET /commits/{head}/check-runs?filter=latest` (fail closed on API
   error, rate limit, or truncated pages; Link URLs must stay on
   `https://api.github.com`) → keep only checks with `name` exactly
   `unit-tests / Unit tests` and `app.id` `15368`, then require
   `status=completed` / `conclusion=success`.
3. Resolve `GET /actions/runs/{id}` (newest attempt) → require
   `path=.github/workflows/self-hosted-unit-tests-pr.yml`,
   `event=pull_request`, `head_sha` equals the PR head, and API
   `status=completed` / `conclusion=success` (not hardcoded in evidence).
   Require `check.check_suite.id == workflow_run.check_suite_id`, and confirm
   the Unit tests job's `run_attempt` matches `workflow_run.run_attempt`.
4. Re-read the PR head after checks (TOCTOU). Reject a moved head.
5. Compute trees with `git rev-parse <sha>^{tree}` in the checkout (40-hex Git
   object IDs). Require `reviewedTree == testedTree`. For two-parent merge
   commits, also require the tested tip as a parent
   (`merge_commit_tree_match`). Squash and rebase merges use tree equality
   alone (`squash_tree_match` / `rebase_tree_match`); a non-equal tree fails.

`workflow_dispatch` Unit tests runs and `manual-tests` workflows are rejected
outright. Empty path/name/event/run status/conclusion fields never pass.

### Verdicts and behavior

B2 does **not** run inference or use GPU/self-hosted runners. Optional behavior
JSON (relative path only; no `..` or absolute paths in Actions) is compared to
the reviewed commit’s `model_info.json` (`--model-id`, `--version`, fingerprint,
weights). Metrics require at least one bound; regressions fail.

Because behavior evidence is not yet produced by a trusted isolated job, the
highest verdict is `ci_verified_behavior_unverified` — never `eligible`.
`connectedSiteEligible` stays false. A trusted isolated behavior job is a
documented follow-up before B3 can treat a release as fully eligible.

### Evidence schema (B3 interface — keep stable)

`model-release-eligibility.json` (`schemaVersion: 1`,
`kind: model-release-eligibility`):

- `verdict`: `ci_verified_behavior_unverified` | `ineligible` | `needs_trusted_rerun`
  (`eligible` reserved for trusted behavior + B3)
- `ciVerified`, `behaviorTrusted` (always false in B2), `connectedSiteEligible`
- `unitTestsVerified` always `false` in emitted plans/evidence for planner use
- `source.repository` / `source.revision` / `source.mergeStrategy`
- `model.id` / `model.version` / optional `model.directory`
- `producer`: `eventName`, `runId`, `runAttempt`, `workflowFile` / path, `ref`
  (self-declared; planner treats this check as advisory until B3 signing)
- `ci` check/run/workflow identity, trees, pull number, recorded approvals
- `behavior` (optional) fixture hash, prediction digest, hardware, metrics, weights
- `blockingIssues`, `remediation`
- `digestBinding: "pending_b3"`

Evidence never contains credentials, fixture input bytes, DICOM/pixels, or raw
predictions. Local fixture evaluation (tests only):

```bash
python3 scripts/evaluate_release_eligibility.py \
  --reviewed-revision <40-char-sha> \
  --fetch-ci \
  --json model-release-eligibility.json \
  --summary model-release-eligibility.md
```

Publication remains a separate protected workflow.

## Official publication

From the GitHub Actions page, select `Publish inference model image` on `master` and provide:

- the model directory under `inference-models/`;
- whether to publish the optional `latest` alias.

The workflow obtains the Docker repository from `.github/model-image-repositories.json`. An unmapped model is rejected before authentication or build work begins.

The protected `model-release` environment provides manual approval. The workflow refuses commits not reachable from `origin/master` and refuses to overwrite an existing semantic-version tag. It then runs:

```text
preflight -> build -> inspect -> runtime check -> push version -> resolve digest -> evidence
```

The versioned image and immutable digest are authoritative. `latest`, when explicitly requested, is only a convenience alias and is never recorded as deployment identity. After publication, the workflow sends the verified release evidence to the catalog API. This creates an immutable, idempotent Firestore catalog entry; it does not deploy the image.

## Candidate publication contract

The release engine also supports protected pre-merge candidate builds. The source manifest keeps the intended stable version, while candidate mode derives an immutable prerelease version from the pull request and the first 12 characters of the source revision. For example, manifest version `6.0.1`, pull request `366`, and source revision `df1984511ec9...` produce `6.0.1-rc.366.df1984511ec9`. The full revision remains in provenance. The derived version is stamped into the Docker tag, OCI labels, container environment, runtime model-info response, and release evidence without modifying the source manifest.

Candidate publication requires explicit branch, pull-request, and workflow-run identity:

```bash
python3 scripts/release-model.py \
  inference-models/DeepCORO-SYNTAX \
  --channel candidate \
  --source-branch issue-365-transactional-model-upgrades \
  --pull-request 366 \
  --workflow-run 123456 \
  --image-repository heartwisehub/pacs-ai-deepcoro-syntax \
  --hf-token-file /secure/path/hf_token \
  --publish \
  --reuse-existing \
  --evidence model-release-evidence.json
```

Candidate mode permits an unmerged clean commit but never publishes `latest`. `--reuse-existing` pulls and fully revalidates an existing immutable tag instead of rebuilding or pushing it; any label, runtime metadata, or packaged-weight mismatch fails the run. The candidate GitHub workflow must use restricted candidate credentials and an approved environment. Official publication remains restricted to stable versions whose commits are reachable from `origin/master`.

The catalog stores `channel`, `baseVersion`, `sourceBranch`, `pullRequest`, and `workflowRun` with each immutable artifact. Existing records without these fields are treated as `RELEASE` records whose base version equals their published version. Candidate records require a prerelease version derived from `baseVersion` plus complete branch, pull-request, and workflow-run context.

Candidate deployment is denied by default. Set `INFERENCE_ALLOW_CANDIDATE_DEPLOYMENTS=true` only in controlled development or staging environments that are intended to run pre-merge artifacts. Production environments should leave it false. The backend enforces this rule before pulling an image; frontend filtering is only a presentation convenience and is not the security boundary.

## Release evidence

The workflow uploads `model-release-evidence.json` and includes it in the job summary. It records:

- model ID, name, and semantic version;
- PACS-AI source repository and commit;
- model repository and immutable revision;
- checkpoint path and SHA-256;
- versioned image reference and local image ID;
- resolved registry digest and immutable image reference;
- GitHub actor and workflow run identity.
- release channel, intended stable version, source branch, pull request, and whether an existing image was reused.

It never records a token, password, secret path, or secret value. If catalog registration must be retried independently, download the evidence artifact and run `scripts/register-model-release.py` with the protected catalog URL and credential file. The operation is idempotent for the same artifact and rejects conflicting metadata. Pass `--api-url` with the instance's API path prefix (for example `https://<host>/api` when nginx serves the backend under `/api`). A backend certificate signed by a private CA needs `--ca-file <ca.pem>`; `--insecure` skips TLS verification and is only for an expired certificate on a trusted network.

## Version policy

- New or retrained weights increment the major version.
- Compatible inference behavior changes increment the minor version.
- Packaging or operational fixes with equivalent predictions increment the patch version.
- A published version tag is immutable and cannot be overwritten with different contents.
- Rebuilding an existing reviewed release may produce a different image digest, but it cannot replace the original version tag; publish a new patch version when the artifact changes.

## Adding a model

During development, use disposable local tags and local BuildKit secrets. Before the release PR is merged:

1. publish or identify the final model artifact in its source repository;
2. record its immutable revision, checkpoint path, and SHA-256;
3. add complete provenance and the initial semantic version to the manifest;
4. add its unique approved Docker Hub repository to `.github/model-image-repositories.json`;
5. make the official Dockerfile consume all required `PACS_AI_*` arguments;
6. make the downloader pin and verify the supplied artifact;
7. measure resources and run startup and inference tests;
8. merge the reviewed code, then manually approve the official release.

Publication adds the immutable artifact to the version catalog but does not replace a running PACS-AI model. Initial registration remains a separate controlled operation. For an existing registration, an owner or administrator selects any available catalog version in Workspace Settings. PACS-AI validates and activates that exact artifact transactionally; failed activation automatically restores the previous deployment, and selecting an older available version performs a deliberate rollback.
