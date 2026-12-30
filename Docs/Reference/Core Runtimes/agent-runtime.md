# Agent Runtime

Describe the Borealis agent runtime, its roles, service modes, and how it communicates with the Engine.

## Runtime Summary
- Main entry: `Data/Agent/cmd/agent` builds one Go runtime binary named `Agent.exe` on Windows and `Agent` on Linux.
- Service modes: SYSTEM/root plus same-binary helper mode. Windows CURRENTUSER tracks long-lived helper sentinels per active desktop session and executes signed quick jobs through SYSTEM-brokered `CreateProcessAsUser`. Linux CURRENTUSER reports unsupported until ported.
- Role system: compiled Go role registry under `Data/Agent/internal/roles`.
- Networking: SYSTEM/root runtime owns REST to Engine APIs plus the single Socket.IO connection.
- Security: Ed25519 identity keys, public CA or Borealis local CA + hostname validation for the Engine FQDN, signed script payloads, and `agent.json` token/key storage.

## Role Catalog (Go v1)
- `internal/roles/system_context` - SYSTEM/root quick-job router and script execution for signed `quick_job_run` payloads.
- `internal/roles/current_user` - Windows CURRENTUSER helper sentinel broker, active-session health, direct signed quick-job execution for active user sessions, and Windows tray/status UI. Linux CURRENTUSER reports unsupported in first PR.
- `internal/roles/device_audit` - core CPU, memory, storage media type, removable media, network link speed, OS/build, hardware model/serial with motherboard serial fallback, last reboot, internal IP, device type, uptime, and last-user inventory published through heartbeat payloads.
- `internal/roles/file_management` - SYSTEM/root file-management browse, upload-conflict preflight, lightweight text editing, copy/cut/paste mutations, delete, mkdir, rename, move, upload pull, and download artifact transfer.
- `internal/roles/patch_management` - SYSTEM Windows pending Windows Update Agent inventory, installed KB history, `Get-HotFix` inventory, scheduler-driven WUA install requests, policy enforcement requests, reboot requests, refresh requests, and unsupported status on non-Windows agents.
- `internal/roles/process_management` - SYSTEM/root live process snapshots, parent/child metadata, cache reuse, and operator-triggered process termination for the Device Summary `Processes` tab.
- `internal/roles/registry_management` - SYSTEM Windows registry browse, key create/rename/delete, value create/update/delete, and unsupported status on non-Windows agents.
- `internal/roles/service_management` - SYSTEM/root service inventory publishing plus operator-triggered start, stop, and restart through `service_control_action`.
- `internal/roles/software_management` - SYSTEM/root Windows installed-app inventory with cached icon payloads, Linux dpkg, RPM and pacman inventory, refresh requests on both platforms and Windows post-uninstall inventory refresh through the SYSTEM quick-job lane. Linux package modification and patching are outside this release.
- `internal/roles/wireguard_tunnel` - SYSTEM/root persistent WireGuard reverse tunnel lifecycle, Engine `/api/agent/vpn/ensure` polling, `vpn_tunnel_start` handling, Windows tunnel-service apply, Linux `wg-quick` apply with missing-tool and endpoint-path recovery, handshake-aware health, and `/api/agent/vpn/ready` reporting.
- `internal/roles/remote_shell` - SYSTEM/root WireGuard-scoped TCP shell listener for Engine `vpn_shell_*` bridge traffic, using PowerShell on Windows and Bash/sh on Linux.
- `internal/roles/vnc` - Windows UltraVNC always-on lifecycle, runtime credential broker, Engine `/api/agent/vnc/ensure` bootstrap, Socket.IO credential/start events, firewall scope, and listener readiness reporting. Linux VNC reports unsupported.
- `internal/roles/rdp` - Windows native Remote Desktop lifecycle, Engine `/api/agent/rdp/ensure` bootstrap, `rdp_start` readiness events, WireGuard-scoped firewall rule, and `TermService` listener health. Linux RDP reports unsupported.
- Pending ports are tracked in `Data/Agent/Golang_Agent_Migration.md`; Linux current-user/tray UI remains pending.

## Agent Settings and Storage
- Installed configuration file: `agent.json` beside `Agent.exe`.
- WireGuard runtime configuration file: `wireguard.conf` beside `Agent.exe`/`Agent`, generated from Engine tunnel material.
- Startup cleanup removes `Temp` under the Agent install root so onboarding payload/state files do not persist after service start.
- `agent.json` stores `schema_version`, `server_url`, optional `server_ip_fallback`, `enrollment_code`, `agent.guid`, `agent.agent_id`, `agent.installed_build_id`, `agent.log_retention_days`, `agent.state`, `agent.liveness`, `agent.dependency_state`, Ed25519 keys, access/refresh tokens, optional Internal-Only Engine CA PEM, and Engine script-signing trust material.
- `metadata-queue.json` sits beside `agent.json` only while local CLI metadata updates are pending. It stores queued field updates as base64 `value`, `modified_at`, and `source`; Engine acknowledgement removes delivered entries.
- Windows protection: ACL hardening is deferred in the current Go migration branch; files inherit permissions from `C:\Borealis`.
- Linux protection: root-owned `0600` file with `0700` parent directory.
- Writes are atomic temp-write + rename and serialized across processes through a sibling `agent.json.lock` file. Each write increments `agent.state.revision` and stamps `agent.state.writer` plus `agent.state.last_write_at` so stale writer/debug cases are visible.
- Successful heartbeats clean stale atomic-write temp files such as `.config-*.tmp` from the Agent install root after they are older than one hour.

## Execution Journal

Tracked site-worker operations keep `worker-operations.json` beside `agent.json`. Preserve this file through restarts and upgrades. It records execution intent before work starts and retains completed output until the Engine confirms its durable receipt. Reconnecting and periodic five-second delivery retry that receipt; neither reruns uncertain work. Supported uploads and downloads use this same journal. Progress reaching completion or a cancellation acknowledgement does not prove their work and streams have closed.

An unavailable, corrupt or full journal blocks tracked work. First open creates a missing journal; recreating it cannot reacquire an earlier Engine execution grant or clear Engine-side ownership and can strand completion evidence. Resolve the original operation before resubmitting commands. Passive connection and health reporting remain separate from active-work admission.

!!! warning "Reusing a device after retiring an Engine"
    A device can report online while refusing work if its journal belongs to a previous enrollment. The same server name can refer to a different installation. Compare the enrollment identities and check the old Engine’s activity records before taking action.

    If the old enrollment is permanently retired, stop new dispatch and account for every outstanding operation. Treat a grant without a completion receipt as an unknown outcome. Never replay it to find out what happened. Obtain explicit approval before separating the records. Stop only the Agent, confirm no work is running, and move the intact old journal to a private archive accessible only to the service administrator. Verify the archived copy byte for byte. Leave the current enrollment in place. Restart the Agent and verify the new journal identity, a fresh inventory and a read-only operation.

    Keep the original journal in place for an ordinary restart, upgrade, failover or recovery of the same enrollment. If you cannot establish which installation owns the journal, preserve it and investigate before resuming work.

