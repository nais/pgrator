---
status: proposed
---

# Copy standalone Postgres backups to tenant-managed targets

[ADR 0008](0008-standalone-postgres-backups.md) introduced `PostgresBackup` to
store self-contained physical backups in a per-team disaster-recovery (DR)
bucket inside the team's Google Cloud project.

Some tenants have regulatory or preparedness requirements for selected
applications to regularly store a copy of their database data outside Google
Cloud—for example in Norway on-premises, synced from a central tenant-managed
bucket by an `rsync`-like job. Other tenants have no such requirement.

We solve this generically on top of `PostgresBackup` rather than coupling to
point-in-time recovery (`spec.pitr`), Barman's nightly `ScheduledBackup`, or
tenant-specific infrastructure:

1. Tenant administrators register zero or more cluster-scoped
   `PostgresBackupTarget` resources per environment via Nais Console (`/admin`),
   stored in the Kubernetes cluster by `nais-api`.
2. Individual `PostgresBackup` resources—and future periodic backup schedules on
   `Postgres`—opt into copying the backup to one or more named targets in
   addition to the team's DR bucket.

This supersedes the unimplemented "Export via API" sketch in ADR 0008 §4.

## 1. Resource Model (`nais.io/v1`)

### `PostgresBackupTarget` (cluster-scoped)
A `PostgresBackupTarget` defines one tenant-managed destination bucket in a
cluster environment. Because it is cluster-scoped, namespaces and team deploy
identities cannot create or modify it; `nais-api` manages it exclusively for
global tenant administrators, and both `pgrator` and `nais-api` read the same
in-cluster source of truth.

- **`metadata.name`:** DNS-label identifier referenced by backups (for example
  `onprem`).
- **`spec`:**
  - `displayName`: human-readable label shown in Console and CLI.
  - `description` (optional): explains the target's purpose and retention policy
    to application teams.
  - `gcs` (extensible destination union so `s3` or other object stores can be
    added later without changing `PostgresBackup`):
    - `bucket`: GCS bucket name owned and operated by the tenant in its own GCP
      project.
    - `writerServiceAccount`: Google Service Account email in the tenant's GCP
      project with write access to `bucket`.
- **`status`:**
  - `workloadIdentityMember`: exact GKE Workload Identity principal
    (`serviceAccount:<cluster-project>.svc.id.goog[nais-system/pg-backup-target-<name>]`)
    that the tenant must grant `roles/iam.workloadIdentityUser` on
    `writerServiceAccount`.
  - `conditions` (`Ready`): whether the worker `ServiceAccount` is provisioned
    and the destination bucket is reachable, surfaced in Console `/admin`.

When a cluster has no `PostgresBackupTarget` resources, `nais-api` returns an
empty target list for that environment and Console and CLI omit target selection
entirely.

### `PostgresBackup`
`PostgresBackup` always copies to the team's own DR bucket so every backup
remains restorable in Nais until it expires. Additional targets extend this
flow:

- **`spec.targets` (`[]string`, optional, immutable):** unique list of
  `PostgresBackupTarget` names in the same environment.
- **Independent DR-copy readiness and retention:** as soon as the primary copy
  to the team's DR bucket is verified, `pgrator` records `status.location`,
  `status.sizeBytes`, `status.completedAt`, `status.expiresAt`, and a
  `DRCopyReady` condition—without waiting for `spec.targets`. Both retention
  expiry (`status.expiresAt`) and in-cluster restore eligibility
  (`validateBackupRecoverySource`, as well as restorability in `nais-api`,
  Console, and CLI) depend on `DRCopyReady` rather than aggregate
  `status.phase`, so a failed external target neither leaves unexpiring objects
  in the team's DR bucket nor blocks restoring a verified DR archive in Nais.
- **`status.targets` (`[]PostgresBackupTargetStatus`, optional):** per-target
  `name`, `phase` (`Pending` → `Copying` → `Completed` / `Failed`),
  `bucketName`, `prefix` (`<env>/<team>/<postgres>/<backup-name>-<uid>`),
  `completedAt`, and `errorMessage`.
- **Overall `status.phase`:** transitions to `Completed` **only** when both the
  team DR bucket copy and every requested target in `spec.targets` have
  completed and verified. If the team DR copy or any requested target fails,
  `status.phase` transitions to `Failed` so missing off-site copies cannot pass
  unnoticed.

### Periodic Scheduling on `Postgres`
When periodic standalone backups (`daily`, `weekly`, `monthly`, and
`retentionDays`) are added on `Postgres` (per ADR 0008), the schedule also
accepts `targets: []string` and propagates them to each generated
`PostgresBackup`. Applications that require a daily off-site copy without
accumulating long retention in their team DR bucket can combine a short
`retentionDays` (for example 3 days) with `targets: ["onprem"]`.

## 2. Execution, Isolation, and Lifecycle

