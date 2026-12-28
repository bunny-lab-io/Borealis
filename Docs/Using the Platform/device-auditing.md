# Device Auditing

Device Auditing is the normal starting point for understanding a managed endpoint. Use it to read current inventory, online state, role health, software, patches, services, sessions, activity history, and device-specific operational tabs.

<figure class="bo-screenshot">
  <img src="../Reference/images/repo_screenshots/Device_List.png" alt="Borealis Device Inventory page" loading="lazy">
  <figcaption>Device Inventory shows managed endpoints, site assignment, status, user, type, and operating system.</figcaption>
</figure>

## Open Device Inventory

1. Open `Inventory > Devices`.
2. Search or filter by hostname, site, connection status, user, type, or operating system.
3. Select a device hostname to open Device Summary.
4. Use saved table views when you need repeatable columns and filters for routine audits.
5. Open `Columns` to add grouped inventory fields or defined Metadata Fields to the table when those values matter for reporting.
6. Select one or more Agent devices, then use `Update Agent` to queue current Engine-built artifact when endpoints need refresh.

## Read Device Summary

Device Summary shows the last reported inventory and available actions for one endpoint. Check the hostname, operating system, Site, Agent health and last contact before acting. A cached inventory can outlive a connection.

- `Device Summary` shows high-level identity, OS, hardware, network, current user, uptime, and description.
- If **Device Auditor** reports a Windows storage timeout, check whether the logical drive inventory completed. Capacity and free space can be current even when disk model or media details are missing. If the drive inventory itself timed out, the previous values can remain visible. Check Agent Health again after the next scheduled audit before relying on the data.
- Storage usage warnings ignore `CD-ROM` drives so optical media does not count as disk pressure.
- `Installed Software` lists installed software and lets you request a fresh inventory on Windows and Linux. Software actions require Windows.
- `Patch Management` shows pending and installed Windows patch inventory and can open Scheduled Job drafts for ad-hoc Windows update installs. It is unavailable on Linux.
- `Services`, `Processes`, `File Management` and `Remote Shell` work on both platforms. `Remote Desktop` requires Windows. Linux has no Windows Registry.
- `Agent Updates` under Backend Tools starts install-equivalent Agent repair and shows live or historical update timeline, status, duration, failure detail, and Scheduled Job links beside full-height history grid.
- `Activity History` shows quick job and automation output tied to the device, with scheduled-job activity names linking back to the job history and task timelines showing start, finish, and compact duration.
- `Watchdogs` shows active incidents, effective watchdog assignments, and device-level suppressions.
- Expanded `Agent Health` stays at the top of the Device Summary sidebar. Open `Agent Connection` for API WebSocket, heartbeat, and secure-tunnel status; open `Roles` for runtime-role status.
- Colored glyphs provide compact health state. Hover any connection or role for curated details and use its copy button, or use the copy button beside `Agent Connection` or `Roles` to copy the full subsection.

## Understand Status

- `Connected` means the Engine saw a recent heartbeat and the site worker reports the Agent management socket is connected.
- `Disconnected` means the Engine saw a recent heartbeat, but the site-worker management connection is not healthy.
- `Offline` means heartbeat age exceeded the online window.
- Agent Health consolidates connection and role state without replacing Device List connection status.
- Stale inventory means the device may be online but a specific role has not published fresh data yet.

!!! tip

    Start with the Device Summary sidebar's Agent Health section before opening logs. Most device-side issues show as stale heartbeat, failed role, missing helper readiness, or offline state.

## Common Checks

- Device missing from normal inventory: verify it is approved and assigned to a site you can see.
- Wrong site: update site assignment from Sites or the device assignment flow.
- Software, patch, service, or process data stale: use the tab refresh action or wait for the next agent poll.
- Current-user automation unavailable: hover `Execution Context: Current User` under Agent Health and check session inventory.

!!! info "Activity needed by running work"

    Clearing activity history, deleting related scheduled history, or purging a device stops if a tracked site-worker operation still lacks its committed completion receipt. The whole deletion rolls back. Wait for completion and retry; a timeout or a displayed success status alone does not release this protection. Do not remove database rows to clear an uncertain operation.

## Update Agent

