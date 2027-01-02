# AGENTS.md — pacs-ai-backend

Guidance for AI coding agents (Claude Code, Codex, Cursor, etc.) working in this repo.

## Repo shape
- `api-pacs/` — Go backend (DICOM ingestion, model orchestration, REST).
- `inference-models/<ModelName>/` — self-contained FastAPI inference containers, one per model.

## Adding / porting / debugging an inference model
Follow **`inference-models/README.md`** (human guide) and the machine-readable skill at
**`.claude/skills/pacs-ai-model-mapping/SKILL.md`** (Claude Code auto-loads it; other agents should
read it directly). It documents the full model→PACS-AI mapping. The essentials:

1. **Author these model-specific files** (do not leave a copied template unchanged):
   - `models/config.json` — architecture + checkpoint + `dataset_mean/std` + `num_videos`
   - `models/class_mapping.json` — heads → `head_dim`/`task`/`threshold`/`min`/`max`
   - `data/model_info.json` — UI/ingestion contract (`dicomUploadMin`/`Max`, metadata, output modes)
   - `logic.py` — head post-process, HTML/JSON reports, SeriesTime sort, padding mask, optional metadata filters
   - `download_model.py` — hard-coded HuggingFace `repo_id` for this model
   Copy `main.py`, shared `utils/` helpers, and architecture `models/*.py` from an existing CLIP model as the starting point.