1. **Inverted IAM direction (zero team access to central bucket):**
   Config Connector in a team namespace can only manage IAM inside that team's
   GCP project, and granting team worker service accounts write access to a
   shared central bucket would risk cross-team reads, overwrites, or deletions.
   Instead:
   - `PostgresBackupTargetReconciler` reconciles a dedicated Kubernetes
     `ServiceAccount` (`pg-backup-target-<name>`) and strict egress policy
     (`metadata.google.internal`, `private.googleapis.com`,
     `storage.googleapis.com`) in `nais-system`, bound via Workload Identity to
     the target's `writerServiceAccount`.
   - Once the primary copy to the team's DR bucket succeeds, `pgrator` ensures
     a shared `IAMPolicyMember` per `(drBucket, writerServiceAccount)` in the
     **team namespace** granting `writerServiceAccount`
     `roles/storage.objectViewer` on the team's DR bucket, with one synchronizer
     owner claim per active `PostgresBackup` copy (matching
     `sourceBucketPolicyAction`). Concurrent target copies from the same team to
     the same writer share that single cloud IAM binding; each backup releases
     its claim when its copy finishes (or fails), and `pgrator` deletes the
     `IAMPolicyMember` only after the last active copy releases it.
   - `pgrator` runs a target copy `Job` in `nais-system` under
     `pg-backup-target-<name>`. The worker copies `<backup-name>/...` from the
     team's DR bucket to a UID-qualified, write-once prefix
     `<target-bucket>/<env>/<team>/<postgres>/<backup-name>-<uid>/...`, verifies
     object sizes and SHA-256 digests, and writes `nais-backup.json` **last**.
     Including `<uid>` prevents a deleted or expired `PostgresBackup` whose name
     is later reused from colliding with a still-retained prefix in the target
     bucket or exposing an earlier `nais-backup.json` mid-upload. Once
     `nais-backup.json` is written, the prefix is immutable: worker retries
     verify the published manifest and objects instead of overwriting them.

   No pod or service account in any team namespace ever holds credentials for
   the central bucket, and `writerServiceAccount` only receives temporary read
   access to a team's DR bucket while at least one `PostgresBackup` in that team
   is actively copying to the target.

2. **Completion marker for downstream sync (`rsync`):**
   Because
   `<env>/<team>/<postgres>/<backup-name>-<uid>/nais-backup.json` is written
   only after all base and WAL objects in that immutable UID-qualified prefix
   have been uploaded and verified, a tenant's downstream sync job to
   on-premises can treat `nais-backup.json` as an atomic completion marker and
   validate SHA-256 digests after transfer.

3. **Transit lifecycle and deletion:**
   `PostgresBackup.spec.retentionDays` and `nais postgres backup delete` remove
   objects **only** from the team's DR bucket. Central target buckets act as
   tenant-operated transit/outbox buckets governed by the tenant's own bucket
   lifecycle rules (for example a 7- to 14-day object TTL) and off-site archive
   retention. `pgrator` never deletes objects from `PostgresBackupTarget`
   buckets, preventing accidental or malicious deletion in GCP from wiping
   in-transit off-site copies. Deleting a `PostgresBackupTarget` waits until no
   active target copy jobs reference it.

## 3. User Interfaces and Off-Platform Restore

- **Console `/admin` and API:** Global tenant administrators can list, create,
  update, and delete `PostgresBackupTarget` resources per environment, view
  readiness conditions, and copy the exact Workload Identity binding required on
  `writerServiceAccount`.
- **Team workflows (API, Console, CLI):** `TeamEnvironment` exposes the
  environment's available targets (`name`, `displayName`, `description`, and
  readiness) to authenticated team members. `createPostgresBackup` and
  `nais postgres backup create --target` accept target names, and backup views
  show per-target copy status.
- **Off-platform restore:** User documentation covers how a tenant verifies a
  synced backup directory against `nais-backup.json` and restores `base/` and
  `wals/` into a standard PostgreSQL instance matching `majorVersion` and
  `extensions` without Nais or Google Cloud dependencies.

## Considered Options

- **Download/stream backups through `nais-api` (ADR 0008 §4).**
  Rejected: streaming multi-GiB physical backups through HTTP API pods is
  fragile for automated periodic replication and pushes heavy bandwidth through
  the control-plane API tier instead of direct object-storage transfers.
- **Copy directly from PITR / nightly CNPG `ScheduledBackup` archives.**
  Rejected: couples off-site replication to internal PITR mechanics instead of
  the explicit `PostgresBackup` contract and status model.
- **Push to the central bucket from the team namespace worker `Job`.**
  Rejected: team Config Connector cannot grant IAM in a central tenant project,
  and giving every team's GSA write access to a shared bucket weakens isolation
  between teams.
- **Rely on cluster Velero backups.**
  Rejected: GKE CSI volume snapshots remain proprietary GCP disk snapshots that
  cannot be synced off-cloud; Velero filesystem (Kopia) backups risk torn reads
  on live `PGDATA` without Barman WAL coordination and store mutable,
  deduplicated chunk repositories that are unsafe to `rsync` concurrently and
  require Velero/Kopia to restore. (Velero does, however, back up the
  cluster-scoped `PostgresBackupTarget` manifests automatically.)
- **Configure targets via Fasit / Helm values instead of Console `/admin`.**
  Rejected: central transit buckets and on-premises sync jobs belong to each
  tenant's own operations organization. Self-service in Console `/admin` avoids
  requiring Nais platform changes per tenant while still persisting
  `PostgresBackupTarget` as an in-cluster CRD for both Console/CLI and GitOps
  manifests.

## Consequences

- Tenants that need off-cloud or in-country copies can self-manage destination
  buckets in Console `/admin` without affecting other tenants.
- Off-site copies reuse the verified, self-describing `PostgresBackup` archive
  format (`base/`, `wals/`, and `nais-backup.json`).
- Delivery order:
  1. `PostgresBackupTarget` CRD, target reconciler, and `PostgresBackup`
     multi-target copy and status in `pgrator`.
  2. Admin CRUD and team target selection/status in `nais-api`, Console, and
     CLI.
  3. Documentation for tenant target setup and off-platform PostgreSQL restore.
  4. Periodic `PostgresBackup` scheduling on `Postgres` with `targets` support.