## Linux WireGuard Dependency

Linux agents require the `wireguard-tools` package for `wg` and `wg-quick`. When either command is missing, the root Agent installs `wireguard-tools` through the first available supported package manager (`dnf`, `apt-get`, `yum`, `zypper`, `apk`, or `pacman`), re-detects both commands, then resumes tunnel setup. [Rocky Linux 10 provides this package in AppStream](https://download.rockylinux.org/pub/rocky/10/AppStream/x86_64/os/Packages/w/).

If the configured repository is unavailable or excludes `wireguard-tools`, the WireGuard role remains `Recovering` and reports the package-manager error. Automatic install attempts are limited to once every 15 minutes. A manual package install is detected on the next ensure cycle without waiting for that cooldown.

Linux WireGuard health requires a recent peer handshake. Check host firewall policy separately if [Remote Shell](../../Using%20the%20Platform/remote-shell.md) times out on a healthy tunnel. Agent tries Engine FQDN endpoint first. When that interface produces no handshake, Agent tries private Engine host endpoint supplied by authenticated tunnel session. This supports Engine-hosted devices that cannot reach UDP forwarding through their own public address. Agent restores primary configuration and reports recovery error if neither path handshakes.

## Troubleshoot Agent Token Rejections

A site-worker `invalid_token` entry means that one socket presented an access token the current Engine identity could not verify. It does not prove every enrolled Agent is failing. Compare the GUID embedded in that entry's Agent ID with **Devices**, then check the device's latest heartbeat and **System Heartbeat** role.

- A current device whose heartbeat advances and whose Engine Socket.IO control channel is connected is authenticated. Investigate any remaining script failure separately because Agent JWT trust and script-signing trust use different keys.
- A rejected GUID absent from **Devices** is an orphaned or retired Agent installation, not a connected managed device. Stop or uninstall that old installation, or intentionally deploy it again with a new enrollment code. Do not rotate Engine identity or reset current devices to silence its retries.
- A current device with a stale heartbeat needs its local `Logs/Agent/agent.log` checked for token-refresh response, clock, Engine URL, and certificate errors. Preserve `agent.json`; use the normal redeploy/enrollment path instead of editing token fields by hand.

After shared-identity repair, an enrolled Agent with a valid refresh token should receive an access token signed by the retained Engine identity on its next refresh. Confirm both a new refresh and a connected socket before treating recovery as complete.

## Agent CLI Flags

Use [Agent CLI Flags](agent-cli-flags.md) for Windows `Agent.exe` and Linux `Agent` command-line arguments, including install and re-deploy inputs, metadata field get/set, update checks, service repair/removal, watchdog checks, validation, and internal helper modes.

??? example "Detailed Codex Breakdown"

    ### API endpoints (Engine-facing)

    - `POST /api/agent/enroll/request` (No Authentication) - start enrollment.
    - `POST /api/agent/enroll/poll` (No Authentication) - finalize enrollment after approval.
    - `POST /api/agent/token/refresh` (Refresh Token) - mint a new access token.
    - `POST /api/agent/heartbeat` (Device Authenticated) - heartbeat, metrics, and Agent Metadata Field sync.
    - `GET /api/agent/metadata/<field_number>` (Device Authenticated) - read one decoded Engine metadata field for local Agent CLI.
    - `POST /api/agent/status` (Device Authenticated) - startup phase, boot ID, milestone timeline, and last-error telemetry for `system:system_heartbeat`.
    - `POST /api/agent/details` (Device Authenticated) - hardware, inventory, and cached service payloads.
    - `POST /api/agent/script/request` (Device Authenticated) - request work or receive idle signal.
    - `POST /api/agent/vpn/ensure` (Device Authenticated) - persistent WireGuard tunnel bootstrap.
    - `POST /api/agent/vpn/ready` (Device Authenticated) - tunnel readiness after configuration and service setup, with Windows firewall reconciliation or a fresh Linux peer handshake. Linux readiness does not test inbound TCP reachability.
    - `POST /api/agent/vnc/ensure` (Device Authenticated) - advertise VNC readiness and reconcile always-on VNC state without returning the VNC password.
    - `POST /api/agent/rdp/ensure` (Device Authenticated) - return WireGuard firewall scope and reconcile native Windows RDP readiness without returning login credentials.
    - `GET /api/agent/files/transfers/<transfer_id>/upload-item/<item_id>` (Device Authenticated) - fetch one Engine-staged upload item for the File Management role.
    - `GET /api/agent/files/transfers/<transfer_id>/status` (Device Authenticated) - fetch one File Management transfer control snapshot so the agent can honor cancel requests mid-transfer.
    - `POST /api/agent/files/transfers/<transfer_id>/progress` (Device Authenticated) - update Engine-side File Management transfer progress.
    - `POST /api/agent/files/transfers/<transfer_id>/content` (Device Authenticated) - upload a completed File Management download artifact back to the Engine.
    - `POST /api/agent/patches/install-progress` (Device Authenticated) - update Engine-side scheduled patch install progress for the current device/run.

    ### Related documentation

    - [Agent CLI Flags](agent-cli-flags.md)
    - [Security Whitepaper](../../Reference/security-whitepaper.md)
    - [Device Auditing](../../Using%20the%20Platform/device-auditing.md)
    - [Remote Shell](../../Using%20the%20Platform/remote-shell.md)

    ### Source vs runtime
    - Edit only in `Data/Agent/`.
- Windows installed runtime is `C:\Borealis\Agent.exe` plus `C:\Borealis\agent.json`, managed by the native `BorealisAgent` Windows service. Fresh bootstrap from an operator-downloaded `Agent.exe` stages the runtime copy. Re-deploy with install inputs stops Borealis-managed services, scheduled tasks, and processes, preserves existing `agent.json` identity/trust state, replaces `Agent.exe`, and restarts the Agent service. Providing a new enrollment code clears cached Agent auth tokens and remote-ops route state so cross-Engine or cross-site re-enrollment cannot keep using stale socket routing. If the old binary is still locked, bootstrap leaves a verified `.redeploy` binary and starts a deferred replacement loop that stops the old process, moves the new binary into place, and restarts the service.
    - Linux installed runtime is a single compiled `Agent` binary managed by systemd. Fresh execution from an operator-downloaded binary with both `--server-url` and `--site-enrollment-code` self-stages into `/opt/Borealis/Agent/Agent`, writes or updates `agent.json`, and installs the service plus updater and watchdog timers. Re-deploy with install inputs stops Borealis-managed systemd units and the WireGuard interface, preserves existing `agent.json` identity/trust state, replaces the runtime binary, and restarts the Agent service.
    - Go Agent updates use current Engine artifact and local `--update-check` path.

    ### Token-rejection debug flow

    - Site-worker `invalid_token` is emitted before database device lookup when JWT signature decoding fails. Treat the presented Agent ID as untrusted diagnostic text; normalize its GUID and compare it with `engine.devices` and `engine.refresh_tokens` before assigning current-device impact.
    - A current device needs fresh `devices.last_seen`, an active unrevoked refresh-token row with advancing `last_used_at`, and `system:system_heartbeat` details showing `socket_state=connected`. These independent observations distinguish a working managed Agent from repeated connections by an old installation no longer represented in Engine state.
    - Shared Engine identity repair preserves refresh-token rows. Current Go Agents proactively refresh within one minute of access-token expiry and persist the replacement token atomically. An Agent absent from both tables cannot recover through token refresh; use explicit enrollment or remove that retired runtime.
    - Script-signing trust remains separate. Successful JWT refresh and socket registration do not prove the Agent's persisted `trust.server_signing_key_spki_b64` accepts current Engine script signatures. Verify one benign signed operation before completing shared-identity qualification.

    ### Service modes and context
    - Service mode is used for elevated tasks (Windows service runtime, support scheduled tasks, VPN, system scripts).
    - The SYSTEM runtime is the only Borealis process that authenticates to the Engine, enrolls, refreshes tokens, or opens a Socket.IO connection.
    - Interactive user quick jobs now run through the SYSTEM broker by launching signed PowerShell/Batch payloads into active Windows user sessions. Same-binary helper sentinels run in active desktop sessions so role health can report ready helper sessions without exposing Engine tokens to user context.
    - Direct Session 0 UI is not supported; Borealis keeps the Engine-facing socket in SYSTEM and bridges into desktop sessions when current-user interaction is required.
    - Windows same-binary helpers host the Borealis tray icon. The right-click menu shows each role as `Role Name: Healthy` or `Role Name: Unhealthy`, plus `Restart Agent` and `Check For Updates`; it does not open a local webpage or expose diagnostics/Engine links. Remote access remains silent in this first UI version; the UI does not add remote-session banners, notifications, or consent prompts.
    - The agent still labels Engine traffic with `X-Borealis-Agent-Context`, but the supported Windows service path no longer relies on a standalone CURRENTUSER Engine identity.
    - Headless Linux agents without an active graphical desktop report desktop-only health surfaces as `No Desktop Environment Active` instead of unhealthy/recovering. This applies to Current User Context helper dispatch and UI-side UltraVNC presentation so server-class Linux hosts do not look broken for missing desktop roles.

    ### Role discovery and extension
    - Go roles are compiled under `Data/Agent/internal/roles`.
    - Add new role packages to the explicit registry in `cmd/agent`/runtime wiring instead of relying on dynamic Python module discovery.
    - Add regression coverage under package-local Go `*_test.go` files and run the lane through `Data/Agent/Unit_Tests/Agent_Unit_Tests.sh` or `Data/Agent/Unit_Tests/Agent_Unit_Tests.ps1`.

    ### Networking and authentication
    - All REST calls flow through the Go auth client in `Data/Agent/internal/auth`.
    - Internal-Only agents can persist `server_ip_fallback` as a bare IP route hint. Windows and Linux REST, update, file-transfer, software-override, and Socket.IO connections first try the Engine FQDN normally; if that TCP dial fails, the Agent dials the fallback IP while keeping the FQDN as HTTP host, TLS SNI, and certificate hostname. A successful TCP dial followed by a TLS failure does not enter the fallback in `internal/auth/client.go`. A bootstrap download likewise stops on TLS failure. See [Site enrollment](../../Using%20the%20Platform/sites.md#create-site).
    - Engine `/api/agent/vpn/ensure` responses can include `fallback_endpoint` for Linux WireGuard in every network mode. Agent validates it as a non-loopback IP using same UDP port as primary endpoint. It applies primary endpoint first, waits up to eight seconds for fresh handshake, then applies fallback. Readiness reporting, live-session reuse, and Healthy role status require recent Linux peer handshake; interface presence alone is insufficient.
    - `EnsureAuthenticated` handles identity generation, enrollment, approval polling, and token refresh.
    - During disaster-recovery restore, an already-enrolled Agent may temporarily reach a blank Engine before the backup import restores device trust. `invalid_refresh_token` and `device_not_found` refresh responses are treated as recoverable in that window, so the Agent preserves its existing refresh token and retries. Explicit revoke, purge, token expiry, fingerprint mismatch, and token-version mismatch still clear local token state.
    - Socket.IO is used by the SYSTEM runtime for:
      - `quick_job_run` dispatch (system jobs plus broker-backed current-user jobs).
      - `file_management_request` browse, upload-conflict preflight, lightweight text-edit, copy/cut/paste mutate, and transfer orchestration for the Device Summary `File Management` tab.
      - `process_management_request` live process snapshots and process termination for the Device Summary `Processes` tab.
      - `registry_management_request` Windows registry browse and mutation for the Device Summary `Registry` tab.
      - `service_control_action` start, stop, and restart requests for services discovered by the Service Management role.
      - `patch_inventory_refresh_request` operator-triggered Windows patch inventory refresh.
      - `patch_install_request` scheduled Windows Update Agent install for one matched pending update.
      - `patch_policy_enforcement_request` reversible Windows Update policy enforcement for managed, frozen, or unmanaged Patch Management modes.
      - `patch_reboot_request` scheduled Windows reboot after policy-approved patching, with logged-in-user skip by default.
      - `software_inventory_refresh_request` operator-triggered software inventory refresh after icon/override or software action changes.
      - `vpn_tunnel_start` (WireGuard lifecycle; tunnels are persistent and ignore stop events).
      - `vnc_start`, `vnc_stop`, `vnc_refresh`, and `vnc_credential_request` for Windows UltraVNC lifecycle and runtime password delivery.
      - `rdp_start` for native Windows Remote Desktop service and listener readiness.
      - `agent_update_request` to start the local platform updater path.
      - `connect_agent` registration (agent socket registry).
    - The SYSTEM socket advertises `helper_contexts=["currentuser"]` when the session broker is running so the Engine can route logical current-user work through the same socket.
    - The Socket.IO client waits for the site-worker `connect_agent` acknowledgement before recording the management socket as connected. Rejected or missing registration acknowledgements close the socket and force route refresh/reconnect.
    - The Socket.IO client keeps a 60-second read-idle deadline after namespace registration. If Engine.IO ping/activity stops, the connection loop returns, records the socket as disconnected, refreshes the remote-ops route, and reconnects instead of leaving the Agent in stale connected state. The local watchdog treats connected, connecting, or disconnected socket state older than 90 seconds as restart-worthy fallback recovery. The disconnect status request uses the service context so shutdown can cancel the report when the Engine is unreachable.
    - During an Engine drain, a heartbeat can go unacknowledged for more than 240 seconds while both Agent loops continue trying. The local watchdog records `engine_reconnect_in_progress` when the service and liveness PIDs match, the local tick remains fresh, a recent failed heartbeat attempt follows the last success and the socket loop has since reported connecting or disconnected within 90 seconds. This is a local recovery observation. It grants no remote authority or update success. A stalled loop, stale local tick or mismatched PID still triggers the existing recovery decision. See `internal/runtime/watchdog_decision.go` and `internal/runtime/engine_drain_test.go` under `Data/Agent`.
    - Helper processes never enroll, never refresh tokens, never open Socket.IO, and never talk to the Engine directly. Tray UI reads redacted role-health status from a local state file and writes file-based `agent.restart` / `agent.update_check` action requests that the SYSTEM runtime polls; no local web server or listener is created for the tray UI.
    - Windows CURRENTUSER helper processes take a per-session singleton mutex before starting the tray heartbeat. Duplicate helper launches exit cleanly and write `helper-events.log` under the local tray state directory so sleep/wake duplicate-prevention events are visible.
    - Current Go Windows CURRENTUSER support uses same-binary helper sentinels for session readiness, direct `CreateProcessAsUser` session launch from SYSTEM for signed quick jobs, and the Windows tray/status UI. Real-host PowerShell Desktop canary validation passed, including denial when the user context attempted to write to root `C:\`; tray UI real-host acceptance remains pending.
    - WireGuard tunnels are ensured via `POST /api/agent/vpn/ensure` on boot and refreshed periodically.
    - The ensure loop re-establishes the tunnel automatically after network hiccups.
    - Go startup posts full timeline milestones before entering the Socket.IO connect loop and keeps heartbeat/status telemetry on the SYSTEM/root runtime.
    - Runtime heartbeat cadence is 20 seconds plus bounded jitter. Heavy device-audit data is cached so rapid role-health updates do not force full hardware/software collection every cycle.
    - After a successful `/api/agent/heartbeat`, the Agent prunes stale `.config-*.tmp` and `.metadata-queue-*.tmp` files beside `agent.json` when they are older than one hour. Fresh temp files and lock files are left alone so active config writes are not interrupted.
    - Patch inventory publishes through `/api/agent/details` as `details.patches` and uses `state=pending|installed`, `source=wua_pending|wua_history|quick_fix_engineering`, and KB-first de-duplication. Scheduled patch install work reaches the Agent through `patch_install_request` with a selected patch identity. The Agent serializes patch installs per device so overlapping same-device patch jobs wait instead of failing immediately. The Agent matches WUA updates by update identity/revision first, then falls back to KB/title when the WUA identity is stale. If the update was already installed by the time the job runs, the Agent returns a completed result with `already_installed=true`. The install path waits for Windows Update Agent to become idle, uses WUA async `BeginDownload`/`EndDownload` and `BeginInstall`/`EndInstall` when available, falls back to synchronous WUA `Download()` or `Install()` if async callback startup fails, posts live download/install progress to `/api/agent/patches/install-progress`, captures WUA result-code names and per-update result/HRESULT details when available, does not reboot unless a separate `patch_reboot_request` arrives, and refreshes inventory after the attempt.
    - Patch policy enforcement reaches the Agent through `patch_policy_enforcement_request`. Managed/frozen modes back up Borealis-owned Windows Update policy values under `HKLM:\SOFTWARE\Borealis\PatchManagement`, set reversible Windows Update policy values to prevent automatic installs, and keep Borealis SYSTEM WUA install paths available. Unmanaged mode restores values Borealis backed up.
    - Patch reboot requests reach the Agent through `patch_reboot_request`. The default script checks `Win32_ComputerSystem.UserName` and returns `skipped_logged_in_user` when a user is signed in. Policies must explicitly set force behavior before the Agent schedules shutdown for logged-in-user sessions.
    - Heartbeats include queued `metadata_fields` from `metadata-queue.json` when present. Engine responses return `metadata_field_acks` for accepted or superseded queued fields; acked entries are removed from the queue. Engine remains source of truth.
    - Heartbeats/details also carry centralized role-supervisor health snapshots so the Device Details `Agent Health` tab can show current role/service status with desired state, observed state, last-checked timestamps, last healthy time, last error, and recovery-attempt counts. Startup status uses `POST /api/agent/status` under the separate `startup` context so later SYSTEM role-health heartbeats do not erase the timeline row.
    - The VNC role generates one shared UltraVNC password when the role starts, rotates it again every 24 hours by default (`BOREALIS_VNC_CREDENTIAL_ROTATION_SECONDS`), keeps it in memory only, and returns it to the Engine only through live Agent Socket.IO `vnc_credential_request` calls. The Agent never performs a loopback VNCAuth readiness probe because each auth probe consumes an UltraVNC login attempt and can trip lockout before Guacamole connects; role payloads report `auth_verify_reason=local_probe_disabled`. Engine diagnostics own any explicit authentication probe. The role keeps UltraVNC continuously running once it has the Engine /32 firewall scope, writes UltraVNC config under `%ProgramData%\UltraVNC\` with loopback allowed for local diagnostics, and reports `ready`, `service_state`, `listener_state`, `last_ready_at`, Windows `display_topology`, and Windows `display_virtual_bounds` through VNC ensure, credential, and role-health payloads even when no operator is currently connected. Foreground `vnc_start` uses cached matching readiness plus live listener probe before entering heavy lifecycle work. Firewall reconciliation failure now keeps VNC non-ready instead of allowing listener-only readiness.
    - The RDP role enables native Windows Remote Desktop with `fDenyTSConnections=0`, sets `TermService` startup to automatic, starts service when needed, and checks local TCP listener readiness. It does not add or remove users from local groups and does not modify Group Policy.
    - The RDP role creates only Windows Firewall rule `Borealis - RDP - WireGuard`, allowing inbound TCP 3389 from Engine WireGuard `/32` to Agent WireGuard `/32` on any Windows profile. Reconciliation reads Borealis-owned rule signature and filters, then replaces rule only when protocol, port, local address, remote address, enabled state, direction, or action drifted.
    - The RDP role posts `/api/agent/rdp/ensure` on startup and every 30 seconds, handles `rdp_start`, and publishes `system:rdp` health under display label `Borealis Agent - RDP`. Cached matching readiness uses lightweight listener fast path; heavy PowerShell/service/firewall audit runs at most every five minutes during steady state. Health includes `TermService` state, listener state, scoped addresses, firewall rule name, last readiness time, and last service error.
    - VNC and RDP lifecycle mutation uses context-aware single-flight locks. Routine recovery calls coalesce while work is active; foreground calls stop waiting after Engine-supplied readiness deadline. Phase-duration logs identify lock, PowerShell, firewall, service, and listener stalls, while command failures retain compact stdout/stderr. Firewall creation is followed by immediate rule/filter re-query; failed postcondition validation keeps role unhealthy. NetSecurity receives its documented bare IPv4 form for single-host local and remote filters. Postcondition checks accept only that address or its exact `/32` equivalent because Windows versions can normalize single-host filter text differently; effective policy remains exact-host `/32` scope.
    - VNC role trace logs (`vnc_trace ...`) are disabled by default because the always-on health loop can otherwise produce high-volume logs during normal operation. Set `BOREALIS_VNC_TRACE=1` only for short diagnostic captures.
    - The UltraVNC config writer enables capture performance flags (`TurboMode`, full-screen polling defaults, `EnableDriver`, and `EnableHook`) when the official UltraVNC helper DLLs are present beside `winvnc.exe`.
    - Software inventory suppresses UltraVNC's known EXE/MSI-wrapper ARP noise row (`UNREGISTERED - Wrapped using MSI Wrapper`) and keeps the real `UltraVNC` installed-software row.

    ### Durable worker-operation custody

    `internal/config/worker_operations.go` stores an Agent-ID/Server-URL-bound version1 sidecar using the existing process mutex, sibling cross-process lock, restrictive file creation, sync and atomic replacement. Linux also syncs the containing directory. Windows retains file sync and atomic replacement; native sudden-power-loss directory persistence remains unqualified. This is not a new credential store or `agent.json` schema.

    Bounds are 64 unresolved operations, 4096 total records/tombstones, 72MiB journal and 1MiB terminal receipt, with at most256KiB each stdout/stderr and UTF-8-safe truncation. Committed tombstones can compact when space is needed; 4096 is not a lifetime execution limit. These are protocol bounds, not hardware capacity. Duplicate JSON, malformed fields, changed job/token/event/request digest and wrong identity fail closed. Intent and nonce persist before fresh private preflight; grant persists before effects. Existing uncertain intent never reacquires execution. Exact denial may discard only a fresh never-granted intent.

    `internal/runtime/worker_operations.go` captures the original connection emitter and preserves immutable first completion. Terminal persistence precedes emission; persistence failure retains the in-memory outbox and durable grant. Only exact committed job/token acknowledgement writes the tombstone. Reconnect and a joined five-second replay loop retry persistence and terminal delivery through the authenticated current connection. Shell binding precedes stdin. Closure proven before process start can complete without launching; a started shell requires the original process to finish `Wait` with confirmed process state. An unknown wait outcome retains its charge. Supported and blocked adapters are listed in [Cluster capacity reference](../../Engine/managing-engine-clusters.md#resident-workers-and-active-work). Untracked legacy Socket.IO handlers retain their existing behavior. The raw shell transport always requires binding; legacy unbound TCP clients cannot start a shell.

    The private C2 Agent reads `DeliveryState` from the same journal after restart. The recovery action depends on the last durable state.

    | What survived | Permitted recovery |
    | --- | --- |
    | Intent and preflight nonce only | Ask the current authenticated Worker to reconcile the original nonce. A lost approval reply can leave a server charge even though the Agent never persisted its grant. Settle that proven non-launch without starting the handler. Keep the intent when the decision is uncertain. |
    | Ordinary grant without a terminal receipt | Retain the charge. A crash just before handler entry and a crash after an effect can leave identical records. Neither restart, grant expiry nor redelivery proves the outcome. |
    | Terminal receipt without a committed acknowledgement | Resend the original evidence on the authenticated route. Release custody only on exact acknowledgement. Never repeat the effect to regenerate output. |

    The first delivery scan reports each inactive, unresolved ordinary grant once per process as `job_id=<id> state=granted outcome=unknown`. Preserve `worker-operations.json`, correlate the job with Activity History and obtain independent endpoint evidence before considering a retry. Do not log the token, nonce or request. Maintenance receipts retain their operation-specific recovery rules.

    `remote_shell_restart` uses the existing asynchronous journal adapter with its own original job/token/event. The shell manager retains a listener generation and every accepted session, including pending binds and superseded sessions. Restart cancels that generation, joins reader/binder/output work, original child `Wait` and completion callbacks, then installs a listener under the original live role parent. Unknown child exit retains the old generation and withholds restart completion. Cancellation after effects must join owned closure; concurrent tracked restart rejects before effects, and repeated supervisor recovery coalesces without queued transition goroutines. Completion runs outside the lifecycle lock. Each old shell keeps its own terminal receipt; restart cannot settle it. New listeners require fresh shell binding, including startup before the first Socket.IO binder. Journal restart replay resends retained terminal bytes only; an interrupted process has no durable child/listener-incarnation proof and cannot replay restart.

    A tracked SYSTEM script needs a verified Worker route through preflight, journal grant, signature validation and the final launch check. Once the Agent starts that command, losing the socket or changing Workers does not revoke the original execution grant. The Agent service lifetime and configured script timeout still apply. The original journal owns completion and the replacement connection can deliver that same receipt. Never start a second handler to recover missing output. This distinction applies only to granted SYSTEM scripts. Interactive sessions, current-user dispatch and untracked jobs retain their existing cancellation rules.

    Tracked canonical `currentuser` jobs use the same signed `quick_job_run` path, original journal grant and SYSTEM socket. `system_context` freezes nested operation context, job ID, queue lane, refresh owner and original emitter before calling a completion-capable dispatcher; unsupported legacy dispatchers reject before launch. The Windows dispatcher retains the original `CreateProcessAsUser` process handle. Timeout, cancellation or wait error requests `TerminateProcess`, then waits on that same handle independently of the canceled execution context. A signaled handle proves exit; termination return value or exit code alone does not. Exit-code, output or cleanup errors after confirmed exit produce a known failed result. Unknown wait produces no terminal callback and keeps the grant unresolved. Callback follows process/thread, output, environment and token cleanup; no PID reopening, helper-heartbeat inference or crash replay occurs. Scope is the original PowerShell wrapper, including Batch wrapping, not descendant-process containment. Linux remains unsupported; native SYSTEM/active-session and power-loss qualification remain separate from portable tests. Untracked legacy result envelopes remain compatible.

    Usable journals advertise optional `worker_operation_file_transfer_version:1` with base `worker_operation_version:1`; base capability alone never enables asynchronous transfers. `internal/roles/file_management/file_management.go` invokes the tracked callback only after `runTransfer` returns, including active-transfer decrement, file/temporary cleanup attempts, response-body closure and joined transport-owned request-body closure. The request-body barrier also covers `GetBody` copies created for retries or redirects. Cancellation or timeout alone cannot complete the operation; actual loop exit and owned cleanup must return. Retained intent prevents a crash or unknown outcome from authorizing duplicate effects. This Agent proof does not establish Engine request/WSGI closure; [Engine transfer custody](../../Engine/managing-engine-clusters.md#durable-active-worker-execution) supplies that separate gate. Cleanup attempts returning does not prove every temporary path was removed. Native Windows and live transfer behavior remain unqualified.

    Tracked `patch_policy_enforcement_request` retains its original journal, nonce and emitter until the fixed policy command has joined. Private completion distinguishes launch rejection, confirmed original-process exit and unknown wait. `Cmd.Start` followed by the same command's `Wait` joins output-copy goroutines and owned pipes; a response, exit code or cancellation request cannot replace that proof. After confirmed exit, malformed or mismatched request/mode/result becomes a known failed terminal. Unknown wait returns pending without a completion callback, retaining its charge. Legacy untracked response envelopes remain compatible. This adapter covers synchronous registry backup/set/restore only; patch installation, reboot, actual registry qualification and scheduled policy dispatch remain separate.

    Tracked `rdp_start` owns only its bounded readiness command. Foreground reconciliation retains `ensureMu`, original Engine/local WireGuard addresses and port; cached readiness requires a freshly closed local probe and final matching settings. Background audit/coalescing shortcuts cannot supply foreground completion. Each fixed native command retains its original process and output join; unknown wait is sticky and prevents later commands or probes. Probe-close errors fail readiness after owned closure returns. Cancellation joins owned work, releases lifecycle lock and closes request scopes before original completion callback. The same journal/nonce/emitter supplies exact terminal replay. Persistent `TermService`, browser sessions and credential operations are outside this reference. See [Remote Desktop](../../Using%20the%20Platform/remote-desktop.md) for the separate browser admission, token custody, reconnect and VNC control contracts.

    The SYSTEM registration advertises `worker_operation_maintenance_version=1` only with a usable journal. A patch install holds custody through native output, progress posts and the subsequent inventory batch. For an install-equivalent Agent update the original operation ID and a digest of its journal binding travel through the normal updater config. The server token and preflight nonce stay in the private journal. Launch follows acknowledgement. After restart the original grant can become terminal only from a matching updater event. Success also requires the expected, installed and running build identities to agree after role health. A lost reply retransmits only that receipt. A timeout, missing event or uncertain launch cannot authorize a second update. The scheduler retains the separate job outcome and timeline.

    ### Token storage
    - Refresh/access tokens are stored in `agent.json`.
    - Device GUID and Engine agent ID are stored in `agent.json`.
    - When tokens are invalid or expired, the agent refreshes or re-enters enrollment.

    ### Logging
    - Agent runtime log: `Logs/Agent/agent.log` with daily rotation.
    - Agent error log: `Logs/Agent/agent.error.log`.
    - Agent remote shell log: `Logs/Agent/remote_shell.log`.
    - Agent role/watchdog recovery log: `Logs/Agent/role_recovery.log`.
    - Agent log retention defaults to `agent.log_retention_days: 7`; all Agent logs rotate daily and old rotated logs are pruned on the next write/start using that value. Existing configs carrying previous generated default `1` migrate to `7` when loaded, while other positive custom retention values remain unchanged.
    - Agent bootstrap/update diagnostics: `<AgentInstallRoot>/Logs/Agent/bootstrap.log`; Windows bootstrap truncates this file at each start and always writes verbose trace/command output there while keeping console/GUI output minimal. Deferred Windows self-replacement writes retry, hash verification, finalization, and task restart output to `Logs/Agent/updater.log`. Linux updater diagnostics use `bootstrap.log`.
    - WireGuard role log: `Logs/WireGuard/wireguard.log`.
    - WireGuard MSI install log: `Logs/WireGuard/wireguard-msi-install.log`.
    - UltraVNC role log: `Logs/UltraVNC/vnc.log`.
    - UltraVNC MSI install log: `Logs/UltraVNC/ultravnc-msi-install.log`.
    - Native RDP role log: `Logs/RDP/rdp.log`.

    ### Troubleshooting flow
    - If enrollment fails, check:
      - `Logs/Agent/agent.log` for enrollment errors.
      - `Engine/Services/api-backend/logs/engine.log` for approval or auth failures.
    - If current-user execution fails, confirm the SYSTEM broker is advertising helper capability, inspect session inventory for `helper_ready`, and expect `no_interactive_user_session` when no eligible user session exists.
    - If CURRENTUSER execution fails, inspect the Go helper broker migration status in `Data/Agent/Golang_Agent_Migration.md`.
    - Operator-requested manual updates arrive over SYSTEM Socket.IO as `agent_update_request`. Agent persists operation identity, source, requester, Scheduled Job correlation, deadline, and initial state in `agent.json` before acknowledging request, then starts same local AutoUpdater path used by hourly checks. Duplicate requests coalesce with active operation.
    - Socket.IO transport owns the asynchronous after-ack callback. Updater execution and `updater_started` or `failed` persistence remain inside that callback's lifetime; the runtime does not launch a second detached goroutine. Tests join the callback before final configuration reads, hook restoration and temporary-directory cleanup, preserving the before-ack durability and scheduler-correlation checks.
    - Configuration reads retain one file snapshot and close it before decoding. Windows opens request read access only while allowing read/write/delete sharing so existing atomic replacement can finish; sharing does not grant write/delete access or change ACLs. Reads never create the configuration, parent directory or writer lock. Native paths are attempted unchanged; only a path-length error permits the conservative absolute-drive long-path fallback. Sharing errors propagate without retry. Linux continues to use `os.ReadFile`.
    - Windows config publication uses `FileRenameInfoEx` with only replacement and POSIX semantics after the staged file is synced and closed. [Microsoft's rename contract](https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/ntifs/ns-ntifs-_file_rename_information) preserves open old-file handles while new opens resolve to the replacement; legacy `MoveFileEx` cannot provide that behavior. The private writer handle requests rename's DELETE access on the staged file only and closes before return or fallback. Existing locks and ACL hooks remain. Definite unsupported-operation errors alone permit the existing rename fallback; access, sharing and invalid-parameter errors propagate. No deletion gap, readonly override or retry is added. Native Windows CI qualifies its tested OS/filesystem only; older Windows and network-share behavior require separate evidence.
    - Engine caches one Go Agent binary bundle built from checked-out `Data/Agent` source. Agents download that authenticated bundle from Engine only, verify SHA-256 when provided, validate candidate with `--validate-config --config-path <agent.json>`, stage platform binary, and restart through local service manager. No GitHub binary source or fallback exists.
    - Operator-requested Windows and Linux updates are install-equivalent repairs even when installed build already matches Engine artifact. Updater quiesces Borealis-managed Agent, UltraVNC, and WireGuard components, repairs service/task/timer/dependency state, preserves identity/trust fingerprint, restarts runtime, and waits for required role health before terminal success. Same-build binary download/staging is skipped. Windows force termination is limited to exact managed service PID with verified executable ownership; native `TermService` remains untouched when healthy.
    - Changed-build Windows updates replace verified binary then run same host reconciliation. Linux uses verified atomic replacement, keeps previous binary until service restart succeeds, and restores previous runtime on start failure. Neither path deletes `agent.json`. Device GUID, Agent ID, Ed25519 keys, tokens, Engine CA, script-signing trust, enrollment inputs, and metadata remain preserved.
    - Agent persists structured progress events locally before authenticated upload. Events contain operation/phase identity, parent phase, state, Agent timestamp, Engine receive timestamp after ingest, duration, bounded summary/detail, retry count, and optional terminal status. Secret-bearing diagnostic text is redacted. Heartbeats replay the durable event list after reconnect. On explicit enrollment, the Agent keeps a completed, unbound hourly check from the previous enrollment locally and omits it from subsequent heartbeats. Outstanding operations, worker-bound receipts and operator requests still reconcile. A failed check before a new operation starts cannot overwrite a terminal result.
    - Device Summary uses the heartbeat update field `source` with `last_source` as a compatibility fallback for display. Operation reconciliation uses the original source contract.
    - Terminal success requires matching Agent reconnection plus healthy, unsupported, or not-applicable status for every reported required role. Failed role phases remain diagnostic progress until explicit terminal failure or 15-minute deadline produces `timed_out`.
    - The running binary must report the intended build when a target is recorded. A late healthy heartbeat cannot change an expired health check to success. If the watchdog reaches the deadline first, it checks the operation, owner, target, phase and deadline under the configuration lock. An installed target that already reported role health gets the same terminal timeout as the heartbeat path. Ordinary service liveness checks continue. An interrupted installer without that evidence keeps its existing bounded recovery path.
    - On restart, the updater and service can write progress within one Unix second. Startup and deferred finalization change the current configuration under its writer lock. When an older configuration snapshot has the same operation and timestamp, the newer on-disk revision preserves its progress, correlation and matching installed build. A new operation ID is independent. To investigate a timeout, compare the running executable with the target, the last role results and the scheduled activity. A legacy `factory_reset_started` status records a watchdog request to run the local updater and alone proves neither a reset nor a successful repair.
    - Restarted Windows runtime performs one-shot WireGuard, VNC, and RDP lifecycle reconciliation using current Engine-provided tunnel scope. Missing or drifted Borealis-owned firewall rules are recreated and verified. Dependency, task, or firewall repair failure is reported instead of being treated as successful ready state. Deferred binary replacement invokes internal `--reconcile-update` before restarting Agent service.
    - Installed build tracking lives in `agent.json` as `agent.installed_build_id`. Fresh installation stamps compiled Agent build ID, and update finalization records target build only after binary verification. Go Agent does not create standalone `installed_build_id.txt`.
    - Update checks do not persist `update_status.json`; transient state such as `state`, `update_available`, and `last_checked_at` is intentionally not stored by the Go Agent.
    - Metadata fields can be read or queued by scripts through `Agent.exe --metadata get 1` / `Agent.exe --metadata set 1 "text"` on Windows or `Agent --metadata get 1` / `Agent --metadata set 1 "text"` on Linux. `set` base64-encodes the supplied value into `metadata-queue.json`; the next heartbeat sends it to Engine. `get` returns a pending queued value first, otherwise reads Engine through device-auth API. Blank values queue clears. Decoded values are capped at 1024 characters.
    - Windows update archives and extracted repository payloads are staged under `C:\Borealis\Temp\Updater`; the updater removes update workspaces immediately, schedules full `C:\Borealis\Temp` cleanup after bootstrap exits so stdout/stderr handles are closed, and cleans old accidental `C:\Borealis\Agent` update workspaces.
    - Windows self-update stages `Agent.exe.update` beside `Agent.exe` only while replacing a running binary. The updater validates candidate config compatibility before stopping the service, and the detached replacement script repeats that validation before moving the pending binary. The detached updater retries the move, verifies the installed `Agent.exe` SHA-256, then runs `Agent.exe --finalize-update` so `agent.json` receives the new `agent.installed_build_id` only after verified replacement. Failed deferred replacements remove their staged files, and later bootstrap/update starts remove stale `Agent.exe.tmp`, `Agent.exe.update.tmp`, and abandoned `Agent.exe.update` artifacts.
    - Scheduled AutoUpdater cadence is hourly on Windows and Linux. Same-build hourly checks exit without restarting services or creating Scheduled Job history. Changed-build hourly checks create durable `hourly_update_checker` operation and Scheduled Job record. Windows registers `Borealis Agent (Watchdog)` every minute; Linux registers `borealis-agent-watchdog.timer` every minute. Both watchdog paths repair missing/stopped services and restart stale service health when no update is active. Watchdog health validation checks service PID vs `agent.liveness.pid`, stale local ticks, stale heartbeat success, stale connected Socket.IO state, and prolonged socket disconnection, not only service process state.
    - If scripts do not run:
      - Confirm `quick_job_run` events and the correct role context.
      - Verify signatures with `signature_utils` logs.
    - If VPN fails:
      - Check agent WireGuard role logs and confirm `/api/agent/vpn/ensure` succeeds.
      - Check `last_handshake_at`, `handshake_age_seconds`, `endpoint`, and optional `applied_endpoint` in WireGuard role health.
      - Ensure Engine peer shows recent handshake and traffic. `running status: RUNNING` without handshake remains `Recovering` on Linux.
    - If VNC fails:
      - Check `Logs/WireGuard/wireguard.log` for tunnel lifecycle and WireGuard recovery events.
      - Call `POST /api/agent/vnc/ensure` and inspect `ready`, `service_state`, `listener_state`, `detail`, and `last_ready_at`.
      - Confirm the active collaboration session still exists from the Engine side with `GET /api/vnc/sessions`.
    - If RDP fails:
      - Check `Logs/RDP/rdp.log` and `Logs/WireGuard/wireguard.log`.
      - Inspect `Borealis Agent - RDP` health for `TermService`, listener, local address, Engine address, and last error.
      - Confirm endpoint Windows edition, Remote Desktop sign-in rights, and credential format. Borealis intentionally does not change account membership or Group Policy.
      - Confirm `Borealis - RDP - WireGuard` uses current Agent and Engine WireGuard `/32` addresses. Do not enable broad built-in RDP firewall rules as workaround.

    ### Borealis Agent Codex (Full)
    Use this section for agent-only work (Borealis agent runtime under `Data/Agent` -> `/Agent`). Shared guidance is consolidated in `ui-and-notifications.md` and the Engine runtime notes.

    #### Scope and runtime paths
    - Purpose: outbound-only connectivity, device telemetry, scripting, UI helpers.
    - Bootstrap: `Agent.exe` owns deploy, repair, update check, config write, native service registration, support-task registration, and runtime. Windows onboarding stages the Go binary from the Sites install command download source; the installed copy runs from `C:\Borealis\Agent.exe`.
    - Windows support dependencies: `Agent.exe` can still install UltraVNC and WireGuard from official installers. Installed dependency versions and install state-machine phases live in `agent.json` under `agent.dependency_state` with phase/status/version/timestamp/error fields. When an existing WireGuard client executable is present, bootstrap records the detected file/registry/config version, marks the dependency healthy, and skips MSI reinstall. Transient installer payloads under `C:\Borealis\Dependencies` are removed after dependency reconciliation. It does not stage Python, create a venv, or call `launch_service.ps1`.
    - Existing Windows agents are repairable when `C:\Borealis\Agent.exe`, the `BorealisAgent` service, and an Engine-accepted token in `agent.json` are present.
    - Linux first install: download the Linux Agent binary from the Sites install command source, mark that downloaded file executable, and run it as root with `--server-url <url> --site-enrollment-code <code>`. The binary self-stages into `/opt/Borealis/Agent/Agent`, writes `agent.json`, installs `borealis-agent.service`, and enables `borealis-agent-updater.timer` plus `borealis-agent-watchdog.timer`. Re-running the same command performs an in-place redeploy and preserves existing install identity. `--update-check` also preserves existing install state. The root WireGuard role installs missing Linux `wireguard-tools` through the detected OS package manager, re-probes `wg` and `wg-quick`, and rate-limits failed repository retries to once every 15 minutes.
    - Do not commit `Data/Agent/dist/` output. Engine deploys and Engine-compiled release refreshes build and cache distributable platform binaries under `Engine/Services/api-backend/cache/AgentUpdates`.
    - Edit in `Data/Agent`, not `/Agent`; runtime copies are ephemeral and wiped regularly.
    - Keep Linux Agent installation separate from deployed Engine runtime roots.

    #### Logging
    - Primary log: `Logs/Agent/agent.log` with daily rotation to `agent.log.YYYY-MM-DD`; retention defaults to seven days through `agent.log_retention_days`. Agent, role, WireGuard, VNC, RDP, recovery, and updater writers use shared daily rotation/pruning. Ensure diagnostics remain available inside retained window.
    - Agent support logs: `Logs/Agent/bootstrap.log`, `Logs/Agent/remote_shell.log`, and `Logs/Agent/role_recovery.log`.
    - WireGuard logs: `Logs/WireGuard/wireguard.log` and `Logs/WireGuard/wireguard-msi-install.log`.
    - UltraVNC logs: `Logs/UltraVNC/vnc.log` and `Logs/UltraVNC/ultravnc-msi-install.log`.
    - Keep ad-hoc traces (for example, `system_last.ps1`) under `Logs/` to keep runtime state self-contained.
    - Updater trace exception: `Agent.exe` writes bootstrap/update diagnostics to `<AgentInstallRoot>/Logs/Agent/bootstrap.log`; Windows bootstrap starts by truncating this file and keeps verbose output out of operator-facing stdout/stderr streams.
    - Troubleshooting: prefix lines with `<timestamp>-<service-name>-<log-data>`; ask operators whether verbose logging should stay after resolution.

    #### Security
    - Generates device-wide Ed25519 keys on first launch and stores PKCS8/SPKI base64 in `agent.json`.
    - Refresh/access tokens are stored in `agent.json` and bound to the device identity plus Engine-issued token state; mismatches force re-enrollment.
    - On the confirmed cluster worker socket, the SYSTEM Agent can answer a recovery check for its own device GUID. It signs a domain-separated, fixed-length challenge using its enrolled identity. The response contains the public key and signature. This operation runs no commands and collects no inventory.
    - Cluster Agents refresh their Site Worker assignment before connecting. They compare the worker identity, site and route generation returned by the worker with the Engine assignment before accepting events. The existing Agent heartbeat also confirms that assignment. A changed assignment closes the socket immediately upon receipt. After 90 seconds without fresh confirmation, the Agent closes the socket itself and refreshes its assignment through the VIP. Interactive shell sessions must be reopened after the move.
    - REST and Socket.IO traffic use the Engine FQDN with normal CA + hostname validation. Internal-Only installs persist the Borealis local CA PEM in `agent.json` and append it to the system trust pool. Internal-Only installs can also persist `server_ip_fallback`; this changes HTTPS TCP dial targets only after normal FQDN connection fails. On Linux, it also lets the WireGuard role rewrite the endpoint to the fallback IP only after FQDN resolution fails during `wg-quick up`.
    - Validates script payloads with backend-issued Ed25519 signatures before execution.
    - Outbound-only; API/WebSocket calls flow through the Go auth client for proactive refresh. The Agent never uses `InsecureSkipVerify`; local CA trust still requires FQDN SAN match. Logs bootstrap, enrollment, token refresh, and signature events under `Logs/Agent/`.
    - Helper processes inherit no Borealis token state and rely on the local SYSTEM broker for job delivery.

    #### Reverse VPN tunnels
    - WireGuard reverse VPN design and lifecycle are documented in `remote-shell.md` and `remote-desktop.md`.
    - The original references were `REVERSE_TUNNELS.md` and `Reverse_VPN_Tunnel_Deployment.md` (now consolidated into this knowledgebase).
    - Agent roles:
      - `Data/Agent/internal/roles/wireguard_tunnel` (Go tunnel lifecycle)
      - `Data/Agent/internal/roles/remote_shell` (Go VPN remote shell TCP server)
      - `Data/Agent/internal/roles/vnc` (Go Windows UltraVNC lifecycle and credential broker)
      - `Data/Agent/internal/roles/rdp` (Go Windows native RDP lifecycle and WireGuard firewall scope)

    #### Execution contexts and roles
    - Go roles are explicit packages under `Data/Agent/internal/roles`.
    - First PR supports SYSTEM/root quick-job script execution, Windows CURRENTUSER helper session health plus direct session PowerShell/Batch execution, core device audit inventory including Windows domain/workgroup telemetry, SYSTEM/root file management, SYSTEM/root process management, SYSTEM/root service management, SYSTEM/root software management, SYSTEM/root WireGuard tunnel lifecycle, SYSTEM/root Remote Shell over WireGuard, Windows VNC lifecycle/credential brokerage over WireGuard, Windows native RDP lifecycle over WireGuard, and Engine-hosted Go Agent self-update.
    - Pending ports are tracked in `Data/Agent/Golang_Agent_Migration.md`.
    - Service tasks depend on Windows service and scheduled-task creation rights; failures should surface through Engine logging and `Logs/Agent/role_recovery.log`.

    #### Platform parity
    - Windows is the reference path and has the broadest tested feature surface.
    - Linux Go runtime builds as `Agent`, self-stages when server URL and enrollment code are provided, installs through systemd, enables an hourly updater timer, and supports root/SYSTEM Bash quick jobs in first PR.
    - Linux CURRENTUSER and tray UI are pending Go ports. Linux VNC and native RDP are explicitly unsupported in current Go roles.

    #### Ansible support
    - The agent no longer hosts an Ansible playbook execution role.
    - Borealis Ansible control-node execution is Engine-side and should target devices over the Engine-managed WireGuard paths.
    - Agent responsibilities for the Ansible architecture are limited to:
      - maintaining device identity and inventory in the Engine
      - sustaining the reverse WireGuard tunnel and related remote-access services
      - exposing the device to Engine-driven automation over the VPN path