2. **Padding-mask contract (critical, PR #242):** CLIP models pad each study to `num_videos` with ZERO
   videos. `VideoMILWrapper.forward` MUST receive a real-video boolean `video_mask` and exclude padded
   slots, or the constant zero-embedding collapses attention/CLS pooling. Padding-invariance test: holding
   the real video fixed and changing the padding content must move the logit by exactly 0.0.
3. **`data/model_info.json → supportedAdditionalMetadata`** drives the PACS-AI **Step-2 variables page**:
   a non-empty list (e.g. `["main_structure","status"]`) asks the user to tag each DICOM; `[]` = no page.
   After changing it you MUST **rebuild + redeploy** the model image — a live container built before the
   change keeps the old behaviour (this is why DeepRV-CLIP still showed the page after PR #242 while
   CathEF-CLIP did not).
4. **Weights** live in a **gated** HF repo (e.g. `heartwise/CathEF_CLIP`), downloaded at build via an
   `hf_token` Docker secret. Set the correct `repo_id` in `download_model.py`. Gated repos 401 anonymously
   and won't appear in HF org listings.
5. **Per-model normalization** (`dataset_mean`/`dataset_std`) and `num_videos` must match training; do not
   copy another model's values.
6. **Upload bounds:** existing CLIP models use `dicomUploadMin: 1` and `dicomUploadMax: num_videos`
   (short studies are zero-padded). Do not set min = `num_videos` unless the model truly requires exactly N videos.
7. **Registered `outputMode`** (JSON/HTML/…) is chosen when the model is added in api-pacs / via
   `scripts/deploy-model.sh` (`DEFAULT_OUTPUT_MODE`). It is separate from `supportedOutputModes` in
   `model_info.json`. Redeploying an existing model keeps its prior `outputMode`.
8. **Provenance is optional only for legacy images:** when `data/model_info.json` contains `provenance`,
   it must be complete and immutable: repository IDs, pinned 40-character revisions, a normalized relative
   checkpoint path, and its lowercase SHA-256. Never add placeholders or partial provenance. See
   `docs/model-provenance-contract.md`.
9. **Official images are released after merge:** use `scripts/release-model.py` or the protected
   `Publish inference model image` workflow. It requires a clean commit reachable from `master`, builds only
   the semantic-version tag by default, verifies labels and live model-info, and records the registry digest.
   `Dockerfile.local` and local tags are development-only. See `docs/model-image-release.md`.
10. **Every listed version is published:** the version of each current model on `master` must be on Docker Hub. Merging a
   version bump asks for the publication (`publish-listed-models.yml`); a `model-release` reviewer approves it. A release
   is not finished until `python3 scripts/unpublished_models.py` no longer lists the model.

## Verify a prediction locally
Reproduce a deployed number with the recipe in the skill: `snapshot_download` the gated checkpoint, rebuild
`VideoEncoder`+`MultiInstanceLinearProbing`+`VideoMILWrapper` (expect 0 missing/0 unexpected keys), select
the **first `dicomUploadMax` videos by SeriesTime inside `logic.py`** (the Go backend sorts by UID suffix,
not SeriesTime). If the request includes `additionalMetadata`, apply the same metadata filter `logic.py`
uses before truncating. Preprocess and mask exactly as `logic.py` does. A ~0.01 residual is the
DICOM-vs-mp4 decode path; a large gap means wrong video selection or wrong mean/std.

## Conventions
- Don't commit model weights (they download from HF at build). Keep `hf_token.txt` gitignored.
- Match an existing CLIP model's file layout exactly; the backend relies on it.
- Use `scripts/release-model.py` for provenance-aware build/publish operations and
  `scripts/deploy-model.sh --register-only` only for a separately controlled registration. Default branch
  for this repo is `master`.

## Verifying an inference model
Use **`.claude/skills/pacs-ai-model-verification/SKILL.md`** when reviewing a new or updated model,
checking release readiness, or verifying an immutable published image. The skill routes deterministic
checks through `scripts/verify-model.py`; verification does not authorize publication or deployment.
Before shipping an image go through "Before you ship a model image" in
[inference-models/README.md](inference-models/README.md#before-you-ship-a-model-image); to install it on a site, follow
[docs/deploying-on-a-site.md](docs/deploying-on-a-site.md).

## api-pacs SQL and deploy rules (learned 2026-11-14)

- **No `::` casts in named queries.** `PostgresSQLDBHandler.Query/QueryRow/Exec` take `:name` parameters
  and sqlx turns `::` into `:`, so `col::text` reaches Postgres as `col:text` and fails with
  `syntax error at or near ":"`. Use `CAST(col AS text)`. `sqlmock` does not parse SQL, so unit tests
  pass with the bug; compile the fragment with `sqlx.Named` in a test (see
  `TestViewerRunExclusionSurvivesNamedQueryCompilation`).
- **A deploy is not verified by reruns of old studies.** After deploying api-pacs, confirm that a study
  retrieved today gets an `AUTO` row in `ingestion_processing_runs` and that `docker logs api-pacs` has no
  `cannot create automatic processing plan` or `DATABASE_ERROR`, then check the Studies page and the
  viewer in a browser.
- **MHI api-pacs images are overlays.** The image built from `api-pacs/Dockerfile` alone lacks the
  site config (`/app/build/configs/firebase/...`) and crash-loops. Build the binary, then layer it on the
  running image (`FROM <live image>` + `COPY api-pacs /usr/local/bin/api-pacs`).

## Release candidates

When preparing a release candidate, rebuilding after a fix, verifying staging evidence,
or proposing production promotion, read [docs/agents/release.md](docs/agents/release.md).

<!-- heartwise-agent-rules:start. Managed block: the source of truth is Notion (HeartWise Repository Rules, HeartWise AI Skills). Update it there and here together. -->
## HeartWise lab rules and skills

These rules apply to people and AI agents (Claude Code, Codex, Cursor…) working in this repository.

- **Rules**: Notion [HeartWise Repository Rules (people and AI agents)](https://app.notion.com/p/4180855e87b6819e95bbe3ac8acd27c2).
  - Work on a branch (`feat/<initials>-<short-description>`) and open a draft PR.
  - Never fork, copy into a new repo, create a repo or push to a personal account without Robert's explicit OK.
  - Never push to the default branch. Keep PRs single-scope.
- **Skills**: the source of truth is the Notion database [HeartWise AI Skills](https://app.notion.com/p/3ca0855e87b680288aa5c479685160e4). The Git mirror is [HeartWise-AI/heartwise-skills](https://github.com/HeartWise-AI/heartwise-skills) (`./install.sh` copies the skills into `~/.claude/skills`). With the Notion connector, list them with `notion-get-enabled-skills` and load one with `notion-download-skill`. Load the matching skill before acting:

| Task | Skill |
| --- | --- |
| Creating or changing a dataset, a label or target file, a cohort or a split (versioned NAS file + Notion **Original Datasets** entry) | `heartwise-dataset-update` |
| Cloning, branching or starting work; any request to fork or create a repo | `heartwise-repo-setup` |
| Before opening or merging a PR in an inference repo (DeepECG_Docker, DeepECG-PNG, DeepCORO_CLIP…) | `heartwise-merge-gate` |
| Releasing a trained model (NAS, Hugging Face, Notion Models DB, PACS-AI) | `model-publishing`, `pacs-ai-model-deployment` |
| Reviewing a PACS-AI model PR or image | `pacs-ai-model-verification` |
| Multi-run model improvement, overnight experiments | `auto-research` |
| Debugging, QA, PR lifecycle, CI | `software-quality-lifecycle`, `diagnosing-bugs`, `tdd` |
| PHI, security, vendor or compliance work | `security-and-compliance-operations` |
| Protocols, manuscripts, grants, reviewer responses | `protocol-writing`, `manuscript-writing-tripod`, `cihr-grant-writing`, `respond-to-reviewers`, `no-ai-slop` |

- **Datasets**:
  - Never overwrite a dataset file: write a new versioned file next to it, and update its Notion Original Datasets entry (`heartwise-dataset-update`).
  - Datasets live in `/media/data1/datasets/<group>/<NAME>/` with a README; models in `/media/data1/models/<family>/`. Check for an existing copy before making one.
- **Never put PHI, patient identifiers, credentials or tokens** in git, Notion, Slack or agent memory.
- **Long or multi-session work** keeps a `HANDOFF.md` mirrored to a Notion page under the project home.
- Give times in Eastern time (America/Toronto).
<!-- heartwise-agent-rules:end -->
