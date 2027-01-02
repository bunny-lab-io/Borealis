# Engine Maintenance Commands
Use service-scoped commands when troubleshooting one Engine component without redeploying the full Borealis stack.

!!! info "When to use these"
    These commands are useful after config edits, WebUI rebuilds, Traefik routing changes, or WireGuard tunnel issues. Use the same `--network-mode` value used during install. Run with `sudo` unless the shell user can access `/var/run/docker.sock`. Use the normal Engine update path when you want to pull and redeploy the entire platform.

```sh
# Restart the API backend workload.
sudo bash Engine.sh --network-mode local --service api-backend restart

# Restart the WebUI frontend workload without rebuilding its image.
sudo bash Engine.sh --network-mode local --service webui-frontend restart

# Rebuild the WebUI frontend workload in production mode.
sudo bash Engine.sh --network-mode local --service webui-frontend rebuild prod

# Rebuild development WebUI on a standalone Engine only.
sudo bash Engine.sh --network-mode local --service webui-frontend rebuild dev

# Reload Traefik edge configuration.
sudo bash Engine.sh --network-mode local --service traefik-edge reload

# Reconcile WireGuard tunnel state to fix agent tunnel connections.
sudo bash Engine.sh --network-mode local --service wireguard-tunnel reconcile
```

!!! warning "Service commands are targeted"
    A service command only touches the named component. If multiple services changed, run the normal deployment command from [Updating the Engine](updating-the-engine.md).

    Clustered release, node, PostgreSQL, membership, and HMR maintenance belongs in [Cluster Management](managing-engine-clusters.md). Direct production deploy is blocked while cluster mode is active.

!!! tip "WebUI HMR"
    Use [WebUI HMR Development](webui-hmr-development.md) for standalone frontend edit loops. Enabled clusters reject dev service commands, including restart/reload; existing isolation recovery stays available through Cluster Management. `webui-frontend rebuild dev` syncs staged WebUI source into the runtime HMR copy and reconciles only the WebUI workload when WebUI inputs changed.

## Recover a stopped API after an interrupted first conversion

Use this only when the first Enable Cluster operation failed before the database dump, leaving just the original API at zero replicas. Keep conversion stopped. Confirm there is one original Engine, no remaining action, a verified off-host restore of the standalone database and an empty CNPG application database. Compare the running installation with the pre-conversion record, including the API image, bridge configuration, Deployment UID and PostgreSQL system identifier.

From the original installation root, use the reviewed recovery helper from a corrected source checkout. For an older installation, supply the helper separately without changing installed release files. Set the four shell variables from the verified helper path and your independent records.

```sh
sudo python3 -IB "$helper" recover-api "$failed_operation" "$api_deployment_uid" "$database_system_id" check
# Only after the check passes and the outage is still confined to the API.
sudo python3 -IB "$helper" recover-api "$failed_operation" "$api_deployment_uid" "$database_system_id" restore
```

The helper checks again and conditionally restores the original single replica. Confirm login, Site data, database routing and the unchanged failed operation. If any result is uncertain, inspect the live Deployment and endpoints before further action. Do not replay conversion, remove completed Pods or restore an empty pre-import backup.

## Recover an interrupted conversion before the first scale

If the first conversion stopped before **any** writer changed, wait for the original Engine, database and services to recover. Confirm that the conversion failed and the original action finished. On a corrected installation, have an administrator retry that same operation through the cluster operation API. Borealis checks the original writer counts, ownership, routing and empty destination before accepting the previous shutdown intent.

For an older installation that cannot reconcile the previous attempt, keep other administration paused. Confirm a verified off-host restore, the original standalone PostgreSQL system identifier and a single failed first attempt. Preserve the original writer receipt off-host and compute its SHA-256 there. Use a reviewed copy of the corrected helper separately from the installed files. From the original installation root, supply the failed operation ID, database identifier and retained receipt digest.

```sh
sudo python3 -IB "$helper" reconcile-drain "$failed_operation" "$database_system_id" "$writer_sha256" check
# Only with the same failed operation, evidence and exclusive access.
sudo python3 -IB "$helper" reconcile-drain "$failed_operation" "$database_system_id" "$writer_sha256" settle
```