1. Open `Backend Tools > Agent Updates` from Device Summary.
2. Select `Update Now`.
3. Confirm service interruption. Borealis may restart the Agent and its WireGuard services. On Windows it may also restart UltraVNC. Native RDP stays running unless it needs recovery.
4. Keep Agent Updates open to follow live progress. Selecting historical row loads its timeline; Scheduled Job link opens authoritative run history.

Operator-requested updates perform install-equivalent repair even when installed binary already matches Engine artifact. Device identity, enrollment, trust, and Engine association stay preserved. Hourly checks remain non-disruptive when no newer artifact exists.

??? example "Detailed Codex Breakdown"

    ### API endpoints

    - `GET /api/devices` - device list scoped to operator site access.
    - `GET /api/devices/search?hostname=<query>` - shared hostname search.
    - `GET /api/devices/<guid>` - device summary by GUID.
    - `POST /api/devices/agent-maintenance` - queue current Engine artifact update jobs for selected devices.
    - `GET /api/devices/<guid>/agent-updates?operation_id=<operation-id>&limit=<1-100>` - load site-scoped Agent update history and active operation.
    - `POST /api/agent/update/progress` - accept authenticated Agent progress events and correlate them with Scheduled Job history.
    - `POST /api/devices/<guid>/quarantine` - admin containment action that blocks jobs and remote access without deleting inventory.
    - `POST /api/devices/<guid>/unquarantine` - admin restore action for quarantined devices.
    - `POST /api/devices/<guid>/revoke` - admin trust revocation that blocks token refresh and remote access.
    - `GET /api/device/details/<hostname>` - detailed device payload.
    - `POST /api/agent/heartbeat` - heartbeat, metrics, and metadata sync.
    - `POST /api/agent/status` - startup timeline and role health update.
    - `POST /api/agent/details` - full inventory payload.
    - `GET /api/device/activity/<hostname>` - activity history.
    - `DELETE /api/device/activity/<hostname>` - clear activity history.
    - `GET /api/device/patches/<hostname>` - cached patch inventory for an in-scope device.
    - `POST /api/device/patches/<hostname>/refresh` - request fresh patch inventory over the device SYSTEM socket.
    - `GET /api/device/registry/<hostname>/roots` - Registry Editor roots view.
    - `GET /api/device/registry/<hostname>/children?path=<registry-path>` - Registry Editor key view.

    ### Related documentation

    - [Agent Runtime](../Reference/Core%20Runtimes/agent-runtime.md)
    - [Database Reference](../Reference/Data%20and%20Schema/db-reference.md)
    - [API Reference](../Reference/Data%20and%20Schema/api-reference.md)
    - [Security Whitepaper](../Reference/security-whitepaper.md)

    ### Source map

    - Device APIs: `Data/Engine/Containers/api-backend/cmd/api-backend/devices.go` and related `device_*` Go files.
    - Device List UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Device_List.jsx`
    - Device Summary UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Device_Summary.jsx`
    - Agent Updates UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Agent_Updates.jsx`
    - Registry Editor UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Remote_Registry_Editor.jsx`
    - Patch Management tab UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Patch_Management.jsx`
    - Agent Health UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Agent_Health.jsx`
    - Agent Health sidebar and tooltip UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Agent_Startup_Flow.jsx` and `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Device_Summary.jsx`
    - Agent audit role: `Data/Agent/internal/roles/device_audit/`
    - Agent patch role: `Data/Agent/internal/roles/patch_management/`

    ### Runtime behavior

    - Windows storage collection runs under the existing 15-second command deadline. PowerShell writes a complete logical-drive array before querying partition and media metadata. It queries partitions for the relevant drive letters together and requests physical disks at most once. A failed second stage preserves the first record and reports partial health. A missing or malformed first record cannot replace existing capacity information. The runtime shares one inventory collection across overlapping periodic and WireGuard heartbeats. A cancelled waiter can leave independently. If the collecting heartbeat expires, the next live caller can collect immediately. A completed audit, including a partial result with a storage warning, remains visible for the normal five-minute cache interval.

    - Device Summary uses the selected Agent OS to enable Windows tools. A direct registry or patch link on another platform renders an explanation without mounting the tool. Desktop navigation reuses a matching device selection. A direct link resolves the target before the viewer reads sessions or credentials. These presentation checks do not grant access or replace Site and execution ownership checks.

    - `worker_operation_activity_deletion.go` locks the exact targeted activity IDs before validating private execution custody. Device history clearing, scheduled activity deletion and device purge share this guard; unresolved or malformed bindings roll back the caller transaction. Valid committed receipt tombstones may be deleted. A lost Agent commit acknowledgement followed by explicit terminal-history deletion can leave its local receipt pending because missing history cannot prove the original digest; it never authorizes re-execution. `parseActivityMetadata` excludes private worker correlation from public activity payloads.

    - Device List status is derived from `devices.last_seen` plus the site-worker Agent socket registry exposed through `/api/devices` as `agent_socket`.
    - Bulk `Update Agent` posts selected Agent GUIDs to `/api/devices/agent-maintenance` with `action=update_now`, which creates `agent_maintenance` scheduled-job history and site-worker work items.
    - The Site Worker sends `agent_maintenance_request` with the original operation ID, device GUID and job/run IDs. The request uses the same durable Agent update lifecycle after restart. An update already in progress must not start again. Check the [Agent runtime](../Reference/Core%20Runtimes/agent-runtime.md) for terminal custody and [Sites](sites.md) for the matched enrollment artifact.
    - Canonical Agent Updates URL is `?tab=remote_ops&view=agent_updates`; `operation_id` deep-links one operation and is removed when operator leaves that workspace.
    - Agent update progress emits `agent_update_progress_changed` through Go SSE. UI refetches on matching device events and retains active/idle polling fallback.
    - `GET /api/devices` enriches device rows by fetching each visible site worker's `/agents` snapshot once with an Engine-signed, ten-second inventory token for that site and worker. Clustered requests also name the published Pod UID. The Engine checks the returned site and worker before matching system sockets by hostname, Agent ID, or GUID.
    - Site List drilldowns use `/devices?site=<site_id>&status=<connected|disconnected|offline>`; Device List normalizes those status tokens to `Connected`, `Disconnected`, or `Offline`.
    - Heartbeat-only online state without a confirmed Agent socket renders as `Disconnected`, not `Connected`.
    - Device Summary Agent Health merges the Agent-reported Engine Socket role into `API Websocket Connection` and the Agent-reported WireGuard role into `Secure Tunnel`; those two signals do not repeat under `Roles`.
    - Secure Tunnel detail includes virtual IP, tunnel ID, and Agent ID as connection context rather than presenting identifiers as separate health checks.
    - Heavy inventory lands through `/api/agent/details`; heartbeat carries lightweight metrics and metadata deltas.
    - Session inventory includes helper readiness fields so current-user execution can distinguish a logged-in user from a helper-ready session.
    - Software data is stored both in `devices.software` for UI detail and `device_software_inventory` for reliable filter matching.
    - Patch data is normalized into `device_patch_inventory`; non-patch details payloads preserve existing patch rows.
    - Device-level patch install actions open Scheduled Job drafts with `job_kind=patch_install`; the scheduler handles target history, execution, stdout/stderr capture, and timeout state.
    - Shell and Remote Desktop activity must retain the hostname spelling from authenticated Agent registration. The Site Worker uses a lowercase key for socket routing and inventory. Writing that key to `activity_history` instead can hide sessions from the exact hostname query. Compare the activity ID and stored hostname with the enrolled device before diagnosing missing execution or retrying. Earlier records keep their original spelling.
    - Scheduled activity rows carry `metadata.scheduled_job_id`; the activity API enriches rows with `scheduled_job_name`, and `Activity_History.jsx` links those rows to `/jobs/<job_id>?tab=job_history`. The Activity column sizes from the widest activity name within a 220-360px bound, row-spans adjacent rows from the same scheduled job occurrence, and reserves a compact 64px lane for Borealis-blue bezier connectors from the rendered activity label edge. Full labels remain available through the Activity tooltip, and the final output column absorbs spare grid width. Activity History regroups AG Grid's sorted row nodes by `activity_group_key` after active column sorting so one activity remains one contiguous row-spanned block. The timeline renderer hides queue lane noise and combines started, finished, and compact duration data into one live-updating column for running activity. While running rows are visible, Activity History polls periodically to reconcile terminal or deleted rows that are changed from another page. Deleting a scheduled job or clearing/redeploying scheduled run records removes the linked `engine.activity_history` rows so stale running timers leave the device Activity History page.
