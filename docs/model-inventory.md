# Model inventory and recovery baseline

Use this procedure separately for each installation. Keep snapshots, output,
access reviews and sign-off in restricted site storage. This document and the
examples are public. Never commit operator reports or paste them into CI logs.

The operator command reads one projected JSON object from stdin and writes
JSON to stdout. It has no live mode, credential input, network client, Docker
socket or mechanism for applying changes. The site boundary is the input file.
The operator must verify each source belongs to the selected site before
assembling it. A matching site alias cannot authenticate the source.

## Rehearse with synthetic evidence

From `api-pacs` in an approved test environment use

```sh
go run ./cmd/model-inventory -site site-a < module/inference/infrastructure/service/inventory/testdata/site.json
```

Compare the result with the [synthetic report](../api-pacs/module/inference/infrastructure/service/inventory/testdata/report.json).
The [input fixture](../api-pacs/module/inference/infrastructure/service/inventory/testdata/site.json)
uses invented IDs and an opaque example revision. The service package tests
exercise this same input and output. No site credentials are required.

For authorized operator use, build a reviewed binary and capture its exit code
directly. Restrict the destination directory to the operator, set umask 077
and use a fresh directory for every capture. Never redirect over an earlier report.

```sh
model-inventory -site "$SITE_ALIAS" < snapshot.json > report.json
```

| Binary exit | Meaning |
| --- | --- |
| 0 | Complete evidence for the supplied scope. Every row is verified or verified cold. |
| 1 | A report exists but evidence is incomplete, ambiguous or inconsistent. Review findings and unresolvedJobs. |
| 2 | Wrong site, invalid input, duplicate identity, unsupported schema or I/O failure. Discard any partial output. |

A report is a point-in-time comparison. It does not authorize deployment.
A verified result relies on independent operator verification of the signature,
manifest mapping, acknowledgement and fallback. The command does not validate
cryptographic signatures or reconstruct missing evidence. Never use an empty
or incomplete report as a basis for an automatic update.

## Capture one site

1. Record capture time, operator, approved scope, site alias, software revisions,
   database snapshot identifiers and local retention deadline privately. Use a
   restricted operator account. Use the same complete tenant scope for every
   projection. Preserve native opaque registration IDs. Reject mixed exports.
2. Save a version 1 snapshot from the existing authenticated read-only
   [deployment registry](active-model-deployments.md) as `registry`. It returns
   all tenants, so keep this private. Compare the source registrations against
   the registry, including unavailable entries. Do not start a cold container.
   If access is denied set the source to null. Never call the refresh POST.
3. Obtain the last successful study-service acknowledgement from existing
   operator evidence for this capture. Use its revision for
   `acknowledgedRevision`. Leave it empty if unknown or standalone. Never
   substitute the expected registry revision. Repeat the registry read after
   capture and discard inconsistent snapshots. A matching content hash alone
   cannot rule out intervening changes, so also check pending operations.
4. Assemble `evidence` from the independent approved registration and catalog
   records, one entry per (tenantId, registrationId). Match the artifact by
   stable model ID and release evidence, never by display name or floating tag.
   Verify the release signature using the approved site trust policy. Follow
   its registry digest through the platform manifest to the configuration
   digest for `expected.localImageId`. Keep the original registry digest in
   `expected.imageDigest`. Where signing is not yet available leave
   `signatureVerified` false. Do not download layers or weights.
5. Capture the immutable container ID, local image ID and state from an existing
   read-only inspection export. With an authorized operator's inspection tool,
   project only these three fields. For example, use the following format on
   the approved host, never in CI. Do not grant an agent daemon access.

   ```sh
   docker container inspect --format '{"containerId":{{json .Id}},"localImageId":{{json .Image}},"state":{{json .State.Status}}}' "$CONTAINER_ID"
   ```

   Set `docker.state` to `missing` only on confirmed absence. Use `denied` or
   `unknown` for incomplete reads, with empty IDs. Do not export environment,
   mounts, raw labels, credentials or unfiltered inspect responses. Mark known
   modifications with `localOverlay`. An image mismatch alone does not prove
   the reason for a change.
6. Check the site rollback record (migration 23 where present), approved
   catalog evidence, immutable predecessor identity and stopped timestamp,
   successor linkage, compatible configuration, required weights and pins.
   Set `fallback` to `verified` only for a retained, independently verified
   recovery candidate. Use `unavailable` for a confirmed gap and `unknown`
   otherwise. Do not start, stop, delete or retag anything.
7. For `database`, use the [read-only PostgreSQL projection](../api-pacs/cmd/model-inventory/routing.sql)
   on the authorized site snapshot with migration 22. It uses a consistent
   read-only transaction and returns counts without job IDs or study payloads.
   Example with an operator-configured read-only PostgreSQL connection

   ```sh
   psql -X -qAt -v ON_ERROR_STOP=1 -f cmd/model-inventory/routing.sql > database.json
   ```

   Discard failed or partial exports. Set `database` to null on denied reads,
   missing tables, timeout or unverified row-level visibility. Empty arrays
   assert a successful complete query. Reconcile row counts separately.