Verify the local receipt now records restored writers and the operation still shows failed. Use the administrator retry for that operation only. Some versions show no Retry button for conversion in Cluster Events. If the command result is unclear, read back both records before continuing.

!!! warning
    Stop if the database route, ownership or replica generation changed, any writer is unready, a Site Worker was present, or a dump or import might have started. Preserve the receipt and investigate the actual state. Never edit an operation, discard migration files or start a second conversion to clear this condition.

## Restart an Engine

| Situation | What to do |
| --- | --- |
| Routine standalone reboot | Pause new work, let active jobs finish and restart the operating system normally. Wait for storage and PostgreSQL to return. Unlock Aegis and verify sign-in and Agent check-ins. |
| One member of a healthy three-Engine cluster | Use **Maintenance Mode** in Cluster Management. Wait for the drain and verify both survivors before rebooting. Check the returning Engine’s identity and health before exiting maintenance. |
| Whole-installation checkpoint | Save the [console checklist](managing-engine-clusters.md#prepare-for-a-planned-shutdown) off the cluster. Keep power on until both the observer and external checks pass. Use [resume or cancel](managing-engine-clusters.md#resume-or-cancel-a-planned-shutdown) to restore service. |

If only two voters remain, keep both online. A service restart cannot replace a coordinated checkpoint.

## Rebuild and Publish Agent Binaries

Use Agent binary redeployment after changing checked-out `Data/Agent` source. Command compiles Windows and Linux Agents, atomically publishes current Engine-hosted artifact, verifies running API can read it, then replaces active site workers still using older site-worker image.

```sh
cd /opt/Borealis
bash Engine.sh --redeploy-agent-binaries
```

Command elevates through `sudo` when current shell is not root. It reads existing Engine mode and network profile, so no `--network-mode` value is needed.

CLI reports build, artifact ID, scheduler drain, every candidate worker, Service cutover, health result, and old-worker retirement. Worker replacement uses this order:

1. Wait for running scheduler work to finish, then pause scheduler reconciliation.
2. Start every outdated candidate while old workers stay live.
3. Require Kubernetes readiness plus direct site-worker `/health` response.
4. Switch stable per-site ClusterIP Service to candidate.
5. Require EndpointSlice convergence plus HTTP health through Service.
6. Update paused scheduler to new desired worker image.
7. Remove old workers, verify replacement scheduler registrations remain active, restore scheduler, and finalize image manifest.

Traefik dynamic routes keep same ClusterIP target. No Traefik reload or route-file rewrite occurs during cutover.

!!! warning "Safe stopping points"
    Failure before scheduler image commit restores old Service selectors, removes candidates, and resumes old scheduler. Failure after commit keeps validated candidates live and resumes scheduler only when Deployment already names new desired image. Read `Engine/Deploy/build.log` before manual recovery.

!!! info "Install delivery"
    Agent ZIP lives in API cache, not inside site worker. Running API hot-loads `agent_artifact.json` from mounted Engine state. Publishing removes retired per-channel metadata and artifacts named by that metadata. Worker rotation synchronizes site-worker runtime image and proves routing; it does not require API or full Engine redeploy.

!!! warning "Repository binary history cleanup"
    `Data/Agent/dist/` is generated output and should not stay in future commits. Removing older binary blobs from Git history requires coordinated repository maintenance, not a normal Engine deploy. Do this only after open PRs are merged or rebased, protected branches are ready for a force-push window, and operators know they must refresh local clones.

    ```sh
    # Install git-filter-repo if it is not already available.
    python3 -m pip install --user git-filter-repo

    # Run from a fresh clone or maintenance clone.
    git filter-repo \
      --path Data/Agent/dist/windows-amd64/Agent.exe \
      --path Data/Agent/dist/linux-amd64/Agent \
      --invert-paths

    # Push rewritten refs only during an approved maintenance window.
    git push --force-with-lease origin main
    git push --force-with-lease --tags origin
    ```

??? example "Detailed Codex Breakdown"

    `Data/Engine/K3s/cluster/conversion_writers.py` provides the one-time pre-dump API repair. The narrow legacy case requires the initial applied single-replica template, one scale to zero, the failed original action and an idle standalone database. It does not resume the operation or change its history.

    Submit `POST /api/server/cluster/operations/{id}/retry` once with the original failed conversion UUID and `{"confirmation":"RETRY OPERATION"}` in an authenticated administrator session. Reconcile a lost response against the current operation and attempt in Cluster Events. A queued attempt still needs fresh preflight and writer checks.

    The separate `reconcile-drain` mode takes the same nonblocking writer lock as conversion, binds the local receipt to the retained bytes and first failed action, and checks the disabled cluster with no active operation, unresolved work or prepared transaction. Only the unchanged pre-dump case can transition the local writer phase to `restored`. It never scales, imports, switches routes, changes database history or retries an action.

    ### Related documentation

    - [Updating the Engine](updating-the-engine.md)
    - [Managing Engine Clusters](managing-engine-clusters.md)
    - [WebUI HMR Development](webui-hmr-development.md)
    - [Engine Runtime](../Reference/Core%20Runtimes/engine-runtime.md)
    - [Docker Stack Breakdown](../Reference/Core%20Runtimes/Stack_Breakdown.md)

    ### Runtime behavior

    On an authorized remote installation, the standalone production redeploy entry point is `bash /opt/Borealis/Engine.sh deploy prod` with the documented network settings. For a direct Agent Go rebuild the entry point is `bash /opt/Borealis/Data/Agent/build-agent.sh`. Distinguish a binary rebuild from publication. Clustered Engines require the managed update procedure. See [Engine deployment](deploying-the-engine.md) and [Engine updates](updating-the-engine.md).

    - Service-scoped commands go through `Engine.sh` so K3s reconciliation, retired Compose manifest state, env loading, and service role detection remain consistent.
    - `borealis-node-manager bootstrap-session` belongs to the internal [fixed SSH bootstrap session](managing-engine-clusters.md#fixed-ssh-bootstrap-session). The existing Engine streams the verified helper and owns its bounded protocol. Additional-node operators do not invoke this command or install scripts locally.
    - `api-backend restart` is enough for most backend-only config and code reload checks after a container image already exists.
    - `webui-frontend restart` restarts the K3s WebUI Deployment without rebuilding image layers.
    - `webui-frontend rebuild prod` rebuilds the production WebUI image and reconciles the K3s WebUI workload.
    - `webui-frontend rebuild dev` syncs staged WebUI source, rebuilds the development image, and keeps Vite/HMR behavior available in the K3s WebUI workload.
    - `wireguard-tunnel reconcile` runs through the K3s tunnel pod and repairs Engine-side tunnel state without requiring a full stack redeploy.
    - `--redeploy-agent-binaries` builds `Data/Agent` through `Data/Agent/build-agent.sh`, packages cache atomically, verifies API hostPath visibility, builds/imports current site-worker image, drains active scheduler work, pauses scheduler, and performs readiness-first ClusterIP selector cutovers for outdated workers.
    - After cluster reduction, Agent redeployment uses the admitted Engine scheduler set. A drained member still participates even with zero replicas. The selector ignores a removed Engine’s retained template only when the controller has observed its current generation, every replica count is zero and no scheduler Pod remains there. A conflicting live image, uncertain ownership or a terminating predecessor blocks the change. Check membership and rollout status before retrying. Never scale a retired scheduler up to clear an image mismatch.
    - Agent binary redeploy allows old and new immutable site-worker images during preparation. After successful cutover, operator allowlist returns to new image only.
    - Candidate workers get HTTP readiness/liveness probes against `/health`. Old worker pods remain intact until every candidate passes direct and post-Service checks. Candidate heartbeat owns worker and route rows by container incarnation, preventing delayed old-worker exit from retiring replacement state.
    - Pre-commit exit trap restores old selectors and scheduler. Once paused scheduler desired image changes, recovery keeps new traffic path instead of attempting unsafe mixed-image rollback.
    - History cleanup is intentionally manual. Codex must not run `git filter-repo`, force-push rewritten refs, or remove branch history unless the operator explicitly approves that maintenance window.
