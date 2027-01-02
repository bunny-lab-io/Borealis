# Database Reference

Describe the Borealis PostgreSQL schema, table ownership, runtime interactions, and legacy migration structures so operators and Codex agents can troubleshoot and change schema safely.

## Scope
- Primary runtime database: PostgreSQL (set via `BOREALIS_DATABASE_URL`). Linux Engine K3s deployments use the ClusterIP `postgres-db.borealis.svc:5432` after Stage 9 cutover.
- Assembly catalog tables live in PostgreSQL `assemblies.*`.
- K3s migration Stage 9 moved PostgreSQL into a single-replica `postgres-db` StatefulSet with one Longhorn-backed PVC. The earlier shadow import path remains documented only for pre-cutover validation.

## Quick Relationship Map
```text
sites (id) --------------------< device_sites (site_id)
  |                                 |
  |                                 +---- device hostname mapping (logical to devices.hostname)
  |
  +------------------------< device_approvals (site_id, soft relation)
  |
  +------------------------< credentials (site_id, ON DELETE SET NULL)
  |
  +------------------------< site_agent_install_links (site_id, ON DELETE CASCADE)

devices (guid) ----------------< refresh_tokens (guid)
devices (guid) ----------------< device_keys (guid)
devices (guid) ----------------< device_approvals (guid, optional)
devices.agent_id -------------< device_vpn_ip_leases (agent_id)
devices.agent_id -------------< device_vpn_key_leases (agent_id)
devices.agent_id -------------< device_vpn_sessions (agent_id)
agent enrollment fingerprint ---< enrollment_code_failures (logical identity)

scheduled_jobs (id) ----------< scheduled_job_runs (job_id)
scheduled_job_runs (id) ------< scheduled_job_run_activity (run_id)
scheduled_job_runs (id) ------< scheduled_job_run_targets (run_id)
activity_history (id) --------< scheduled_job_run_activity (activity_id, unique)
activity_history.metadata_json.patch_progress stores latest scheduled Windows patch install progress.
activity_history.metadata_json.agent_update stores durable Agent update operation and event timeline without separate schema table.

patch_policies (id) ----------< patch_policy_sites (policy_id)
patch_policies (id) ----------< patch_policy_targets (policy_id)
patch_policies (id) ----------< patch_policy_exclusions (policy_id)
patch_policies (id) ----------< patch_policy_rules (policy_id)
patch_policies (id) ----------< patch_policy_runs (policy_id, history)
patch_policies (id) ----------< patch_policy_device_state (effective_policy_id, transient)
patch_catalog_entries caches KB/update identity metadata for deferral fallback.

watchdogs (id) ---------------< watchdog_sites (watchdog_id)
watchdogs (id) ---------------< watchdog_targets (watchdog_id)
watchdogs (id) ---------------< watchdog_device_overrides (watchdog_id)
watchdogs (id) ---------------< watchdog_device_state (watchdog_id)
watchdogs (id) ---------------< watchdog_incidents (watchdog_id)

users (id/username) ----------< device_approvals.approved_by_user_id (soft relation)
users (id) -------------------< user_site_assignments (user_id)
sites (id) -------------------< user_site_assignments (site_id)
```

## Important PostgreSQL Behavior
- Borealis uses PostgreSQL as the live Engine database, so engine troubleshooting should focus on server-side constraints, indexes, sequences, and transaction boundaries.
- Current Engine PostgreSQL traffic uses the K3s `postgres-db` StatefulSet and Longhorn PVC. The old `Engine/Services/postgres-db/state` directory is preserved as retired host state and is not deleted during normal deploy.
- Cluster conversion migrates standalone StatefulSet into CloudNativePG once, validates imported state, cuts Service traffic over, and retains old PVC plus encrypted logical dump. Supported three-node clusters use one synchronous replica acknowledgement. Writes block when durability quorum disappears, preventing stale promotion. Public membership transactions allow `1 -> 3 -> 1` only; odd membership changes and durability policy beyond three nodes remain future roadmap work.
- Constraint enforcement, indexes, and transactions are handled server-side by PostgreSQL.
- Some Borealis relations remain intentionally soft in schema/API logic, so application code still performs explicit cleanup and validation for tables such as `device_sites` and approval mappings.
- Borealis now treats database connections as short-lived pooled resources. Request handlers and background services should fetch rows, release the connection, and then perform Python-side enrichment, JSON shaping, crypto, GitHub lookups, or target expansion outside the transaction boundary.
- Healthy pooled sessions often appear in `pg_stat_activity` as `state = idle`, `wait_event = ClientRead`, and a recent `ROLLBACK` statement. That pattern means the session is clean and ready to be reused.
- Unhealthy sessions usually appear as `state = idle in transaction` with an older `SELECT`, `UPDATE`, or `INSERT` still attached. That pattern means Borealis is holding a transaction open after the SQL work is already done.

## Connection Lifecycle Guidelines
### Healthy patterns
- Open the connection immediately before the SQL work starts.
- Execute the minimum required statements.
- Fetch the rows or commit the write.
- Close or return the connection to the pool immediately.
- Perform non-DB work after the connection has been released:
- JSON parsing and payload shaping.
- Device/filter/watchdog target expansion.
- Aegis encryption or decryption.
- GitHub or other network lookups.
- AG Grid summary aggregation and UI formatting.

### Unhealthy patterns
- Holding a connection open while calling `resolve_target_entries()`, `fetch_devices()`, or other target-resolution helpers.
- Holding a connection open while decrypting credentials or encrypting secret blobs.
- Holding a connection open while fetching repo hashes, waiting on Socket.IO, or calling other integrations.
- Returning large payloads after `cur.fetchall()` without first closing the connection.
- Reusing a write transaction for post-commit readback when the response can be assembled in a fresh short-lived read.

### Practical symptoms
- `QueuePool` timeout errors in `Engine/Services/api-backend/logs/error.log`.
- Operators seeing random `500` responses on otherwise unrelated routes such as `/api/auth/me`.
- Socket reconnect churn or delayed page refreshes when the Engine is under load.
- `pg_stat_activity` showing many `idle in transaction` rows older than a few seconds.
- Pages that should be read-only becoming slower as more operators are online.

### Operator CLI check for live PostgreSQL sessions
- Operators with root access on the Engine host can inspect Borealis PostgreSQL sessions directly through the K3s PostgreSQL pod during troubleshooting.
- Run this command from the Engine host shell:
```sh
sudo k3s kubectl -n borealis exec -i postgres-db-0 -- sh -lc \
  'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "select pid, state, wait_event, query_start, now()-query_start as age, left(query,200) as query from pg_stat_activity where datname='\''borealis'\'' order by query_start;"'
```
- Healthy pooled connections usually appear as `state = idle`, `wait_event = ClientRead`, and a recent `ROLLBACK` statement.
- Problematic sessions usually appear as `state = idle in transaction` with an older `SELECT`, `UPDATE`, or `INSERT` still attached.
- If Borealis feels slow, this command is the fastest way to distinguish normal pooled connections from sessions that are holding transactions open too long.

## Engine Tuning Profiles
- Container deployments auto-detect the Engine host sizing profile during every `Engine.sh --network-mode public|local deploy` and redeploy.
- Profile selection is based on detected CPU and RAM only.
- Storage is displayed in the CLI as deployment guidance, but it does not change the selected profile or the applied DB tuning.
- The launcher writes selected profile metadata, database pool values, PostgreSQL settings, and site-worker scheduled work-item slots into `Engine/Deploy/compose.env`.
- `Engine.sh` applies PostgreSQL tuning through the K3s `postgres-db` StatefulSet startup command, so operators do not run manual `ALTER SYSTEM` steps for normal profile tuning.
- The current auto-selected single-node profiles are:
  - `Homelab`
  - `Small Business`
  - `Enterprise Clustered`