8. Assemble the envelope using the shape below. Keep inputs under 16 MiB.
   Archive the source projections and report together with their checksums
   and capture window. Do not join reports across sites by tenant ID alone.

## Schema v1

The [Go types](../api-pacs/module/inference/infrastructure/service/inventory/inventory.go)
define the JSON fields. Supply exactly one object. Use only allowlisted
technical identifiers, never free text. Unknown fields are rejected.

| Input | Contract |
| --- | --- |
| schemaVersion, siteId | Integer 1 and an operator alias matching the required site argument |
| registry | Unmodified registry v1 with revision and models, or null on failure |
| acknowledgedRevision | Lowercase 64-digit hex revision or empty string |
| evidence[] | tenantId, registrationId, expected, signatureVerified, localOverlay, docker, fallback |
| expected | modelName, modelVersion, catalogVersionId, imageDigest, localImageId, containerId |
| docker | containerId, localImageId, state |
| database.jobs[] | tenantId, modelId, modelName, modelVersion, containerId, RUNNING or STOPPED status, positive count |
| database.pauses[] | tenantId, registrationId, original running and stopped counts from the saved pause snapshot |

Opaque IDs, model names and versions accept letters, numbers, dot, underscore
and hyphen (1–160 ASCII characters). Container IDs must be full lowercase
64-digit hex. Digests use lowercase sha256 with 64 hex digits. Leave unknown
identity values empty. A missing source must never be replaced with invented
values. Legacy identifiers outside this contract require operator review.

The report gives site and acknowledgement revisions, completeness, unresolved
job count and ordered model rows. Each row includes the supplied evidence,
observed registry identity, grouped job routes, original running/stopped counts
and findings. Saved pause counts take precedence over the temporarily stopped
jobs. Zero counts when a source is unknown mean no evidence. Unowned counts
remain in unresolvedJobs. No route is guessed for conflicting ownership.

| Finding | Operator response |
| --- | --- |
| verified, cold | Identity matches. Cold covers exited or created containers. This says nothing about GPU admission or prediction quality. |
| missing, unknown | Check source availability and ownership. Preserve the registration and exclude it from unattended changes. |
| local_overlay, image_mismatch | Preserve the working image, inspect approved patch history privately and reproduce required fixes in a reviewed patch release. Verify compatible lifecycle controls before migration. |
| route_mismatch, ambiguous_job_owner | Compare authoritative registration, job owner and pin records. Resolve separately before approving a switch. |
| pending_recovery | Preserve the pause record and check the operation and lock using the recovery procedure. Never replay Docker actions from this report. |
| unacknowledged, fallback_unavailable | Obtain independent acknowledgement or establish a verified compatible fallback before activation. |

## Private operator sign-off

Record each item as verified, gap or unknown, with owner, date and a reference
to restricted evidence. Never record credential values.

- [ ] Confirm Firebase project and database boundaries, registration versus
      catalog readers, PostgreSQL roles, tenant filters and secret rotation owners.
- [ ] Verify runtime inspection capabilities, lifecycle control support and
      authentication presence without reading control tokens. Review GPU model,
      available memory, disk headroom and concurrent candidate capacity.
- [ ] Confirm site connectivity to the approved registry or mirror, availability
      of a verified fallback and study-service configuration and adapter support.
- [ ] Compare model and job counts to authoritative sources. Review pending
      operations, locks, ambiguous links, local patches and pending pauses.
- [ ] Confirm encrypted backups, retention, access policy, tested restore point,
      allowed outage, recovery objectives and cleanup exclusions for pinned images.

## Isolated restore exercise — separate operator authorization required

1. Use an approved recovery environment with outbound dispatch, schedulers,
   cleanup and connections to live sites disabled. Never import patient
   information into GitHub Actions. Use approved sanitized recovery data.
2. Verify backup integrity and restore the matched Firestore and PostgreSQL
   snapshots into empty isolated stores. Record revisions and migration levels.
   Compare stable registration IDs, job ID sets, candidate and processing-run
   counts, status totals and result history against the source manifest.
3. Check paused operations, locks, saved pre-pause states and outstanding
   processing. Confirm the retained fallback's identity and compatibility.
   Do not resume ambiguous jobs or edit recovery journals by hand.
4. Reconcile isolated runtime IDs against the approved mapping. Confirm the
   local study-service sees the exact intended identity. Only under separate
   test authorization validate a synthetic next study and rollback, with
   unchanged history, no duplicates and originally stopped jobs still stopped.
5. Record evidence, unresolved exceptions, elapsed recovery time and site
   owner decision privately. Retire the isolated copy under local retention
   policy. Keep live inventory and restore sign-off pending until performed.