- Supported profile topology and cluster inheritance are defined in [Cluster sizing](../../Engine/managing-engine-clusters.md#cluster-onboarding-profile-checks). Cluster preparation retains the source rank/reference memory and rejects explicit profile tuning that deployment would replace.
- Site-worker scheduled work-item slots are profile-managed and exposed as read-only in Server Info.

### Profile selection thresholds
- Borealis scores CPU and RAM separately, then uses the lower of the two ranks as the effective profile so an unbalanced host does not get over-tuned.
- Fresh hosts select Homelab below 8 vCPUs or 17.18 GB of visible RAM, and Enterprise Clustered at 16 or more vCPUs and 46.86 GB of visible RAM. All other hosts select Small Business.
- Only Enterprise Clustered can enable a new cluster. Each joining host must independently meet the hardware floor and fit the actual workload. [Deployment profiles](../../Engine/deploying-the-engine.md#engine-deployment-profiles)

### Shared values across all auto-configured profiles
- Engine DB connect timeout:
  - `BOREALIS_DB_CONNECT_TIMEOUT = 15`
- Engine idle-in-transaction safety timeout:
  - `BOREALIS_DB_IDLE_IN_TXN_TIMEOUT_MS = 60000`
- PostgreSQL autovacuum scale factors:
  - `autovacuum_vacuum_scale_factor = 0.02`
  - `autovacuum_analyze_scale_factor = 0.01`
- PostgreSQL WAL and planner defaults:
  - `wal_compression = on`
  - `checkpoint_timeout = 15min`
  - `checkpoint_completion_target = 0.9`
  - `random_page_cost = 1.1`

### `Homelab`
- Intended host shape:
  - fewer than `8` vCPU or less than 17.18 GB RAM
- Engine DB pool:
  - `BOREALIS_DB_POOL_SIZE = 10`
  - `BOREALIS_DB_MAX_OVERFLOW = 10`
  - effective pooled Engine connection burst capacity: `20`
- Site-worker scheduled work-item slots:
  - `BOREALIS_SITE_WORKER_SCHEDULED_CONCURRENCY = 5`
- PostgreSQL connection ceiling:
  - `max_connections = 80`
- PostgreSQL memory and cache:
  - `shared_buffers = max(1 GiB, min(25% of RAM, 4 GiB))`
  - `effective_cache_size = max(4 GiB, min(62.5% of RAM, 12 GiB))`
  - `work_mem = 4 MB`
  - `maintenance_work_mem = 256 MB`
- PostgreSQL worker and planner parallelism:
  - `max_worker_processes = 8`
  - `max_parallel_workers = 8`
  - `max_parallel_workers_per_gather = 2`
- PostgreSQL autovacuum:
  - `autovacuum_max_workers = 3`
  - `autovacuum_vacuum_cost_limit = 1000`
  - `autovacuum_naptime = 30s`
- PostgreSQL WAL / IO:
  - `max_wal_size = 4GB`
  - `min_wal_size = 512MB`
  - `effective_io_concurrency = 16`

### `Small Business`
- Intended host shape:
  - at least 8 vCPUs and 17.18 GB RAM, below the Enterprise Clustered threshold
- Engine DB pool:
  - `BOREALIS_DB_POOL_SIZE = 12`
  - `BOREALIS_DB_MAX_OVERFLOW = 16`
  - effective pooled Engine connection burst capacity: `28`
- Site-worker scheduled work-item slots:
  - `BOREALIS_SITE_WORKER_SCHEDULED_CONCURRENCY = 8`
- PostgreSQL connection ceiling:
  - `max_connections = 120`
- PostgreSQL memory and cache:
  - `shared_buffers = max(4 GiB, min(25% of RAM, 8 GiB))`
  - `effective_cache_size = max(8 GiB, min(62.5% of RAM, 16 GiB))`
  - `work_mem = 8 MB`
  - `maintenance_work_mem = 512 MB`
- PostgreSQL worker and planner parallelism:
  - `max_worker_processes = 8`
  - `max_parallel_workers = 8`
  - `max_parallel_workers_per_gather = 2`
- PostgreSQL autovacuum:
  - `autovacuum_max_workers = 4`
  - `autovacuum_vacuum_cost_limit = 1500`
  - `autovacuum_naptime = 20s`
- PostgreSQL WAL / IO:
  - `max_wal_size = 6GB`
  - `min_wal_size = 1GB`
  - `effective_io_concurrency = 32`

### `Enterprise Clustered`
- Intended host shape:
  - at least 16 vCPUs and 46.86 GB guest-visible RAM per host
- Engine DB pool:
  - `BOREALIS_DB_POOL_SIZE = 20`
  - `BOREALIS_DB_MAX_OVERFLOW = 20`
  - effective pooled Engine connection burst capacity: `40`
- Site-worker scheduled work-item slots:
  - `BOREALIS_SITE_WORKER_SCHEDULED_CONCURRENCY = 12`
- PostgreSQL connection ceiling:
  - `max_connections = 150`
- PostgreSQL memory and cache:
  - `shared_buffers = 8192 MB (PostgreSQL units)`
  - `effective_cache_size = 20480 MB (PostgreSQL units)`
  - `work_mem = 8 MB`
  - `maintenance_work_mem = 512 MB`
- PostgreSQL worker and planner parallelism:
  - `max_worker_processes = 12`
  - `max_parallel_workers = 12`
  - `max_parallel_workers_per_gather = 4`
- PostgreSQL autovacuum:
  - `autovacuum_max_workers = 5`
  - `autovacuum_vacuum_cost_limit = 2000`
  - `autovacuum_naptime = 15s`
- PostgreSQL WAL / IO:
  - `max_wal_size = 8GB`
  - `min_wal_size = 1GB`
  - `effective_io_concurrency = 64`

Fresh Enterprise Clustered installations use a fixed database tuning reference of 32768 MiB, giving a PostgreSQL container limit of 12.88 GB. A larger VM retains this tuning and provides additional capacity for workload overlap. Existing clusters retain their saved rank and reference when redeployed.

### Maintenance rule
- If you change the profile thresholds or any profile-tuned values in `Engine.sh` or container PostgreSQL configuration, update this section in `Docs/Reference/Data and Schema/db-reference.md` in the same change so the operator and Codex guidance stays accurate.

## Container PostgreSQL Operations
- Runtime state: Longhorn PVC `postgres-data-postgres-db-0` mounted by K3s `postgres-db-0`.
- Compose environment: `Engine/Deploy/compose.env`.
- Default database URL shape: `postgresql://borealis:<generated-password>@postgres-db.borealis.svc:5432/borealis`.
- Engine deploy starts or verifies the K3s `postgres-db` StatefulSet and runs schema setup as a K3s Job before API and scheduler workloads reconcile. Schema setup covers both `engine.*` runtime tables and `assemblies.*` catalog tables, so operators do not need a separate first-run schema command.
- Stage 9 shadow import validation used `Engine.sh --network-mode public|local --service postgres-db shadow-import prod` to run `pg_dump` from live Compose PostgreSQL and `pg_restore` into K3s shadow PostgreSQL before traffic moved. The command now refuses to run once K3s PostgreSQL owns traffic.
- API shadow DB validation used `Engine.sh --network-mode public|local --service api-backend shadow-db-validate prod` before the API/PostgreSQL cutover. It refreshed K3s shadow data, ran a disposable K3s API backend Job with `BOREALIS_DATABASE_URL` pointed at `postgres-db.borealis.svc:5432`, and verified Go API bootstrap state against imported K3s data.
- `Engine.sh deploy` does not delete the K3s PostgreSQL StatefulSet or PVC during normal reconciliation. PVC cleanup is intentionally manual.
- `Data/Engine/Containers/sterilize-systemd-runtime.sh` attempts a logical dump of the legacy `borealis` database before disabling host PostgreSQL and renaming `Engine/` to `Engine.old/`.
- Preserved dumps land under the legacy runtime after rename, usually `Engine.old/Deploy/legacy-postgres-borealis-<timestamp>.sql`.
- Import after first K3s Engine deployment with `./Data/Engine/Containers/import-legacy-postgres-dump.sh Engine.old/Deploy/<dump>.sql`. The helper streams the dump into the K3s `postgres-db-0` pod.
- Do not run host PostgreSQL on `127.0.0.1:5432` for Borealis after migration; Borealis runtime traffic uses the K3s ClusterIP.

### Preferred remediation pattern
```python
conn = db_conn_factory()
try:
    cur = conn.cursor()
    cur.execute("SELECT ...")
    rows = cur.fetchall()
finally:
    conn.close()

# Safe to do slower work now.
payload = [shape_row(row) for row in rows]
payload = enrich_payload(payload)
return payload
```

### Patterns to avoid
```python
conn = db_conn_factory()
try:
    cur = conn.cursor()
    cur.execute("SELECT ...")
    rows = cur.fetchall()
    payload = enrich_payload(rows)  # bad: could do crypto/network/target expansion here
    return payload
finally:
    conn.close()
```

??? example "Detailed Codex Breakdown"

    - Preparation confirmation version2 records the explicitly selected original cluster/member/Node UID in existing operation JSON. Node UID comes from inspected cohort, never caller input. Confirmation digest binds selection into authorization; exact request replay rejects source changes. Claims reconstruct selection, worker/custody authority requires it, and completed preparation carries it into joined recovery without member-order fallback. Existing SQL payload equality and controller/cluster/operation/Aegis/credential/target/source lock order remain unchanged; parsing and hashing run after connections return. No schema migration is introduced. Version1/missing-source confirmation cannot authorize this path; fresh inspection/confirmation is required.

    - Existing-member mutation uses separate `recover_existing_identity` parent/target phase, never an inspection or clean-host lease. Controller reservation takes its lease row exclusively before existing ordered authority locks, compares the exact completed inspection/custody receipt and fresh full snapshot, then commits phase only. Worker claims/renewals bind original sealed credential, inspection receipt, controller and maintenance/member identities. Uncertain failure retains holder/expiry; successful settlement clears expiry but retains ownership evidence for exact acknowledgement retry. Terminal controller completion frees active operation while preserving operator drain. Every blocking event write precedes final clock check. Native proof, material reads and SSH remain outside SQL connections; no migration or new table is introduced.

    - Existing-member identity inspection reuses onboarding target/credential rows without schema changes, but retains distinct `ssh_identity_recovery` parent and `inspect_existing_identity` worker contract. Claims lock controller, cluster, operation, completed maintenance, sorted members, Aegis, credential and target; only target lease changes. Parsing, canonical hashing, decryption and native/SSH proof occur outside transactions. A fresh complete snapshot is compared under locks. Expired read-only claims may advance generation; exact inspection settlement records bounded public session/custody evidence and one event, leaves target drained and parent waiting, and grants no mutation authority. Event-lock waits must not outlive lease expiry. Canonical flow and cancellation limits live in [existing-member recovery](../../Engine/managing-engine-clusters.md#existing-member-identity-recovery-reservation).

    ### Cluster control tables

    Controller startup completes assembly, Agent install-link, and cluster schema bootstrap through an ordinary pool using the existing bootstrap deadline. It then closes that pool and retains initialized schema state while switching to the bounded control pool. The five-second ownership transaction limit applies only after bootstrap; a contended DDL lock must not inherit that limit. `TestPostgresControlBootstrapOutlivesOwnershipTransactionBudget` holds a real assembly-table lock beyond five seconds, proves startup succeeds after release, verifies the returned control pool remains bounded, and checks the ordinary bootstrap connection closes.

    - `engine.cluster_state` stores singleton topology, VIPs, baseline release/SHA, HMR state, and active operation.
    - `engine.cluster_nodes` stores membership/application state, management identity, Engine release, role/K3s-version state, drain reason, and probe health.
    - `engine.cluster_invitations` and `engine.cluster_admissions` store bounded one-use invite metadata and paired approvals. Admission polling joins exact admission, invitation, cluster, node name and bearer hash before selecting recent admission-scoped events. Repeated accepted join requests reuse original admission only when target identity matches, including after approval starts an operation. Initial pending access expires after 15 minutes; approved target resumption is bounded to 24 hours from invitation creation. Admin renewal changes only invitation binding, preserving original target and operation while revoking old bearer access. Pending cancellation/expiry releases capacity only without approval, operation or retained-member evidence; uncertain records become `Recovery Required`. Controller reconciliation holds current lease and cluster-state locks; membership retry preserves the cohort.
    - `engine.cluster_operations` plus `engine.cluster_operation_events` store restart-safe Engine update, K3s update, HMR, membership, and maintenance state machines plus ordered events.
    - `engine.cluster_onboarding_targets` records S01 operation/cluster/target identity, ordinal, approved management address/SSH port/wire key, preparation state and step, operation attempt, separate credential availability, and holder/generation/expiry for target workers. Per-operation address and fingerprint uniqueness rejects duplicate or cloned SSH targets; a partial unique address index retains uncertain targets until explicit terminal cleanup. Claim/renew/load require the sole active cluster operation, a matching target step and unexpired database-clock lease. Claims capture current controller holder plus operation attempt/step; renew/load reject controller lease loss/replacement or changed operation/attempt/step. Each new target holder advances generation. SSH workers supplement the existing membership controller; they do not own membership independently.
    - Controller lease holder is an opaque existing identity, normally hostname plus UUID or configured `BOREALIS_CLUSTER_CONTROLLER_ID`. Cohort reads must compare its exact full nonempty value. Only target-worker holder IDs use the S01 UUID contract; no schema or controller identity migration accompanies this distinction.
    - S01 worker transactions acquire shared rows in controller-lease, cluster-state, operation, Aegis-state, credential order before target access. Authority predicates are evaluated again in the following SQL statement after all locks are held. Keep parent transitions in compatible order and do not retain these locks across crypto/network calls. Target claims currently accept only the explicit inspection parent/target phase; future mutating phases require their own fixed dispatcher contract.
    - The SSH inspection queue takes a source snapshot before Aegis encryption, validates the sealed complete cohort outside the transaction, then locks cluster state and compares the snapshot again before inserting operation/targets/credentials/event/audit plus the sole active-operation reservation atomically. No partial cohort or source/Aegis mismatch may commit. Source health/membership stays unchanged. Public progress selects only explicit operation/target metadata and credential availability; typed report decoding happens after rows close. Keep ciphertext, usernames, Aegis verification tokens and raw operation payload/errors out of that projection. Admin submission/progress routes consume these contracts; full wizard integration remains unfinished.
    - SSH parent inspection transitions lock the controller lease exclusively, then cluster state and operation before checking current proof. Review locks Aegis state and all credential rows in target-ID order before targets/source members; credential cleanup uses the same credential order. Public proof encoding/SHA256 happens before the transaction, and Kubernetes observation never holds a connection. Successful inspection persists a waiting qualification boundary in existing operation payload; it does not change membership. Read-only failure/cancellation fences targets while preserving reports, returns the connection, then deletes temporary credentials. Generic retry cannot recreate SSH authority. No new schema is introduced by this lifecycle component.
    - The same unmerged S01 table definition includes `inspection_json` (typed public metadata, at most16KiB) and `inspected_at` (database completion time), plus `inspected_attempt` and `inspected_generation` (ownership that produced the report). The inspection API worker consumer requires parent kind `ssh_onboarding` and step `inspect_ssh_targets`; the controller inspection/wait boundary and atomic queue store are implemented, with Admin submission/progress routes; full wizard integration remains under implementation. Result commit repeats target/controller/operation kind/attempt/step and exact decrypted Aegis-generation fences, holding parent authority rows through a short transaction. It records `inspection_complete`, clears the target lease and appends one public event without advancing membership. Old lease replay cannot overwrite the result. Credential expiry/reset cleanup preserves public inspection evidence. Cohort reads require report ownership to match current attempt/generation and a database-clock age below five minutes; changed attempt/holder generation cannot relabel old evidence. Read every planned row before assessing eligibility so a missing credential never hides half of an expansion. [Cluster guidance](../../Engine/managing-engine-clusters.md) owns execution and field contracts.
    - Preparation scope renewal uses existing onboarding tables without schema changes. It locks controller/cluster/operation/Aegis/credential/target in existing order, compares the exact original credential ciphertext as well as its generation, and evaluates lease/credential expiry after waits. Only target lease expiry/updated time changes. Full source/cohort and unlocked-key checks surround this short renewal outside transaction scope; acquisition/consumption owns no database connection. Qualification/claim activation remains separate; [cluster guidance](../../Engine/managing-engine-clusters.md) owns the lifetime contract.
    - Preparation completion uses existing rows and operation payload without schema changes. One transaction locks controller, cluster, operation, Aegis, credentials and targets in target-ID order, then source members in Node-ID order. It requires all exact unexpired `stage_source` claims, original credential ciphertext, complete supported qualification and unchanged queue/configuration before atomically moving the whole cohort to `prepared/preparation_complete`. `payload_json.ssh_preparation` stores one canonical bounded public receipt with attempt, common confirmation digest and per-target worker generation plus fixed journal-result SHA256 values. It stores no credentials or identity material. Same-receipt retry is idempotent; different or partial completion rolls back. No runtime dispatcher currently calls this store.
    - Initial preparation claiming consumes a distinct bounded `payload_json.ssh_preparation_authorization` under the original controller. It binds operation/attempt, inspection/qualification/source digests, confirmation digest and ordered target IDs, exact qualification generations and original credential-envelope digests. No production approval writer or claim caller exists yet. The claim transaction uses controller/cluster/operation/Aegis/sorted-credential/target/source-member lock order, rechecks exact payload and original ciphertext, and atomically advances all `queued/qualification_complete` targets to `running/stage_source` with incremented generations and bounded leases. It performs final database-clock freshness/expiry checks after all locks and updates. Credentials return sealed after commit; parsing, hashing, crypto and SSH retain no connection. Lost acknowledgement and expired uncertain mutation are not automatically reclaimable. No schema, parent-phase, event or membership change is introduced.
    - Shared-identity recovery reservation also uses existing rows. Only the current original controller may move a `running/prepare_ssh_targets` operation whose complete cohort is already `prepared/preparation_complete` at the exact generations recorded by its valid `ssh_preparation` receipt. It observes Kubernetes after releasing the initial connection, then locks controller, cluster, operation, Aegis, sorted credentials/targets and source members before committing `recover_ssh_identity`. Exactly one target becomes `recover_identity`; prepared siblings become inert `identity_recovery_pending`. Operation payload stores only public preparation digests and source/target Node binding, never identity material or credentials. No schema, restart, workload activation, admission or membership mutation occurs.
    - Network reader assembly invokes that authority/renewal pair independently for every original ordered target claim and original ciphertext. A valid anchor lease cannot authorize a sibling or rebind to its replacement credential. Each short transaction returns its connection before common-snapshot comparison, Aegis decryption or native SSH; the complete set is reread throughout consumer lifetime. This is bounded read-only authority observation, not an atomic cohort mutation/commit fence. Required PostgreSQL tests cover both claims, same-generation ciphertext replacement, revoked siblings after real controller-row waits and one-connection crypto/transport boundaries. [Original-target scope](../../Engine/managing-engine-clusters.md#original-target-network-credential-scope) owns the callback and cleanup contract.
    - `engine.cluster_onboarding_credentials` stores only Aegis-encrypted credential envelopes, generation binding and the expiry assigned at issuance (eight hours for new grants). The plaintext envelope binds cluster, operation, target, address, port and approved SSH fingerprint together with one-time SSH/sudo material. No plaintext or ciphertext belongs in ordinary operation payloads/events. Shape validation, key parsing, base64 preparation and encryption finish before the queue transaction. That transaction checks the unchanged Aegis verification token under a shared row lock; readers release their connection before decrypting or contacting SSH.
    - Credential reads/renewals fail immediately after expiry, terminal operation, Aegis generation change or reset. Eligible controller startup and every30seconds reconcile cleanup with a five-second bound. Cleanup removes active secret records and fences prior worker generations while preserving target preparation/result state; credential availability is a separate field. Aegis-state deletion cascades credential deletion, including force reset and configuration restore. Tables are not in the Engine configuration export/import allowlist. Physical database backups can retain expired ciphertext; cleanup applies on restart. Start/resubmission/worker execution integration remains S01 work; the current SSH connection-check UI does not persist credentials.
    - Planned removal stores identity-bound fence intent and acknowledgement inside existing operation `payload_json.removal_fences`, without schema migration. Short transactions verify controller lease plus current active operation/attempt/step, retain prior target identity, preserve other payload fields, and append fence events. Kubernetes observation, node-manager execution and Job polling happen outside database connection scope. See [Managing Engine Clusters](../../Engine/managing-engine-clusters.md) for removal and recovery behavior.
    - `engine.cluster_audit_events` stores actor/action/result audit history.
    - `engine.realtime_outbox` stores cluster UI notifications pending publish.
    - `engine.cluster_application_leases` provides singleton controller, scheduler, HMR, update, membership, and maintenance ownership.
    - `engine.cluster_schema_phases` records completed `expand` and `finalize` phases by immutable release SHA. Finalize requires same release's expand record. Rows make controller retry and restart idempotent and remain inside PostgreSQL/CNPG recovery snapshots.

    - The protected private first-host initializer uses the existing application URI projection only. The installer authorizes the fixed `schema` action under its journal before sealing. The helper proves the TLS writable target, role, system ID and vacant catalog, then executes the embedded fresh schema, default data, `expand` receipt and installation digest in one transaction. A transaction-scoped PostgreSQL advisory lock serializes pre-table creation and observation. The digest in the new `engine` namespace comment binds the release, seed and storage. It confers no execution authority. A later helper independently checks the catalog fingerprint, defaults, migration phase and member identity. A partial schema or mismatched binding stops initialization. Never mark the schema complete from a Job result alone.
    - `Tests/integration/database/compile_initial_schema.py` derives `internal/clusterbootstrap/initial_schema.sql` from the canonical Python initializer and the existing API definitions in `cmd/api-backend/cluster_onboarding.sql` and `cmd/api-backend/site_agent_install_links.sql` on a fresh disposable PostgreSQL database. Verify the settlement queries and scheduler tables before ordinary API startup can mask missing definitions. This avoids executing the Python initializer's multiple connections and intermediate commits against a protected installation. To regenerate, call `build(fresh_fixture_url, [])` in that isolated test environment and save its return value to `TARGET`. The PostgreSQL lane compares the full generated bytes, including the fingerprint obtained from `initial_catalog.sql`. Review changes to the generator and its source definitions together. The fixed helper cannot accept SQL, paths or schema definitions from its request. `TestInitialSchemaPostgres` and `TestInitialColdControllerPostgres` each require a separate empty TLS fixture with the real private helper. Existing release upgrade, restoration and deferred finalization paths are unchanged.

    Kubernetes CRDs keep desired/runtime topology. PostgreSQL keeps audit/event history and lease serialization; neither surface replaces other.

    ### API endpoints

    None. This page documents persistence structures used by many endpoints.

    ### Related documentation

    - [Engine Runtime](../Core%20Runtimes/engine-runtime.md)
    - [Security Whitepaper](../../Reference/security-whitepaper.md)
    - [Device Auditing](../../Using%20the%20Platform/device-auditing.md)
    - [Scheduled Jobs](../../Using%20the%20Platform/scheduled-jobs.md)
    - [Assemblies](../../Using%20the%20Platform/Assemblies/assemblies.md)
    - [Security Whitepaper](../../Reference/security-whitepaper.md)

    ### Source map

    - Deploy-time schema caller: `Engine.sh`
    - Rolling cluster schema entrypoint: `Data.Engine.database.run_cluster_schema_phase`, invoked only through fixed node-manager `RunSchemaPhase` and `Engine.sh --cluster-schema-phase` contracts.
    - Runtime schema setup: `Data/Engine/Containers/site-worker/data/database.py`
    - Startup migrations: `Data/Engine/Containers/site-worker/data/database_migrations.py`
    - Scheduler database behavior: `Data/Engine/Containers/api-backend/cmd/api-backend/scheduler_manager.go` and `Data/Engine/Containers/api-backend/cmd/api-backend/scheduler_execution.go`
    - Scheduler queue leasing: `Data/Engine/Containers/site-worker/data/services/job_scheduler/queue.py`
    - Authoritative Assembly schema and runtime store: `Data/Engine/Containers/api-backend/cmd/api-backend/assemblies_schema.go` and `assemblies.go`
    - Pre-API schema Job compatibility bootstrap: `Data/Engine/Containers/site-worker/data/assembly_schema.py`
    - Managed official catalog checkout: `Engine/Services/api-backend/cache/Aurora/`

    ### Troubleshooting queries
    ```sql
    -- 1) List user-managed Borealis tables in PostgreSQL
    SELECT schemaname, tablename
    FROM pg_tables
    WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
    ORDER BY schemaname, tablename;

    -- 2) Site-to-enrollment code map (current source of truth)
    SELECT id, name, enrollment_code
    FROM sites
    ORDER BY LOWER(name);

    -- 3) Pending approvals with site context
    SELECT da.id, da.approval_reference, da.hostname_claimed, da.enrollment_code, da.status, s.name AS site_name
    FROM device_approvals da
    LEFT JOIN sites s ON s.id = da.site_id
    WHERE LOWER(da.status) = 'pending'
    ORDER BY da.created_at ASC;

    -- 4) Recent wrong-code enrollment attempts
    SELECT hostname_claimed, enrollment_code_mask, remote_addr, attempt_count, last_seen_at
    FROM enrollment_code_failures
    ORDER BY last_seen_at DESC;

    -- 5) Device-to-site assignments
    SELECT d.guid, d.hostname, s.id AS site_id, s.name AS site_name
    FROM devices d
    LEFT JOIN device_sites ds ON ds.device_hostname = d.hostname
    LEFT JOIN sites s ON s.id = ds.site_id
    ORDER BY LOWER(d.hostname);

    -- 5) Check for orphaned hostname mappings (no matching device row)
    SELECT ds.device_hostname, ds.site_id
    FROM device_sites ds
    LEFT JOIN devices d ON d.hostname = ds.device_hostname
    WHERE d.hostname IS NULL;

    -- 6) Check for orphaned site mappings (no matching site row)
    SELECT ds.device_hostname, ds.site_id
    FROM device_sites ds
    LEFT JOIN sites s ON s.id = ds.site_id
    WHERE s.id IS NULL;

    -- 7) Scheduled run/activity linkage health
    SELECT r.id AS run_id, r.job_id, r.status, a.id AS link_id, a.activity_id
    FROM scheduled_job_runs r
    LEFT JOIN scheduled_job_run_activity a ON a.run_id = r.id
    ORDER BY r.id DESC
    LIMIT 200;

    -- 8) Confirm legacy columns are gone (expect 0 rows)
    SELECT COUNT(*) AS has_legacy_sites_col
    FROM pragma_table_info('sites')
    WHERE name = 'enrollment_code_id';

    -- 9) Identify sessions that are cleanly pooled and waiting for reuse
    SELECT pid, state, wait_event, query_start, now() - query_start AS age, left(query, 200) AS query
    FROM pg_stat_activity
    WHERE datname = 'borealis'
    ORDER BY query_start;

    -- 10) Focus only on bad pooled sessions (these should be rare and short-lived)
    SELECT pid, usename, state, wait_event, xact_start, now() - xact_start AS txn_age, left(query, 200) AS query
    FROM pg_stat_activity
    WHERE datname = 'borealis'
      AND state = 'idle in transaction'
    ORDER BY xact_start NULLS LAST;
    ```

    ### Change-management checklist for schema edits
    - Update creation/migration code first (`database.py`, `database_migrations.py`, scheduler table init, or assembly DB manager).
    - Update this document and any affected domain docs (`device-auditing.md`, `scheduled-jobs.md`, `security-whitepaper.md`).
    - Update unit tests that rely on local schema fixtures (`Data/Engine/Unit_Tests/conftest.py`).
    - Verify runtime startup applies schema without errors by checking `Engine/Services/api-backend/logs/engine.log`.

    ### Data-model guidance for the current enrollment design
    - Keep site/code association in `sites.enrollment_code` unless the enrollment model changes fundamentally.
    - Keep `device_sites` as hostname-to-site map for UI and filter joins.
    - Treat `device_approvals.enrollment_code` as immutable audit snapshot of the code used at request time.
    - Treat `enrollment_code_failures.enrollment_code_mask` as operator visibility only; do not persist full wrong codes.

    ### Codex checklist for DB connection hygiene
    - Start with the hottest request or loop, not the easiest file. Prioritize watchdogs, device inventory, scheduled jobs, workflows, and auth-sensitive routes.
    - Search for `conn =`, `_db_conn()`, `_conn()`, `cur.fetchall()`, `commit()`, and `conn.close()` in the target module before editing.
    - Look for any work between the last SQL statement and `conn.close()`:
    - payload shaping loops
    - `json.loads()` or other parsing
    - `resolve_target_entries()` or `fetch_devices()`
    - Aegis crypto helpers
    - GitHub or other integration lookups
    - If that work does not require the live cursor or transaction, move it after `conn.close()`.
    - For write paths, keep the transaction open only for validation reads that must be consistent with the write. Do not leave the connection open for response shaping.
    - If a route resolves filters or device targets more than once, fetch one inventory snapshot and reuse it for the whole request.
    - If a helper repeatedly asks for repo or catalog metadata, add a short TTL cache so repeated reads do not create unnecessary external latency while DB connections are checked out.
    - After each fix, test the route and inspect `pg_stat_activity` to confirm pooled sessions return to `idle` rather than `idle in transaction`.

    ### SSH qualification persistence

    - Existing onboarding tables support a separate read-only whole-cohort claim at parent `waiting/qualify_ssh_targets`. Targets use `qualify` and `qualification_complete`; no schema migration is needed. An optional bounded `payload_json.ssh_qualification` records public observations while preparation remains disabled.
    - Claim/result transactions preserve controller-first locking and compare original source topology/configuration, complete target bindings, current encrypted credential envelopes and producing inspection evidence. Cancellation retains reports and removes temporary credentials after releasing the transaction. The progress query selects only the public result subobject and parses it after connection release. Canonical state and field guidance lives in [read-only qualification](../../Engine/managing-engine-clusters.md#read-only-qualification-worker-and-result-contract).

    ### Engine runtime database tables (`engine.*`)

    ### Enrollment, Identity, and Site Mapping
    #### `sites`
    - Status: Active.
    - Purpose: Site records and static enrollment codes.
    - Columns: `id`, `name`, `description`, `created_at`, `enrollment_code`, `auto_approve_until`.
    - Constraints and indexes:
    - `id` primary key.
    - `name` unique.
    - `uq_sites_enrollment_code` unique index on `enrollment_code`.
    - Used by:
    - Enrollment request lookup (`/api/agent/enroll/request`) via `enrollment_code`.
    - Site CRUD APIs (`/api/sites*`).
    - Admin code listing (`GET /api/admin/enrollment-codes`).
    - Device, filter, and scheduled-job joins through `device_sites`.
    - Notes:
    - Rebuild migration removes legacy `enrollment_code_id` if present.
    - Current design stores site-code association directly in this table.
    - `auto_approve_until` stores a UTC epoch timestamp for temporary site-level auto-approval. Enrollment only auto-approves while the timestamp is in the future and hostname conflict checks are safe.

    #### `site_agent_install_links`
    - Status: Active.
    - Purpose: Current and historical Engine-served Agent install links per site/platform.
    - Columns: `id`, `site_id`, `platform`, `artifact_id`, `link_nonce`, `issued_at`, `expires_at`, `revoked_at`, `download_count`, `last_downloaded_at`.
    - Constraints and indexes:
    - `id` primary key.
    - `site_id` references `engine.sites(id)` with `ON DELETE CASCADE`.
    - `idx_site_agent_install_links_site` on `(site_id, platform, artifact_id)`.
    - `idx_site_agent_install_links_active` unique partial index on `(site_id, platform)` where `revoked_at = 0`.
    - Used by:
    - `GET /api/sites` creates or reuses active Windows/Linux links when the Engine Agent cache is available.
    - `GET /api/agent/install/download/{platform}` verifies readable signed-query URLs against active link state.
    - `POST /api/sites/{site_id}/agent-install-links/{platform}/revoke` revokes one active platform link and inserts a replacement.
    - Notes:
    - `link_nonce` is not shown in install URLs. It is included in the signature input so visible query fields stay readable without becoming tamperable.
    - `download_count` and `last_downloaded_at` update only after a successful binary response from the signed-query route.
    - Expired, revoked, and artifact-stale rows remain internal audit state; only current active rows are shown by the Sites UI.

    #### `device_approvals`
    - Status: Active.
    - Purpose: Enrollment approval queue and history.
    - Columns: `id`, `approval_reference`, `guid`, `hostname_claimed`, `ssl_key_fingerprint_claimed`, `enrollment_code`, `site_id`, `status`, `client_nonce`, `server_nonce`, `agent_pubkey_der`, `created_at`, `updated_at`, `approved_by_user_id`, `onboarding_job_id`, `onboarding_run_id`, `onboarding_target`.
    - Constraints and indexes:
    - `id` primary key.
    - `approval_reference` unique.
    - `idx_da_status` on `status`.
    - `idx_da_fp_status` on `(ssl_key_fingerprint_claimed, status)`.
    - `idx_da_site` on `site_id`.
    - `idx_da_onboarding_job` on `onboarding_job_id`.
    - Used by:
    - Enrollment request and poll endpoints.
    - Admin approval APIs (`/api/admin/device-approvals*`).
    - Notes:
    - `status` lifecycle typically `pending -> approved|denied|expired -> completed`.
    - `site_id` and `approved_by_user_id` are soft relations (not enforced FK in schema).
    - Automatic local-network onboarding stores source job/run/target context when the agent submits it. Approval trust flow remains unchanged.
    - Rebuild migration removes legacy `enrollment_code_id` if present.

    #### `enrollment_code_failures`
    - Status: Active.
    - Purpose: Rolling visibility for agents actively submitting wrong enrollment codes.
    - Columns: `id`, `hostname_claimed`, `ssl_key_fingerprint_claimed`, `enrollment_code_mask`, `remote_addr`, `first_seen_at`, `last_seen_at`, `attempt_count`, `last_error`.
    - Constraints and indexes:
    - `id` primary key.
    - `uq_enrollment_code_failures_fp` unique on `ssl_key_fingerprint_claimed`.
    - `idx_enrollment_code_failures_last_seen` on `last_seen_at`.
    - Used by:
    - Enrollment request endpoint records `invalid_enrollment_code` failures after payload and key validation.
    - `GET /api/admin/device-approvals?status=wrong_code` returns failures seen in the recent active window.
    - Notes:
    - Stores masked codes only. Full submitted enrollment codes stay out of the table.
    - A later valid enrollment request from the same fingerprint clears the failure row.
    - Old rows are opportunistically pruned by the enrollment request path.

    #### `devices`
    - Status: Active (core inventory and identity table).
    - Purpose: Canonical device identity and inventory snapshot.
    - Columns: `guid`, `hostname`, `description`, `created_at`, `last_enrollment_at`, `agent_hash`, `agent_role_health`, `memory`, `network`, `software`, `services`, `storage`, `cpu`, `sessions`, `processes`, `device_type`, `domain`, `external_ip`, `internal_ip`, `last_reboot`, `last_seen`, `cpu_percent`, `memory_percent`, `last_user`, `operating_system`, `uptime`, `agent_id`, `connection_type`, `connection_endpoint`, `agent_update_target_build_id`, `agent_update_state`, `agent_update_error`, `agent_update_source`, `agent_vnc_password`, `ssl_key_fingerprint`, `token_version`, `status`, `key_added_at`.
    - Constraints and indexes:
    - `guid` primary key.
    - `uq_devices_hostname` unique on `hostname`.
    - `idx_devices_ssl_key` on `ssl_key_fingerprint`.
    - `idx_devices_status` on `status`.
    - Used by:
    - Device auth (`guid + fingerprint + token_version` validation).
    - Enrollment finalize/upsert.
    - Heartbeats and inventory detail updates.
    - Per-role health snapshots for the Device Details `Agent Roles Health` panel.
    - VNC/VPN agent routing (`agent_id`, `agent_vnc_password`).
    - Scheduled-jobs online host snapshot (`last_seen`).
    - Notes:
    - Fingerprint change increments `token_version` and revokes active refresh tokens.
    - `status` supports revocation states used by auth and token refresh checks.
    - Schema migration rebuilds this table to remove retired Agent source fields (`agent_release_channel_override`, `agent_release_channel`, `agent_branch`, and `agent_update_channel`) while preserving remaining device data.

    #### `device_keys`
    - Status: Active.
    - Purpose: Device key-fingerprint history and retirement tracking.
    - Columns: `id`, `guid`, `ssl_key_fingerprint`, `added_at`, `retired_at`.
    - Constraints and indexes:
    - `id` primary key.
    - `uq_device_keys_guid_fingerprint` unique on `(guid, ssl_key_fingerprint)`.
    - `idx_device_keys_guid` on `guid`.
    - Used by:
    - Enrollment finalize.
    - Agent details updates.
    - Notes:
    - Old active key rows are marked with `retired_at` when key material changes.

    #### `refresh_tokens`
    - Status: Active.
    - Purpose: Long-lived refresh token state.
    - Columns: `id`, `guid`, `token_hash`, `dpop_jkt`, `created_at`, `expires_at`, `revoked_at`, `last_used_at`.
    - Constraints and indexes:
    - `id` primary key.
    - `idx_refresh_tokens_guid` on `guid`.
    - `idx_refresh_tokens_expires_at` on `expires_at`.
    - Used by:
    - Enrollment poll finalization (`INSERT`).
    - Token refresh endpoint (`/api/agent/token/refresh`).
    - Enrollment key-rotation logic (`revoked_at` update).

    #### `device_sites`
    - Status: Active.
    - Purpose: Site assignment map for hostnames.
    - Columns: `device_hostname`, `site_id`, `assigned_at`.
    - Constraints and indexes:
    - `device_hostname` unique.
    - FK declared: `site_id -> sites(id) ON DELETE CASCADE`.
    - Used by:
    - Enrollment finalize site assignment.
    - Site assignment APIs (`/api/sites/assign`, `/api/sites/device_map`).
    - Device listing/filter joins for site name.
    - Scheduled-job device summaries.
    - Notes:
    - Mapping key is hostname, not GUID.
    - There is no FK to `devices.hostname`; this is a logical relationship.

    #### `user_site_assignments`
    - Status: Active.
    - Purpose: Operator-to-site RBAC scope assignments.
    - Columns: `user_id`, `site_id`, `assigned_at`.
    - Constraints and indexes:
    - Unique index on `(user_id, site_id)`.
    - `idx_user_site_assignments_user_id` on `user_id`.
    - `idx_user_site_assignments_site_id` on `site_id`.
    - Used by:
    - `/api/user_site_assignments/selection` and `/api/user_site_assignments/assign`.
    - Inventory, approvals, filters, quick jobs, scheduled jobs, tunnel/shell/VNC site-scope checks.
    - Notes:
    - Admins do not need rows in this table; they implicitly see all sites.
    - Operators with no rows here have no site visibility until an admin assigns at least one site.

    #### `device_vpn_config`
    - Status: Dormant (schema present, no active read/write paths in current Engine source).
    - Purpose: Reserved per-agent VPN configuration metadata.
    - Columns: `agent_id`, `allowed_ports`, `updated_at`, `updated_by`.
    - Constraints and indexes:
    - `agent_id` primary key.
    - Notes:
    - Created by migrations; currently unused by active APIs/services.

    #### `device_vpn_ip_leases`
    - Status: Active.
    - Purpose: Durable WireGuard virtual IP lease map for agents.
    - Columns: `agent_id`, `virtual_ip`, `updated_at`.
    - Constraints and indexes:
    - `agent_id` primary key.
    - `uq_device_vpn_ip_leases_virtual_ip` unique index on `virtual_ip`.
    - Used by:
    - Go VPN tunnel service when restoring or persisting peer IP assignments.
    - Backup/Restore durable device trust state.

    #### `device_vpn_key_leases`
    - Status: Active.
    - Purpose: Durable WireGuard client key lease map for agents.
    - Columns: `agent_id`, `client_private_key`, `client_public_key`, `updated_at`.
    - Constraints and indexes:
    - `agent_id` primary key.
    - Used by:
    - Go VPN tunnel service when restoring or persisting per-agent WireGuard keypairs.
    - Backup/Restore durable device trust state.
    - Notes:
    - Created by normal Engine schema initialization before Backup/Restore runs. The Go VPN runtime also keeps a compatibility `CREATE TABLE IF NOT EXISTS` guard for older deployments.

    #### `device_vpn_sessions`
    - Status: Active.
    - Purpose: Shared active WireGuard session and readiness state for clustered API replicas.
    - Columns: `agent_id`, `tunnel_id`, `virtual_ip`, `endpoint_host`, `allowed_ports_json`, `operators_json`, `state`, `created_at`, `expires_at`, `last_activity_at`, `last_transport_probe_at`, `last_transport_confirmed_at`, `last_agent_ready_at`, `last_agent_ready_tunnel_id`, `last_agent_ready_allowed_ports_json`, `last_agent_ready_reason`, `last_agent_ready_service_state`, `generation`, `updated_at`.
    - Constraints and indexes:
    - `agent_id` primary key.
    - `tunnel_id` unique constraint.
    - `idx_device_vpn_sessions_state_expires` on `(state, expires_at)`.
    - Used by:
    - Go VPN tunnel APIs, Agent readiness callbacks, scheduler dispatch admission, transport confirmation, edge-owner peer reconciliation, Backup/Restore, and device purge.
    - Notes:
    - `generation` provides optimistic compare-and-swap updates so callbacks handled by different API replicas cannot silently overwrite newer state.
    - `endpoint_host` is host-class text capped at 253 characters. Engine accepts only validated hostname or IP syntax before persistence; CIDR, control characters, whitespace, and URL/path syntax are rejected.
    - Signed short-lived tunnel tokens are regenerated from shared signing material and are never stored in this table. WireGuard private/public keys remain in `device_vpn_key_leases`.
    - Session rows are additive rolling schema. Older replicas ignore them; cluster-capable replicas treat PostgreSQL as source of truth and use process memory only as cache.

    ### Operations and UI State
    #### `activity_history`
    - Status: Active.
    - Purpose: Execution/activity ledger for quick jobs and job-like actions.
    - Columns: `id`, `hostname`, `script_path`, `script_name`, `script_type`, `ran_at`, `status`, `stdout`, `stderr`, `queue_lane`, `activity_kind`, `metadata_json`, `started_at`, `updated_at`, `finished_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - Used by:
    - Quick-run execution (`/api/scripts/quick_run`).
    - Scheduled-jobs execution parity records.
    - WebSocket `quick_job_result` updates.
    - Activity APIs (`/api/device/activity/*`).
    - Linked from `scheduled_job_run_activity.activity_id`.
    - Notes:
    - `metadata_json.agent_update` stores operation/source/requester/build correlation plus bounded structured event history for `job_kind=agent_maintenance` runs. This reuses existing JSON ledger; no migration is required.

    #### `device_list_views`
    - Status: Active.
    - Purpose: Saved table views for the device list UI.
    - Columns: `id`, `name`, `columns_json`, `filters_json`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `name` unique.
    - Used by:
    - `/api/device_list_views*` CRUD endpoints.
    - Notes:
    - Current schema has no user ownership column; views are globally stored.

    #### `device_filters`
    - Status: Active.
    - Purpose: Saved filter definitions for target selection and device segmentation.
    - Columns: `id`, `name`, `description`, `archived`, `criteria_mode`, `site_mode`, `basic_criteria_json`, `advanced_criteria_json`, `last_edited_by`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `name` unique.
    - Used by:
    - `/api/device_filters*` endpoints.
    - `DeviceFilterMatcher` for match counts and scheduled-job target expansion.
    - Notes:
    - Active site membership is stored in `device_filter_sites`.
    - Archived filters are excluded from scheduler pickers and runtime resolution.

    #### `metadata_field_definitions`
    - Status: Active.
    - Purpose: Global Agent Metadata Field descriptions for fixed fields `Field 001` through `Field 500`.
    - Columns: `field_number`, `description`, `updated_at`, `updated_by`.
    - Constraints and indexes:
    - `field_number` primary key.
    - `idx_metadata_field_definitions_updated` on `updated_at`.
    - Used by:
    - `/api/metadata_fields` list/update endpoints.
    - Device Summary Metadata Fields tab labels.
    - Device Filter metadata-field picker.
    - Notes:
    - Empty descriptions fall back to default labels such as `Field 001`.

    #### `device_metadata_fields`
    - Status: Active.
    - Purpose: Sparse per-device Agent Metadata Field values with timestamp conflict metadata.
    - Columns: `device_guid`, `field_number`, `field_key`, `value`, `modified_at`, `source`, `actor`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `(device_guid, field_number)` primary key.
    - `idx_device_metadata_fields_guid` on `device_guid`.
    - `idx_device_metadata_fields_number_value` on `(field_number, value)`.
    - Used by:
    - `/api/devices/<device_id>/metadata_fields*` endpoints.
    - `/api/agent/heartbeat` metadata sync.
    - `DeviceFilterMatcher` metadata-field criteria.
    - Notes:
    - Values are base64-encoded at rest, capped at 1024 decoded characters, and omitted from agent payloads after blank clears are acknowledged.

    #### `device_filter_sites`
    - Status: Active.
    - Purpose: Normalized site membership for saved device filters.
    - Columns: `filter_id`, `site_id`.
    - Constraints and indexes:
    - No dedicated primary key; uniqueness is maintained by filter-write paths.
    - Used by:
    - `/api/device_filters*` write paths.

    #### `watchdogs`
    - Status: Active.
    - Purpose: Saved watchdog policy definitions.
    - Columns: `id`, `name`, `description`, `archived`, `enabled`, `severity`, `match_mode`, `site_mode`, `criteria_json`, `actions_json`, `evaluation_interval_seconds`, `cooldown_seconds`, `auto_resolve_after_seconds`, `min_consecutive_matches`, `boot_grace_seconds`, `last_edited_by`, `created_at`, `updated_at`, `last_evaluated_at`.
    - Used by:
    - `/api/watchdogs*`.
    - Go `watchdogRuntime`.
    - Notes:
    - Watchdog definitions are saved independently from runtime state and incident history.
    - Saving a watchdog immediately triggers a fresh evaluation pass.

    #### `watchdog_sites`
    - Status: Active.
    - Purpose: Normalized site-scope rows for watchdogs with explicit site membership.
    - Columns: `watchdog_id`, `site_id`.
    - Used by:
    - Watchdog save paths.
    - RBAC visibility checks.

    #### `watchdog_targets`
    - Status: Active.
    - Purpose: Saved dynamic or explicit watchdog targets.
    - Columns: `id`, `watchdog_id`, `kind`, `target_json`, `created_at`.
    - Used by:
    - Watchdog target resolution.
    - Filter-backed device expansion.
    - Notes:
    - `kind` is `filter` or `device`.
    - `target_json` stores the normalized target payload used by runtime expansion.

    #### `watchdog_device_overrides`
    - Status: Active.
    - Purpose: Device-specific suppressions and disables for one watchdog/device pair.
    - Columns: `id`, `watchdog_id`, `device_guid`, `hostname`, `site_id`, `state`, `reason`, `created_by`, `created_at`, `expires_at`, `updated_at`.
    - Used by:
    - Device Watchdogs tab.
    - Alerts suppression flow.

    #### `watchdog_device_state`
    - Status: Active.
    - Purpose: Last-known per-device watchdog evaluation state.
    - Columns: `id`, `watchdog_id`, `device_guid`, `hostname`, `site_id`, `state`, `consecutive_matches`, `first_matched_at`, `clear_started_at`, `last_evaluated_at`, `last_matched_at`, `last_sample_json`, `current_incident_id`, `last_action_at`, `updated_at`.
    - Used by:
    - Watchdog list state summaries.
    - Device Watchdogs tab.
    - Incident reconciliation and cooldown logic.
    - Notes:
    - `state` can include `normal`, `pending`, `triggered`, `suppressed`, `disabled`, and `stale_data`.

    #### `watchdog_incidents`
    - Status: Active.
    - Purpose: Watchdog incident history and operator-facing alert queue rows.
    - Columns: `id`, `watchdog_id`, `device_guid`, `hostname`, `site_id`, `severity`, `state`, `title`, `message`, `sample_json`, `rule_summary_json`, `action_summary_json`, `opened_at`, `updated_at`, `resolved_at`, `resolution_reason`, `acknowledged_at`, `acknowledged_by`, `trigger_count`.
    - Used by:
    - `GET /api/watchdogs/incidents`.
    - Device Watchdogs tab.
    - Acknowledgement and auto-resolve flows.
    - `DeviceFilterMatcher.load_filters()` for site-mode hydration.

    #### `device_software_inventory`
    - Status: Active.
    - Purpose: Normalized installed-software inventory for reliable filtering.
    - Columns: `id`, `device_guid`, `name`, `name_normalized`, `version`, `source`, `captured_at`, `metadata_json`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `idx_device_software_inventory_guid` on `device_guid`.
    - `idx_device_software_inventory_name` on `name_normalized`.
    - `idx_device_software_inventory_source` on `source`.
    - `idx_device_software_inventory_guid_name_source` on `(device_guid, name_normalized, source)`.
    - Used by:
    - `/api/agent/details` ingestion refresh.
    - `DeviceFilterMatcher` software-aware matching.
    - Notes:
    - Raw software blobs still live on `devices.software` for UI detail display, but matching uses this normalized table first.

    #### `device_patch_inventory`
    - Status: Active.
    - Purpose: Normalized Windows patch inventory for fleet audit and Device Summary patch views.
    - Columns: `id`, `device_guid`, `patch_key`, `kb`, `title`, `state`, `source`, `classification`, `severity`, `installed_on`, `published_at`, `captured_at`, `metadata_json`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `idx_device_patch_inventory_guid` on `device_guid`.
    - `idx_device_patch_inventory_patch_key` on `patch_key`.
    - `idx_device_patch_inventory_kb` on `kb`.
    - `idx_device_patch_inventory_state` on `state`.
    - `idx_device_patch_inventory_guid_state` on `(device_guid, state)`.
    - Used by:
    - `/api/agent/details` ingestion refresh when `details.patches` is present.
    - `GET /api/patches/audit`.
    - `GET /api/device/patches/<hostname>`.
    - `job_kind=patch_install` scheduled-job target resolution.
    - Notes:
    - Non-patch `/api/agent/details` payloads preserve existing patch rows.
    - Pending rows use `source=wua_pending`; installed rows use `source=wua_history` or `source=quick_fix_engineering`.
    - Pending metadata can include `is_downloaded`, `is_mandatory`, `requires_reboot`, `update_id`, and `revision_number`.
    - Ad-hoc install actions create scheduled jobs. Active enabled patch jobs are surfaced back onto patch rows as `active_install_job` to prevent duplicate deployment jobs for the same KB/patch identity.

    #### `patch_catalog_entries`
    - Status: Active.
    - Purpose: KB/update identity cache used by patch policy deferral fallback and policy evaluation.
    - Columns: `id`, `patch_key`, `kb`, `update_id`, `revision_number`, `title`, `classification`, `category`, `severity`, `published_at`, `first_seen_at`, `last_seen_at`, `metadata_json`.
    - Used by:
    - Patch policy evaluation before creating policy-driven patch install jobs.
    - Backup/restore durable patch state.

    #### `patch_policies`
    - Status: Active.
    - Purpose: Global, site, and device filter patch policy definitions.
    - Columns include: `id`, `name`, `policy_type`, `enabled`, `locked`, `role_scope`, `approval_mode`, `deferral_days`, `managed_update_mode`, legacy `class_toggles_json`, install/reboot schedule fields, legacy `reboot_policy_json`, reboot force flag, and audit actor/timestamps.
    - Used by:
    - `/api/patches/policies*`.
    - Scheduler patch policy evaluation.
    - Backup/restore durable patch state.
    - Notes:
    - Engine DB init seeds two locked `policy_type='global'` policies, one `Workstation` and one `Server`. When no split global exists, Borealis clears legacy patch policy definitions/history/state before seeding the two baselines, but preserves `patch_catalog_entries` and `device_patch_inventory`.
    - Windows patch policies use `role_scope` as policy type. `Server` and `Workstation` are valid for save flows. `Both` may exist only as legacy helper semantics and is rejected by current policy validation. Windows Server `operating_system` or `device_type` containing `server` resolves to `Server`; other non-empty `device_type` values resolve to `Workstation`.
    - Site policy scope is stored in `patch_policy_sites`; device filter scope is stored in `patch_policy_targets`.
    - `patch_policy_exclusions` stores `unmanaged`, `frozen`, and `managed_override` coverage. Device hostname exclusions include `site_id` when no device GUID is present so duplicate hostnames across sites remain distinct. Exclusions still count as covered for conflict detection.
    - `patch_policy_rules` stores approve/block rules and `override_parent_block` confirmation. Approve and block rules inherit downward as baseline policy behavior; child approval of a parent block requires an explicit override flag.
    - `class_toggles_json` and `reboot_policy_json` are retained for Backup/Restore compatibility with earlier Patch Management backups. Current policy behavior uses explicit rules and schedule columns.

    #### `patch_policy_runs`
    - Status: Active history.
    - Purpose: One row per policy evaluation occurrence. Excluded from backup/restore.
    - Notes:
    - Unique index on `(policy_id, scheduled_ts)` prevents duplicate policy runs per scheduler tick/occurrence.
    - Policy runs create normal `scheduled_jobs` rows with `job_kind=patch_install` so history remains in scheduled-job tables.
    - Evaluation commits the run, exact GUID-bound state, private enforcement work and install-job rows together. A failed write cannot leave a run that suppresses unfinished intent on the next evaluation. Source preparation and JSON shaping occur outside the transaction.

    #### `patch_policy_device_state`
    - Status: Active transient state.
    - Purpose: Latest effective policy/enforcement state by device. Excluded from backup/restore.
    - Notes:
    - Effective state metadata records the same-role policy hierarchy, inherited exclusion source policy, and exclusion override source policy for audit/UI display.
    - Existing `metadata_json.policy_enforcement` retains desired/active work IDs and the current projected receipt digest. This transient row is not sole custody: retained private work continues to fence an unresolved predecessor after state or policy deletion. The canonical dispatch/projection contract is in [Patch Management](../../Using%20the%20Platform/patch-management.md#exclusions-and-reboots).

    ### Scheduling and Automation
    #### `scheduled_jobs`
    - Status: Active.
    - Purpose: Scheduled-job definitions.
    - Columns: `id`, `name`, `components_json`, `targets_json`, `schedule_type`, `start_ts`, `duration_stop_enabled`, `expiration`, `execution_context`, `credential_id`, `use_service_account`, `job_kind`, `enabled`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - Used by:
    - `/api/scheduled_jobs*` CRUD endpoints.
    - Scheduler background loop.
    - Notes:
    - `credential_id` is logical linkage to `credentials.id`; no FK constraint in schema.
    - `job_kind = automation` is normal scheduled automation. `job_kind = onboarding` is automatic local-network device enrollment. `job_kind = agent_maintenance` records on-demand Agent update requests. `job_kind = patch_install` records ad-hoc Windows patch install jobs created from Patch Management.
    - Onboarding jobs store discovery entries and exclusion entries inside JSON `targets_json` `onboarding_scope` record. Inline `#` comments remain in saved JSON entries and are stripped only when runtime parsing expands target list. New onboarding target rows preserve raw matching scope entry in `target_input` so comments such as `10.0.0.56 # LAB-AIO-01` can help correlate pending approvals back to summary row. Target platform, remote ports, Windows fallback methods, and per-job onboarding concurrency live in JSON `components_json` `device_onboarding` record. No remote machine credential material is copied into either JSON payload.

    #### `scheduled_job_runs`
    - Status: Active.
    - Purpose: Execution state for scheduled occurrences. Legacy script jobs still use per-target rows; Engine-side Ansible jobs can now use shared rows per playbook component.
    - Columns: `id`, `job_id`, `scheduled_ts`, `started_ts`, `finished_ts`, `status`, `error`, `created_at`, `updated_at`, `target_hostname`, `skip_reason`, `shared_execution`, `component_index`, `component_kind`, `component_name`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - FK declared: `job_id -> scheduled_jobs(id) ON DELETE CASCADE`.
    - `idx_runs_job_sched_target` on `(job_id, scheduled_ts, target_hostname)`.
    - Used by:
    - Scheduler dispatch and status updates.
    - WebSocket quick result handler for run state transitions.
    - Scheduled-jobs run history and device status endpoints.
    - Notes:
    - Zero-target occurrences are stored as `status = Skipped` with `skip_reason = no_devices_targeted`.
    - Shared Ansible rows leave `target_hostname` empty and use `shared_execution = 1`.
    - SSH/WinRM Ansible rows temporarily use `status = Establishing Connection`; `updated_at` records probe start and API exposes deadline by adding configured 60-second readiness window.
    - Patch install rows use `component_kind = patch_install`, store the KB/title display name in `component_name`, and keep per-device state in normal run target/activity tables.

    #### `scheduled_job_run_activity`
    - Status: Active.
    - Purpose: Link table from scheduled runs to `activity_history` rows.
    - Columns: `id`, `run_id`, `activity_id`, `component_kind`, `script_type`, `component_path`, `component_name`, `created_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - FK declared: `run_id -> scheduled_job_runs(id) ON DELETE CASCADE`.
    - FK declared: `activity_id -> activity_history(id) ON DELETE CASCADE`.
    - `idx_run_activity_run` on `run_id`.
    - `idx_run_activity_activity` unique on `activity_id`.
    - Used by:
    - Scheduler component dispatch bookkeeping.
    - WebSocket run status propagation and run activity lookups.

    #### `scheduled_job_onboarding_targets`
    - Status: Active.
    - Purpose: Per-target status for automatic local-network onboarding jobs.
    - Columns: `id`, `run_id`, `job_id`, `scheduled_ts`, `site_id`, `target_input`, `target_address`, `target_hostname`, `ssh_port`, `status`, `detail`, `stdout_snippet`, `stderr_snippet`, `approval_reference`, `created_at`, `updated_at`, `finished_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - FK declared: `run_id -> scheduled_job_runs(id) ON DELETE CASCADE`.
    - FK declared: `job_id -> scheduled_jobs(id) ON DELETE CASCADE`.
    - `idx_onboarding_targets_run` on `run_id`.
    - `idx_onboarding_targets_job` on `(job_id, scheduled_ts)`.
    - `idx_onboarding_targets_status` on `status`.
    - Used by:
    - Automatic local-network onboarding runner.
    - Scheduled Jobs result summaries.
    - `/api/onboarding/jobs/<job_id>/targets`.
    - Notes:
    - stdout/stderr are sanitized snippets only. Stored machine and domain credentials remain in `credentials` and are not copied into onboarding attempts.
    - Approval status is not duplicated here. `/api/onboarding/jobs/<job_id>/targets` joins back to `device_approvals` by saved approval reference or onboarding context, then falls back through hostname/IP matching for legacy rows, and hydrates approval id/status for UI display and inline approval actions.

    #### `scheduled_job_onboarding_target_events`
    - Status: Active.
    - Purpose: Persistent per-target onboarding timeline used by the WebUI Detailed Breakdown table.
    - Columns: `id`, `target_row_id`, `run_id`, `job_id`, `status`, `task`, `detail`, `stdout_snippet`, `stderr_snippet`, `started_at`, `finished_at`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - FK declared: `target_row_id -> scheduled_job_onboarding_targets(id) ON DELETE CASCADE`.
    - FK declared: `run_id -> scheduled_job_runs(id) ON DELETE CASCADE`.
    - FK declared: `job_id -> scheduled_jobs(id) ON DELETE CASCADE`.
    - `idx_onboarding_target_events_target` on `(target_row_id, started_at)`.
    - `idx_onboarding_target_events_run` on `run_id`.
    - Used by:
    - Automatic local-network onboarding runner.
    - `/api/onboarding/jobs/<job_id>/targets`, nested under each target as `timeline` and `events`.
    - Notes:
    - Rows are appended when target task/status changes. Active prior rows are closed with `finished_at`; terminal rows are written as completed/failed/skipped snapshots.
    - stdout/stderr are sanitized snippets captured for the specific task event, not raw remote logs.

    #### `scheduled_job_run_targets`
    - Status: Active.
    - Purpose: Frozen point-in-time target membership for each scheduled occurrence or shared Ansible playbook run.
    - Columns: `id`, `run_id`, `device_guid`, `hostname`, `site_id`, `resolved_from_filter_id`, `inventory_hostname`, `wireguard_peer_ip`, `resolved_connection`, `resolution_status`, `resolution_reason`, `resolved_from_filter_ids_json`, `created_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - FK declared: `run_id -> scheduled_job_runs(id) ON DELETE CASCADE`.
    - `idx_scheduled_job_run_targets_run` on `run_id`.
    - `idx_scheduled_job_run_targets_filter` on `resolved_from_filter_id`.
    - `idx_scheduled_job_run_targets_host` on `hostname`.
    - Used by:
    - Scheduler snapshot creation.
    - Scheduled-job device history endpoint.
    - Notes:
    - Legacy rows may still repeat a host when more than one saved filter contributed to the same occurrence target.
    - Shared Ansible rows store the generated inventory alias and target-resolution outcome per device.
    - SSH/WinRM readiness probes temporarily store `resolution_status = establishing_connection`; terminal admission replaces it with `eligible`, `skipped`, or `unresolved`.
    - Patch install rows store one frozen device target per endpoint so operators can see install success, failure, timeout, and skipped/offline state in Scheduled Job history.

    #### `job_scheduler_work_items`
    - Ownership: current Go scheduler uses `lease_owner` as leadership incarnation and `attempt_count` as claim generation. Existing `payload_json` retains protocol version, per-component execution IDs/acknowledgements, and unknown-outcome evidence; no schema change. Claim/status/dispatch transactions lock current leadership before the work row, then release all connections before remote execution. See [Scheduler Recovery](../../Engine/managing-engine-clusters.md#scheduler-recovery) for the canonical protocol and operator procedure.
    - Status: Active.
    - Purpose: Durable work queue for `job-scheduler` and dynamic site-worker containers or pods.
    - Columns: `id`, `dedupe_key`, `kind`, `site_id`, `lane`, `job_id`, `run_id`, `target_id`, `payload_json`, `status`, `attempt_count`, `priority`, `available_at`, `lease_owner`, `lease_expires_at`, `heartbeat_at`, `worker_guid`, `container_name`, `error`, `created_at`, `updated_at`, `started_at`, `finished_at`.
    - Used by:
    - `job-scheduler` scheduled ticking and service-action dispatch.
    - Site-worker onboarding execution.
    - Notes:
    - Work kinds include `onboarding_run`, `scheduled_run`, `scheduled_workflow_run`, `agent_maintenance_run`, `patch_install_run`, private `patch_policy_enforcement`, and `service_action`.
    - Private policy enforcement uses existing `payload_json`: original run/target/mode/request in `policy_enforcement`, original worker placement in `policy_dispatch`, existing execution/activity ownership in `executions.work`, and verified committed receipt digest in `policy_terminal`. Public/internal enqueue allowlists do not expose this new producer. Queue completion or a missing activity cannot establish terminal proof. No schema migration is required.
    - `scheduled_run`, `scheduled_workflow_run`, `agent_maintenance_run`, and `patch_install_run` payloads include task-link metadata for the Sites Active Site Workers canvas; secrets stay out of `payload_json`.
    - Credentials are not stored in `payload_json`; workers retrieve decrypted credential material from the internal API only while executing.
    - `lease_owner` plus `lease_expires_at` protect work from duplicate claims and allow stale work to be reclaimed.

    #### `job_scheduler_workers`
    - Status: Active.
    - Purpose: Worker lifecycle/status visibility for ephemeral site workers.
    - Columns: `worker_guid`, `container_name`, `site_id`, `status`, `started_at`, `last_seen_at`, `idle_since`, `stopped_at`, `current_lanes_json`, `claimed_count`, `task_links_json`, `docker_state`, `exit_code`, `created_at`, `updated_at`.
    - Used by:
    - Sites Active Site Workers canvas.
    - Task-scheduler worker reconciliation.
    - Notes:
    - Docker-backed worker container names use random UUIDs (`site-worker-<uuid>`). K3s bridge worker pod names use deterministic site slugs (`site-worker-<sanitized-site-name>`), while `worker_guid` remains the stable worker identity for route records, labels, and lifecycle reconciliation.
    - Site-worker heartbeat and shutdown writes fence on `container_name` as worker incarnation. Delayed exit from replaced Pod cannot stop newer row with same stable `worker_guid`; active replacement heartbeat also restores route status if legacy worker cleanup retired it during first cutover onto incarnation-aware image.
    - Terminal site-worker rows are lifecycle records, not job history. `job-scheduler` prunes stopped/lost site workers after `BOREALIS_WORKER_HISTORY_SECONDS` (default 300 seconds), and `/api/server/workers?history_seconds=300` hides old terminal rows even if legacy rows lack `stopped_at`.

    #### `job_scheduler_worker_routes`
    - Status: Active.
    - Purpose: Scheduler-owned route registry for active and recently terminal site-worker routes.
    - Columns: `worker_guid`, `site_id`, `container_name`, `route_name`, `route_path_prefix`, `route_file_path`, `upstream_scheme`, `upstream_host`, `upstream_port`, `status`, `generation`, `metadata_json`, `created_at`, `updated_at`, `retired_at`.
    - Used by:
    - `job-scheduler` site-worker route reconciliation, orchestrator-backed Docker reconcile, lost-worker detection, and worker-history pruning.
    - Future remote-operation session brokering that needs a stable worker route lookup without Docker inspection.
    - Notes:
    - `worker_guid` is the primary key and matches `job_scheduler_workers.worker_guid`.
    - Active route rows use status `active`; terminal route rows use `retired` or `lost`.
    - `generation` starts at `1` and increments only when route metadata or lifecycle status changes, not on every scheduler reconcile tick.
    - Route files are recorded as `Engine/Services/traefik-edge/config/dynamic/site-worker-<worker_guid>.yml` by default. M3 records route metadata only; later milestones write and authorize feature-specific route traffic.

    #### `job_scheduler_service_snapshots`
    - Status: Active.
    - Purpose: Last known runtime service visibility snapshot written by `job-scheduler` for Server Info when `api-backend` has no Docker socket or Kubernetes credential.
    - Columns: `service_key`, `payload_json`, `updated_at`.
    - Used by:
    - `/api/server/overview` and `/api/server/services` fallback service rows.
    - Task-scheduler service reconciliation.
    - Notes:
    - `api-backend` reads this table only for display. Service actions are queued into `job_scheduler_work_items`; `job-scheduler` claims them, routes K3s-owned workload actions through `borealis-operator`, and sends WireGuard reconcile through the mounted control socket. Stage 11 retires the Docker/Compose helper path that previously handled Traefik reload while Traefik remained Compose-owned.

    #### `credentials`
    - Status: Active for scheduler and WebUI credential selection; protected at rest after Aegis Cipher setup.
    - Purpose: Stored credential materials for remote execution contexts.
    - Columns: `id`, `name`, `description`, `site_id`, `credential_type`, `connection_type`, `username`, `password_encrypted`, `private_key_encrypted`, `private_key_passphrase_encrypted`, `become_method`, `become_username`, `become_password_encrypted`, `metadata_json`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `name` unique.
    - FK declared: `site_id -> sites(id) ON DELETE SET NULL`.
    - Used by:
    - `/api/credentials` CRUD endpoints.
    - Scheduled Ansible job resolution for `ssh` and `winrm` execution contexts.
    - Notes:
    - Before Aegis setup, legacy plaintext values may still exist in the `*_encrypted` columns as migration input.
    - After Aegis setup, secret columns store ASCII `aegis:v1:` envelopes even though the schema type remains `BLOB`.
    - Go runtime decrypts credential secrets on demand through `Data/Engine/Containers/api-backend/cmd/api-backend/aegis_crypto.go` and `credentials.go`.
    - Operator-facing credential APIs now wait for bootstrap phase `login_required`; stale operator sessions no longer bypass the lock state after restart.
    - If `metadata_json` contains `aegis_secret_state = "reset_required"`, the record survived an Aegis force reset but one or more stored secret fields were intentionally destroyed and must be re-entered.

    #### `aegis_cipher_state`
    - Status: Active after the first Aegis Cipher setup.
    - Purpose: Singleton state row for the Engine-global Aegis KDF parameters and verification token.
    - Columns: `id`, `kdf_name`, `kdf_params_json`, `verification_token`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` primary key, with Borealis using `id = 1`.
    - Used by:
    - `Data/Engine/Containers/api-backend/cmd/api-backend/aegis.go`, `aegis_crypto.go`, and `aegis_lifecycle.go` setup, unlock, rotation, migration, and force-reset flows.
    - `/api/bootstrap/state`, `/api/bootstrap/aegis/setup`, `/api/bootstrap/aegis/unlock`, `/api/bootstrap/admin/*`, `/api/aegis/status`, `/api/aegis/rotate`, and `/api/aegis/force_reset`.
    - Notes:
    - `kdf_params_json` stores the per-install `scrypt` parameters and Base64 salt.
    - `verification_token` stores an Aegis-encrypted constant plaintext that validates the entered cipher without persisting the derived key.
    - The derived key is never stored in the database; it lives only in Engine memory for the process lifetime.
    - A force reset deletes the singleton row after protected secret material is destroyed, allowing a fresh Aegis setup to start from a clean state.

    #### `ansible_play_recaps`
    - Status: Active for Engine-side scheduled Ansible execution; broader API/UI surfacing is still incomplete.
    - Purpose: Intended run recap storage for Ansible executions.
    - Columns: `id`, `run_id`, `hostname`, `agent_id`, `playbook_path`, `playbook_name`, `scheduled_job_id`, `scheduled_run_id`, `activity_job_id`, `status`, `recap_text`, `recap_json`, `started_ts`, `finished_ts`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `run_id` unique.
    - `idx_ansible_recaps_host_created` on `(hostname, created_at)`.
    - `idx_ansible_recaps_status` on `status`.
    - Used by:
    - Engine-side scheduled Ansible runs executed from the Linux Engine.
    - Future recap/report APIs and UI views.

    #### `agent_service_account`
    - Status: Dormant (schema present, no active read/write paths in current Engine source).
    - Purpose: Reserved per-agent service account credential storage.
    - Columns: `agent_id`, `username`, `password_hash`, `password_encrypted`, `last_rotated_utc`, `version`.
    - Constraints and indexes:
    - `agent_id` primary key.
    - Notes:
    - `password_encrypted` remains outside Aegis Cipher v1 scope because the table has no active runtime read or write paths today.

    ### Access Management
    #### `users`
    - Status: Active.
    - Purpose: Operator identity, login state, and recovery state.
    - Columns: `id`, `username`, `display_name`, `password_sha512`, `role`, `last_login`, `created_at`, `updated_at`, `mfa_enabled`, `mfa_disabled`, `mfa_secret`, `auth_reset_required`, `auth_reset_at`, `auth_source`, `directory_provider_id`, `directory_subject`, `directory_domain`, `directory_dn`, `directory_groups_json`, `directory_last_sync_at`, `directory_disabled`, `directory_disabled_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `username` unique.
    - Used by:
    - Login and MFA flows.
    - Bootstrap setup and admin recovery flows.
    - User administration APIs.
    - Device approval auditing (`approved_by_user_id` lookup by id or username).
    - Notes:
    - Usernames, display names, and roles remain plaintext so bootstrap recovery can identify existing administrators before operator login is available.
    - After Aegis setup, `password_sha512` stores an Aegis envelope containing the SHA-512 password hash, and `mfa_secret` stores an Aegis envelope containing the operator's TOTP seed.
    - `auth_reset_required=1` means a force reset destroyed that operator's auth secrets; Borealis blocks normal login until an admin recovery or admin password reset clears the flag.
    - Initial deployment no longer seeds a default admin automatically; bootstrap creates the first administrator after Aegis is configured.
    - `mfa_disabled=0` means MFA is required by default, even before the operator has completed first-time setup.
    - `mfa_secret` remaining empty with `mfa_disabled=0` causes the next successful password login to enter MFA setup immediately.
    - `auth_source='local'` uses Borealis password/passkey auth. `auth_source='directory'` uses an LDAP/AD provider, keeps Borealis TOTP MFA, and blocks local password/passkey management.
    - `directory_disabled=1` disables the JIT cache row and invalidates active sessions through request-time user revalidation.

    #### `directory_providers`
    - Status: Active.
    - Purpose: LDAP, LDAPS, and Active Directory provider configuration.
    - Columns: `id`, `name`, `provider_type`, `enabled`, `priority`, `domain_suffix`, `server_urls_json`, `host_overrides_json`, `use_ldaps`, `tls_required`, `tls_ca_pem`, `base_dn`, `bind_dn`, `bind_password_encrypted`, `user_search_filter`, `username_attribute`, `display_name_attribute`, `email_attribute`, `member_of_attribute`, `group_search_base_dn`, `nested_groups`, `kerberos_realm`, `kerberos_kdc`, `kerberos_keytab_encrypted`, `sync_interval_seconds`, `last_sync_at`, `last_sync_status`, `last_sync_message`, `last_test_at`, `last_test_status`, `last_test_message`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - `name` unique.
    - Index on `enabled, priority`.
    - Used by:
    - Directory Services admin APIs.
    - `/api/auth/login` directory credential-provider routing.
    - Notes:
    - Aegis protects `bind_password_encrypted`; `kerberos_*` columns are retained for legacy schema compatibility.
    - Providers must pass `/api/directory/providers/<id>/test` before enablement.
    - LDAPS is strict by default; optional PEM trust anchors supplement system trust.

    #### `directory_provider_group_mappings`
    - Status: Active.
    - Purpose: Allowed/admin group role mapping for directory-authenticated operators.
    - Columns: `id`, `provider_id`, `group_dn`, `role`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - Unique index on `provider_id, group_dn, role`.
    - Index on `provider_id`.
    - Used by:
    - Directory authentication role assignment and admission checks.
    - Notes:
    - `role='Admin'` grants Borealis Admin. `role='User'` grants Borealis User and acts as allowed-group membership.

    #### `directory_provider_site_mappings`
    - Status: Active.
    - Purpose: Directory user-group to Borealis site-scope mapping.
    - Columns: `id`, `provider_id`, `label`, `group_dns_json`, `site_ids_json`, `position`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - Index on `provider_id, position`.
    - Used by:
    - Directory Services provider editor Site Assignment tab.
    - Directory authentication JIT cache updates that replace `user_site_assignments` for non-admin directory users.
    - Notes:
    - Admin directory users remain globally scoped through role semantics.
    - User directory groups are unioned across matching mapping rows; each matching mapping contributes all configured `site_ids_json` entries.
    - Saving provider site mappings immediately reapplies site scope for cached directory users using their stored `directory_groups_json`; directory login and sync also refresh the assignments.

    #### `user_passkeys`
    - Status: Active.
    - Purpose: Stored WebAuthn passkeys for operator sign-in.
    - Columns: `id`, `user_id`, `credential_id`, `public_key`, `sign_count`, `label`, `transports_json`, `aaguid`, `created_at`, `last_used_at`, `credential_lookup_hmac`, `secret_encrypted`.
    - Constraints and indexes:
    - `id` autoincrement primary key.
    - Unique index on `credential_lookup_hmac`.
    - Used by:
    - Passkey registration, authentication, listing, rename, and delete endpoints.
    - Notes:
    - `label`, `transports_json`, `created_at`, and `last_used_at` stay plaintext so the UI can render passkey inventory quickly after operator login.
    - `credential_lookup_hmac` stores `HMAC-SHA256(app_secret, normalized_credential_id)` so Borealis can locate a passkey without keeping the raw credential id in a unique plaintext index.
    - `secret_encrypted` stores an Aegis envelope containing JSON for `credential_id`, `public_key`, `sign_count`, and `aaguid`.
    - Legacy `credential_id`, `public_key`, `sign_count`, and `aaguid` columns remain for migration compatibility and may be blanked after the passkey has been migrated into `secret_encrypted`.

    #### `github_token`
    - Status: Active.
    - Purpose: Persisted GitHub API token for repo hash checks and integration.
    - Columns: `token`, `reset_required`, `reset_at`.
    - Constraints and indexes:
    - No explicit primary key.
    - Used by:
    - GitHub integration store/load.
    - `/api/github/token` admin endpoint.
    - Notes:
    - Service writes token by deleting all rows then inserting one row.
    - Reads use `SELECT token FROM github_token LIMIT 1` or `SELECT token, reset_required, reset_at FROM github_token LIMIT 1` depending on whether reset-state metadata is needed.
    - Before Aegis setup, a legacy plaintext token may exist and is migrated during setup.
    - After Aegis setup, `token` stores an ASCII `aegis:v1:` envelope, and a locked Engine treats it as unavailable until unlock.
    - After an Aegis force reset, Borealis can preserve a row with `token = NULL`, `reset_required = 1`, and `reset_at` set so the WebUI can warn that the GitHub token must be re-entered.


    ## Assembly Catalog Tables (`assemblies.*`)
    ### Domains and Tables
    - `assemblies.official_assemblies` (`AssemblyDomain.OFFICIAL`)
    - `assemblies.community_assemblies` (`AssemblyDomain.COMMUNITY`)
    - `assemblies.user_created_assemblies` (`AssemblyDomain.USER`)

    Each table has the same schema:

    #### `assemblies.<domain>`
    - Status: Active.
    - Purpose: Assembly summary fields and inline payload JSON.
    - Columns: `assembly_guid`, `display_name`, `summary`, `assembly_type`, `assembly_subtype`, `payload_json`, `source_repo`, `source_path`, `source_version`, `content_hash`, `payload_size_bytes`, `created_at`, `updated_at`.
    - Constraints and indexes:
    - `assembly_guid` primary key.
    - `idx_assemblies_type` on `assembly_type`.
    - Notes:
    - Payload JSON is stored inline in `payload_json`.
    - `assembly_type` is the authoritative routing discriminator for editors and execution pipelines.
    - `metadata_json` and `payload_type` are removed from the active schema.
    - Engine startup validates this schema strictly and fails fast if legacy columns are still present.
    - `source_repo`, `source_path`, and `source_version` track Aurora provenance for official assemblies.
    - `content_hash` stores the Engine-computed canonical SHA-256 used for update detection.
    - Official catalog rows sync from managed Aurora checkout into `assemblies.official_assemblies`; optional bundled snapshots are generated runtime inputs, not committed API source.
    - Deploy-time schema setup and Go API startup both ensure the active `assemblies.*` tables exist before `/api/assemblies`, quick jobs, scheduled jobs, workflows, or watchdog remediation read them.

    ### `assemblies.official_catalog_state`
    - Status: Active.
    - Purpose: Tracks bundled seed state plus the latest Aurora catalog metadata applied to each official assembly GUID.
    - Columns: `assembly_guid`, `bundled_hash`, `remote_hash`, `catalog_hash`, `applied_hash`, `last_applied_source`, `repo_url`, `source_url`, `source_repo`, `source_path`, `source_version`, `last_catalog_sync_at`, `updated_at`.
    - Constraints and indexes:
    - `assembly_guid` primary key.
    - Notes:
    - `catalog_hash` reflects the latest hash seen in the active official catalog source.
    - `applied_hash` reflects the version currently written into `assemblies.official_assemblies`.
    - `last_catalog_sync_at` captures when Borealis last synced catalog metadata for that GUID.

    ## Deprecated and Removed Schema
    ### Removed Tables
    - `enrollment_install_codes` (removed; superseded by `sites.enrollment_code`).
    - `enrollment_install_codes_persistent` (removed; superseded by `sites.enrollment_code`).
    - `payloads` in assembly DBs (removed by migration to consolidated `assemblies` schema).

    ### Auto-Migrated Legacy Columns
    - `sites.enrollment_code_id` is removed by startup rebuild migration.
    - `device_approvals.enrollment_code_id` is removed by startup rebuild migration.
    - `device_filters.scope` and `device_filters.apply_to_all_sites` are removed by startup rebuild migration.

    ### Deprecated API Surface (still present intentionally)
    - `POST /api/admin/enrollment-codes` returns `410` (`legacy_endpoint_removed_use_sites_api`).
    - `DELETE /api/admin/enrollment-codes/<code_id>` returns `410` (`legacy_endpoint_removed_use_sites_api`).

    ### Codex remediation workflow
    1. Reproduce the route or background loop that is suspected of exhausting the pool.
    2. Inspect `pg_stat_activity` and note whether the bad rows are `idle in transaction`, long-lived `active`, or simply a large number of healthy `idle` sessions.
    3. Read the corresponding service code and mark every line between the final SQL statement and `conn.close()`.
    4. Move all non-DB work out of the connection scope unless the logic requires transactional consistency.
    5. For repeated target resolution, build one device snapshot and pass it to downstream helpers instead of refetching inventory.
    6. For repeated integration lookups, add a small in-memory TTL cache rather than doing the lookup on every request.
    7. Re-run the route, verify the behavior, and check `pg_stat_activity` again.
    8. If the route is still heavy, then consider query-count reduction, bulk loading, or schema/index tuning. Do not jump to pool-size changes before the connection lifecycle is clean.
