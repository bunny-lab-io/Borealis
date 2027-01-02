# API Reference

Provide a consolidated, human-readable list of Borealis Engine API endpoints grouped by domain.

Public `/api/*` routes validate path/query/body input before domain work where shared validation helpers are in use. Malformed field-class input returns HTTP `400` with `error: validation_failed` and field-level `errors`; legacy endpoint-specific validation payloads remain in place where domain handlers already expose them.

??? example "Detailed Codex Breakdown"

    ### Validation boundary

    Validate path, query and body on the server before domain work for every new public Engine route. Use the shared Go helpers unless a narrower protocol parser is required. Document any separate internal HMAC worker or operator contract and restrict its callers. Every new text field needs a field class, maximum size, server validation, matching WebUI validation where applicable and tests. Preserve meaningful syntax as described in [UI and notifications](../ui-and-notifications.md). Regenerate the [route inventory](api-route-inventory.md) after route changes.

    ### API endpoints

    - `POST /api/server/cluster/onboarding/operations` (Admin) - queue a complete approved SSH inspection cohort using a public request UUID and one-time Linux credentials. Does not authorize preparation or joining.
    - `GET /api/server/cluster/onboarding/operations/{id}/preparation-plan` (Admin) - read the exact current proposal digest, approved-host identities and eligible original identity sources, without credentials or mutation authority.
    - `POST /api/server/cluster/nodes/{id}/identity-recovery/plan` (Admin) - reserve one exact completed-maintenance target through the current controller, with explicit non-target source. Returns202 and `recovery_authorized=false`; no SSH or identity mutation starts. [Existing-member recovery contract](../../Engine/managing-engine-clusters.md#existing-member-identity-recovery-reservation) owns strict input and transport rules.
    - `GET /api/server/cluster/nodes/{id}/identity-recovery/operations/{operation}` (Admin) - recover retained waiting/cancelled plan by request ID after a lost acknowledgement. Allowlisted historical identity/digest projection grants no execution authority.
    - `POST /api/server/cluster/nodes/{id}/identity-recovery/operations/{operation}/confirm` (Admin) - bind exact five-minute plan to one approved SSH key and temporary Aegis-sealed credential. Returns202, `state=awaiting_identity_observation` and `recovery_authorized=false`. Source-only worker performs pinned supervised inspection; original controller may then reserve separate guarded identity delivery/release. GET distinguishes inspection, `recovering_identity`, `identity_recovery_required`, `identity_recovered_pending_return` and terminal `identity_recovered`. Status field `recovery_authorized` is true only during active recovery, never a reusable lease or restart permission. Operator maintenance remains in effect after success. Repeated POST conflicts instead of renewing credentials. Read retained operation after lost acknowledgement.
    - `POST /api/server/cluster/onboarding/operations/{id}/prepare` (Admin) - record exact-plan confirmation intent with an explicit original `source_id`. Returns202 with the selected source, `state=awaiting_readiness` and `preparation_authorized=false`; it does not start installation. Exact replay retains original timestamp/source; changed or expired intent conflicts. [Preparation lifecycle](../../Engine/managing-engine-clusters.md#preparation-worker-lease-lifecycle) owns field validation and controller proof requirements.
    - `GET /api/server/cluster/onboarding/operations/{id}` (Admin) - recover submission receipt and read public target progress/report ownership without credential material. Exact request/response contracts and field validation live in [Managing Engine Clusters](../../Engine/managing-engine-clusters.md). Optional `qualification` contains bounded read-only check states and conditional filesystem budgets; `ready` remains false. Results grant no preparation or joining authority. See [qualification contract](../../Engine/managing-engine-clusters.md#read-only-qualification-worker-and-result-contract).

    ### Core
    - `GET /health` (No Authentication) - liveness probe.

    ### Authentication and Access Management
    - `GET /api/bootstrap/state` (Public) returns the current first-run or login phase. Use its phase to select the next step.
    - `POST /api/bootstrap/aegis/setup` (First run) establishes the cipher during `aegis_setup_required`. Send `cipher` in the HTTPS JSON body.
    - `POST /api/bootstrap/aegis/unlock` (Configured Engine) accepts the existing `cipher` during `aegis_unlock_required`. Check the bootstrap state again before login.
    - `POST /api/bootstrap/admin/setup` (First run) begins first-administrator enrollment during `admin_setup_required`. The response supplies a short-lived `pending_token` and authenticator enrollment secret. Keep these private.
    - `POST /api/bootstrap/admin/mfa/verify` (Pending bootstrap enrollment) verifies `pending_token` and the current authenticator `code` to complete administrator setup. Subsequent administrator logins use the normal login and MFA endpoints.
    - `POST /api/auth/login` (No Authentication) - operator login. Borealis requires MFA setup or verification by default unless an administrator has explicitly disabled MFA for that operator.
    - `POST /api/auth/logout` (Token Authenticated) - operator logout.
    - `POST /api/auth/password/reset` (Token Authenticated) - verify the current operator password and replace it with a new password hash.
    - `POST /api/auth/mfa/verify` (Token Authenticated, MFA pending) - verify MFA.
    - `POST /api/auth/mfa/reset` (Token Authenticated) - clear the current operator's authenticator-app secret so Borealis prompts for MFA setup on the next password login. Passkeys are managed separately.
    - `POST /api/auth/passkeys/register/options` (Token Authenticated) - start a WebAuthn passkey registration ceremony for the current operator.
    - `POST /api/auth/passkeys/register/verify` (Token Authenticated) - verify and store a new WebAuthn passkey credential.
    - `POST /api/auth/passkeys/authenticate/options` (No Authentication) - start a WebAuthn passkey sign-in ceremony for passwordless operator login.
    - `POST /api/auth/passkeys/authenticate/verify` (No Authentication) - verify a WebAuthn passkey sign-in response and complete operator login.
    - `GET /api/auth/passkeys` (Token Authenticated) - list the current operator's enrolled passkeys.
    - `PATCH /api/auth/passkeys/<int:passkey_id>` (Token Authenticated) - rename one of the current operator's passkeys.
    - `DELETE /api/auth/passkeys/<int:passkey_id>` (Token Authenticated) - remove one of the current operator's passkeys.
    - `GET /api/auth/me` (Token Authenticated) - current operator profile, including MFA-enabled state, auth source, and passkey count for account menu actions.
    - `GET /api/directory/providers` (Admin) - list LDAP, LDAPS, and Active Directory providers without secret material.
    - `POST /api/directory/providers` (Admin) - create a directory provider. Providers are disabled until connectivity test succeeds. Supports optional provider-scoped `host_overrides` for FQDN-to-IP LDAP connection routing.
    - `PATCH /api/directory/providers/<int:provider_id>` (Admin) - update a directory provider or toggle enablement after a passing test.
    - `DELETE /api/directory/providers/<int:provider_id>` (Admin) - delete a provider with no cached directory users.
    - `POST /api/directory/providers/certificate` (Admin) - download LDAPS peer-certificate metadata and PEM for operator review before pinning trust.
    - `POST /api/directory/providers/<int:provider_id>/test` (Admin) - verify provider connectivity and mark provider test state.
    - `POST /api/directory/providers/<int:provider_id>/lookup-user` (Admin) - run provider-scoped user lookup diagnostics, including group-role mapping and optional password verification.
    - `POST /api/directory/providers/<int:provider_id>/sync` (Admin) - re-check cached users and disable cache entries no longer found in the provider.
    - `POST /api/users/<username>/directory-cache` (Admin) - enable or disable a cached directory user.
    - `GET /api/credentials` (Token Authenticated) - list stored remote-execution credentials.
    - `GET /api/credentials/<int:credential_id>` (Token Authenticated) - get one stored credential without secret material.
    - `POST /api/credentials` (Admin) - create a stored credential.
    - `PUT /api/credentials/<int:credential_id>` (Admin) - update a stored credential.
    - `DELETE /api/credentials/<int:credential_id>` (Admin) - delete a stored credential.
    - `GET /api/users` (Admin) - list operator accounts, including local/directory source metadata.
    - `POST /api/users` (Admin) - create operator account.
    - `DELETE /api/users/<username>` (Admin) - delete operator account.
    - `POST /api/users/<username>/reset_password` (Admin) - reset operator password.
    - `POST /api/users/<username>/role` (Admin) - update operator role.
    - `POST /api/users/<username>/mfa` (Admin) - enable, disable, or reset MFA for an operator. Disabling MFA is admin-only.
    - `POST /api/user_site_assignments/selection` (Admin) - load current site assignments for selected operators.
    - `POST /api/user_site_assignments/assign` (Admin) - replace site assignments for selected operators.
    - `GET /api/github/token` (Admin) - GitHub API token status.
    - `POST /api/github/token` (Admin) - update GitHub API token.
    - `GET /api/server/backup/export` (Admin) - export encrypted Engine configuration backup JSON. Requires Aegis configured and unlocked.
    - `POST /api/server/backup/analyze` (Admin) - decrypt and validate encrypted backup JSON with the supplied Aegis Cipher, then return high-level import counts without modifying Engine state.
    - `POST /api/server/backup/restore` (Admin) - sterilize current Engine configuration/trust state, import encrypted backup JSON, clear operator cookies, and return runtime-refresh status. K3s Engines schedule automatic refresh through `borealis-operator`; fallback responses set `restart_required: true`.
    - `POST /api/bootstrap/backup/analyze` (No Authentication, bootstrap only) - decrypt and validate encrypted backup JSON before normal login is enabled, then return high-level import counts without modifying Engine state.
    - `POST /api/bootstrap/backup/restore` (No Authentication, bootstrap only) - import encrypted backup JSON before normal login is enabled, then return runtime-refresh status. Requires the source Aegis Cipher and typed confirmation `RESTORE ENGINE CONFIG BACKUP`.

    ### Enrollment and Tokens
    - `POST /api/agent/enroll/request` (No Authentication) - submit enrollment request.
    - `POST /api/agent/enroll/poll` (No Authentication) - finalize approved enrollment, including recreating a previously purged GUID with a bumped token version after fresh approval.
    - `POST /api/agent/token/refresh` (Refresh Token) - mint new access token; returns `401 device_purged` when a GUID is blocked by a purge barrier. In clustered mode the response sets the boolean `remote_ops_route.require_worker_route_ack`. The Agent verifies the assigned worker, site and generation during socket registration. Cluster heartbeat responses include `worker_assignment` with these three values while a single current worker is published on an active member.
    - `GET /api/agent/install/download/{platform}?site_id=<id>&artifact=<artifact_id>&expires=<rfc3339>&download_signature=<signature>` (Signed URL, No Session) - download a cached Engine-served Agent binary for initial install. The signature is non-enumerable and bound to artifact ID, platform, site ID, visible expiration, active link nonce, and current site enrollment-code hash. Successful binary responses increment the active link counter.

    ### Devices and Inventory
    - `POST /api/agent/heartbeat` (Device Authenticated) - heartbeat, metrics, and Agent Metadata Field sync.
    - `POST /api/agent/status` (Device Authenticated) - update `devices.last_seen`, upsert the `system:system_heartbeat` startup timeline row in `agent_role_health`, and emit `agent_status_changed` for Device Summary Agent Health refresh.
    - `POST /api/agent/details` (Device Authenticated) - full hardware, inventory, and cached service payload.
    - `POST /api/agent/script/request` (Device Authenticated) - request work or idle signal.
    - `GET /api/agent/software-management/overrides` (Device Authenticated) - file-backed software icon override rules used by the agent `software_management` role during inventory refresh.
    - `GET /api/agent/files/transfers/<transfer_id>/upload-item/<item_id>` (Device Authenticated) - fetch one staged File Management upload item from the Engine.
    - `GET /api/agent/files/transfers/<transfer_id>/status` (Device Authenticated) - fetch one File Management transfer control snapshot so the agent can honor cancellation while streaming or archiving.
    - `POST /api/agent/files/transfers/<transfer_id>/progress` (Device Authenticated) - update Engine-side File Management transfer progress.
    - `POST /api/agent/files/transfers/<transfer_id>/content` (Device Authenticated) - upload a completed File Management download artifact back to the Engine.
    - `POST /api/agent/patches/install-progress` (Device Authenticated) - update latest scheduled Windows patch install progress for the authenticated device/run. Payloads include scheduled job/run IDs, KB/update identity, phase, percent, message, and captured timestamp.
    - `POST /api/agent/vpn/ensure` (Device Authenticated) - persistent WireGuard tunnel bootstrap.
    - `POST /api/agent/vpn/ready` (Device Authenticated) - report active WireGuard tunnel, local service, and firewall readiness for scheduled SSH/WinRM dispatch.
    - `GET /api/agent/metadata/<field_number>` (Device Authenticated) - read one decoded metadata field for local Agent CLI.
    - `GET /api/agents` (Token Authenticated) - list online collectors, with upgraded hosts advertising helper-backed current-user capability on their SYSTEM record via `helper_contexts`.
    - `GET /api/devices` (Token Authenticated) - device summary list with sparse decoded `metadata_fields`, scoped to the operator's assigned sites unless the operator is an admin.
    - `GET /api/devices/search?hostname=<query>` (Token Authenticated) - hostname search matches for the shared header search, scoped to the operator's assigned sites unless the operator is an admin. Results include `operating_system`, `agent_socket`, and `connectivity_status` for status-colored global-search OS glyphs.
    - `GET /api/devices/<guid>` (Token Authenticated) - device summary by GUID, site-scoped for operators.
    - `GET /api/metadata_fields` (Token Authenticated) - list 500 global Agent Metadata Field definitions, default labels, descriptions, and value limits.
    - `PUT /api/metadata_fields/<field_number>` (Admin) - update one global Agent Metadata Field description.
    - `GET /api/devices/<device_id>/metadata_fields` (Token Authenticated) - list all 500 metadata field rows for an in-scope device, including decoded sparse values and modification metadata.
    - `PUT /api/devices/<device_id>/metadata_fields/<field_number>` (Token Authenticated) - update or clear one in-scope device metadata field. Blank value clears the field.
    - `POST /api/devices/<guid>/quarantine` (Admin) - mark a device quarantined, bump its token version, disconnect active WireGuard/VNC runtime state, and block new jobs, VPN, VNC, shell, remote-op, and scheduled transport paths.
    - `POST /api/devices/<guid>/unquarantine` (Admin) - return a quarantined device to active state and bump its token version so stale access tokens cannot continue.
    - `POST /api/devices/<guid>/revoke` (Admin) - mark a device revoked, bump its token version, revoke refresh tokens, and disconnect active WireGuard/VNC runtime state.
    - `POST /api/devices/<guid>/purge` (Admin) - purge a device, revoke stale trust state, remove current-known references, and rewrite scheduled-job targets that referenced the device.
    - `POST /api/devices/agent-maintenance` (Token Authenticated) - queue on-demand updates to current Engine Agent artifact for selected devices. Requests create `agent_maintenance` scheduled-job history and site-worker `agent_maintenance_run` work items; site workers fan out to agents through internal socket bridge.
    - `GET /api/devices/<guid>/agent-updates?operation_id=<operation-id>&limit=<1-100>` (Token Authenticated) - return site-scoped active and historical Agent update operations, structured event timelines, build transition, failure summary, and Scheduled Job correlation.
    - `GET /api/device/details/<hostname>` (Token Authenticated) - full device details, site-scoped for operators, including normalized session inventory with helper readiness fields.
    - `GET /api/device/services/<hostname>` (Token Authenticated) - cached service inventory for an in-scope device.
    - `POST /api/device/services/<hostname>/action` (Token Authenticated) - start, stop, or restart a named service on an in-scope device.
    - `GET /api/device/processes/<hostname>?max_age_seconds=<seconds>` (Token Authenticated) - return a live process snapshot for an in-scope device, optionally forcing a fresher agent snapshot for live polling.
    - `POST /api/device/processes/<hostname>/terminate` (Token Authenticated) - request process termination on an in-scope device.
    - `POST /api/device/software/<hostname>/refresh` (Token Authenticated) - request an immediate software inventory refresh over the device SYSTEM socket.
    - `POST /api/device/software/<hostname>/icon-override` (Token Authenticated) - persist a hotloaded global software icon override for the selected software row and request a software refresh.
    - `POST /api/device/software/<hostname>/uninstall-override` (Token Authenticated) - persist a hotloaded global software uninstall override for the selected software row.
    - `POST /api/device/software/<hostname>/uninstall-block` (Token Authenticated) - persist a hotloaded global uninstall blocklist rule for the selected software row.
    - `POST /api/device/software/<hostname>/uninstall-unblock` (Token Authenticated) - remove matching hotloaded global uninstall blocklist rules for the selected software row.
    - `POST /api/device/software/<hostname>/uninstall` (Token Authenticated) - queue a silent uninstall quick job for a supported installed-software row on an in-scope Windows device.
    - `GET /api/patches/audit` (Token Authenticated) - list normalized patch inventory for all devices visible to the operator, including `active_install_job` when an enabled scheduled patch install already owns a matching KB, patch key, or title. Pending rows can include `patch_policy_*` source fields so Patch List can show the effective policy hierarchy, the specific policy layer whose rule approves each install candidate, and `patch_policy_linked_policies` entries for unique policies whose direct allow or block rules match the update.
    - `GET /api/patches/policies` (Token Authenticated) - list patch policies, optionally filtered by `type=global`, `type=site`, or `type=device_filter`. Rows include `eligible / raw Devices Match Policy Type` count labels, `target_sites` resolved from eligible devices for Device Filter policies, plus `pending_update_count`, compatibility `pending_update_device_count`, and `pending_update_breakdown` entries with per-source `count` and `device_count` values for approved, deferral-ready install candidates grouped by approving rule source layer. `count` is unique KB/update identity count, not per-device install instance count. `device_count` is unique device count for that layer. Parent-approved candidates propagate through the source-to-effective policy hierarchy so site rows include matching child device-filter devices.
    - `POST /api/patches/policies` (Admin) - create a site or device filter patch policy. Windows policy `role_scope` must be `Server` or `Workstation`; global policies are seeded by Borealis and cannot be created manually. Hostname-based device exclusions require `site_id` unless `device_guid` is present.
    - `GET /api/patches/policies/metadata` (Token Authenticated) - policy editor metadata for sites, device filters, Windows role scopes, rule types, match types, exclusions, and defaults. Match types include `title_contains` for case-insensitive substring checks against update titles.
    - `POST /api/patches/policies/evaluate` (Admin) - run policy evaluation for all due policies or a single `policy_id`. Manual UI use is labeled `Run Updates Now` because matching approved updates create immediate patch-install jobs.
    - `GET /api/patches/policies/effective?hostname=<hostname>` (Token Authenticated) - return effective same-role policy hierarchy for one typed Windows device, including inherited exclusion source and override source metadata.
    - `POST /api/patches/policies/conflicts` (Token Authenticated) - preview policy coverage, role-filtered target counts, and conflict state for a draft policy payload.
    - `GET /api/patches/policies/<policy_id>` (Token Authenticated) - get one visible patch policy.
    - `PUT /api/patches/policies/<policy_id>` (Admin) - update a patch policy. Same-layer conflicts return `policy_conflict`; parent block overrides require confirmation. Hostname-based device exclusions require `site_id` unless `device_guid` is present. Global policy role cannot be changed.
    - `DELETE /api/patches/policies/<policy_id>` (Admin) - delete one unlocked patch policy. Global Patch Policies are locked.
    - `POST /api/patches/policies/<policy_id>/preview` (Token Authenticated) - preview targets, role-filtered target/exclusion row counts, dynamic filter conflicts, and parent override warnings for a saved policy.
    - `GET /api/device/patches/<hostname>` (Token Authenticated) - list normalized patch inventory for one in-scope device.
    - `POST /api/device/patches/<hostname>/refresh` (Token Authenticated) - queue an immediate patch inventory refresh over the device SYSTEM socket.
    - `POST /api/device/update-agent/<hostname>` (Token Authenticated) - compatibility route that resolves in-scope device then queues same authoritative `agent_maintenance` Scheduled Job path as bulk/dashboard updates.
    - `POST /api/agent/update/progress` (Device Authenticated) - append one or more bounded structured Agent update events, create hourly changed-build Scheduled Job history when needed, update run/activity terminal state, and emit `agent_update_progress_changed` over Go SSE.
    - `GET /api/device/files/<hostname>/roots` (Token Authenticated) - load the Device Summary `File Management` roots view for an in-scope device.
    - `GET /api/device/files/<hostname>/children?path=<absolute-path>` (Token Authenticated) - list one remote directory for an in-scope device.
    - `POST /api/device/files/<hostname>/upload/conflicts` (Token Authenticated) - preflight upload name conflicts in one remote directory for an in-scope device.
    - `GET /api/device/files/<hostname>/text?path=<absolute-path>` (Token Authenticated) - read one lightweight-editable remote text file for the File Management editor.
    - `POST /api/device/files/<hostname>/text` (Token Authenticated) - save one lightweight-editable remote text file back in place on an in-scope device.
    - `POST /api/device/files/<hostname>/mkdir` (Token Authenticated) - create a remote directory on an in-scope device.
    - `POST /api/device/files/<hostname>/rename` (Token Authenticated) - rename one remote file-system item on an in-scope device.
    - `POST /api/device/files/<hostname>/move` (Token Authenticated) - move remote file-system items on an in-scope device.
    - `POST /api/device/files/<hostname>/paste` (Token Authenticated) - paste copied or cut remote file-system items into a destination directory on an in-scope device.
    - `POST /api/device/files/<hostname>/delete` (Token Authenticated) - delete remote file-system items on an in-scope device.
    - `POST /api/device/files/<hostname>/upload` (Token Authenticated) - stage browser-uploaded files or folder manifests for transfer to an in-scope device.
    - `POST /api/device/files/<hostname>/download` (Token Authenticated) - start a remote file download transfer from an in-scope device.
    - `GET /api/device/files/<hostname>/transfer/<transfer_id>/status` (Token Authenticated) - poll a File Management transfer snapshot.
    - `POST /api/device/files/<hostname>/transfer/<transfer_id>/cancel` (Token Authenticated) - request cancellation for an in-progress File Management transfer.
    - `GET /api/device/files/<hostname>/transfer/<transfer_id>/content` (Token Authenticated) - download a completed File Management transfer artifact through the Engine API from site-worker transfer storage.
    - `GET /api/device/registry/<hostname>/roots` (Token Authenticated) - load the Device Summary `Registry` roots view for an in-scope Windows device.
    - `GET /api/device/registry/<hostname>/children?path=<registry-path>` (Token Authenticated) - list subkeys and values for one registry key on an in-scope Windows device.
    - `POST /api/device/registry/<hostname>/key/create` (Token Authenticated) - create a registry subkey on an in-scope Windows device.
    - `POST /api/device/registry/<hostname>/key/rename` (Token Authenticated) - rename a registry key on an in-scope Windows device.
    - `POST /api/device/registry/<hostname>/key/delete` (Token Authenticated) - delete a registry key on an in-scope Windows device.
    - `POST /api/device/registry/<hostname>/value/create` (Token Authenticated) - create a registry value on an in-scope Windows device.
    - `POST /api/device/registry/<hostname>/value/update` (Token Authenticated) - update a registry value on an in-scope Windows device.
    - `POST /api/device/registry/<hostname>/value/delete` (Token Authenticated) - delete a registry value on an in-scope Windows device.
    - `POST /api/device/description/<hostname>` (Token Authenticated) - update description for an in-scope device.
    - `GET /api/device_list_views` (Token Authenticated) - list saved device views.
    - `GET /api/device_list_views/<int:view_id>` (Token Authenticated) - get saved view.
    - `POST /api/device_list_views` (Token Authenticated) - create saved view.
    - `PUT /api/device_list_views/<int:view_id>` (Token Authenticated) - update saved view.
    - `DELETE /api/device_list_views/<int:view_id>` (Token Authenticated) - delete saved view.
    - `GET /api/sites` (Token Authenticated) - list sites visible to the current operator, plus `public_base_url` / `public_hostname`, Agent binary source, and signed Engine install download metadata for install-command UIs. Site rows include `site_worker_slug` and `site_worker_name` for K3s bridge naming visibility.
    - `POST /api/sites` (Admin) - create site. Rejects site-worker slug conflicts, empty slugs, and slugs longer than 51 characters.
    - `POST /api/sites/delete` (Admin) - delete sites.
    - `GET /api/sites/device_map` (Token Authenticated) - hostname to site map for devices in the current operator's site scope.
    - `POST /api/sites/assign` (Admin) - assign devices to site.
    - `POST /api/sites/rename` (Admin) - rename site. Rejects site-worker slug conflicts, empty slugs, and slugs longer than 51 characters.
    - `POST /api/sites/<site_id>/auto-approval` (Admin) - set or clear temporary site-level enrollment auto-approval.
    - `POST /api/sites/<site_id>/agent-install-links/<platform>/revoke` (Admin) - revoke the current active Agent install link for one platform (`windows-amd64` or `linux-amd64`) and return replacement link metadata with a zeroed counter.
    - `GET /api/repo/current_hash` (Device or Token Authenticated) - current Engine repository hash for optional `repo`, `branch`, and `ttl` query parameters; feature branch refs with slashes are supported. Agent install/update paths do not use this endpoint.
    - `GET /api/agent/hash` (Device Authenticated) - get agent hash.
    - `POST /api/agent/hash` (Device Authenticated) - update agent hash.
    - `GET /api/agent/hash_list` (Admin + Loopback) - list agent hashes (local diagnostics).

    ### Approvals and Install Codes
    - `GET /api/admin/enrollment-codes` (Admin) - list static site enrollment codes.
    - `POST /api/admin/enrollment-codes` (Admin) - deprecated (returns 410; use site APIs).
    - `DELETE /api/admin/enrollment-codes/<code_id>` (Admin) - deprecated (returns 410; use site APIs).
    - `GET /api/admin/device-approvals` (Token Authenticated) - approval queue, scoped to the current operator's assigned sites unless the operator is an admin. Admins can use `status=wrong_code` to list recent agents submitting invalid enrollment codes.
    - `POST /api/admin/device-approvals/<approval_id>/approve` (Token Authenticated) - approve an in-scope device enrollment.
    - `POST /api/admin/device-approvals/<approval_id>/deny` (Token Authenticated) - deny an in-scope device enrollment.

    ### Device Filters
    - `GET /api/device_filters` (Token Authenticated) - list filters.
    - `GET /api/device_filters/metadata` (Token Authenticated) - filter field/operator metadata, including the searchable `Metadata Field` picker definitions.
    - `POST /api/device_filters/preview` (Token Authenticated) - manual filter preview against current inventory, restricted to the current operator's site scope.
    - `GET /api/device_filters/<filter_id>` (Token Authenticated) - get filter.
    - `GET /api/device_filters/<filter_id>/usage` (Token Authenticated) - scheduled-job usage summary.
    - `POST /api/device_filters` (Token Authenticated) - create filter within the current operator's site scope.
    - `PUT /api/device_filters/<filter_id>` (Token Authenticated) - update filter within the current operator's site scope.
    - `POST /api/device_filters/<filter_id>/clone` (Token Authenticated) - clone filter.
    - `POST /api/device_filters/<filter_id>/archive` (Token Authenticated) - archive filter.
    - `POST /api/device_filters/<filter_id>/unarchive` (Token Authenticated) - unarchive filter.
    - `DELETE /api/device_filters/<filter_id>` (Token Authenticated) - delete filter.

    ### Watchdogs and Device Alerts
    - `GET /api/watchdogs` (Token Authenticated) - list watchdog policies within the current operator's site scope.
    - `GET /api/watchdogs/metadata` (Token Authenticated) - watchdog editor metadata for rule types, action types, severities, and scope modes.
    - `POST /api/watchdogs/preview` (Token Authenticated) - resolve targets and preview current watchdog evaluation results.
    - `GET /api/watchdogs/<int:watchdog_id>` (Token Authenticated) - get one watchdog policy.
    - `POST /api/watchdogs` (Token Authenticated) - create a watchdog policy.
    - `PUT /api/watchdogs/<int:watchdog_id>` (Token Authenticated) - update a watchdog policy.
    - `DELETE /api/watchdogs/<int:watchdog_id>` (Token Authenticated) - delete a watchdog policy and its runtime state.
    - `GET /api/watchdogs/incidents` (Token Authenticated) - list watchdog incidents in `open`, `suppressed`, `resolved`, or `all` state within the current operator's visible scope, including queue counts.
    - `POST /api/watchdogs/incidents/<int:incident_id>/acknowledge` (Token Authenticated) - acknowledge an open watchdog incident.
    - `POST /api/watchdogs/incidents/<int:incident_id>/state` (Token Authenticated) - move a watchdog incident between the `open` and `suppressed` queues.
    - `GET /api/devices/<device_id>/watchdogs` (Token Authenticated) - load the device Watchdogs tab payload, including incidents, assignments, and overrides.
    - `POST /api/devices/<device_id>/watchdogs/overrides` (Token Authenticated) - create, update, or clear a per-device watchdog override.

    ### Assemblies and Execution
    - `GET /api/assemblies` (Token Authenticated) - list assemblies.
    - `GET /api/assemblies/<assembly_guid>` (Token Authenticated) - assembly details.
    - `POST /api/assemblies` (Token Authenticated) - create assembly.
    - `PUT /api/assemblies/<assembly_guid>` (Token Authenticated) - update assembly.
    - `DELETE /api/assemblies/<assembly_guid>` (Token Authenticated) - delete assembly.
    - `POST /api/assemblies/<assembly_guid>/clone` (Admin + Dev Mode for protected domains) - clone assembly.
    - `POST /api/assemblies/dev-mode/switch` (Admin) - toggle dev mode.
    - `POST /api/assemblies/dev-mode/write` (Admin + Dev Mode) - flush queued writes.
    - `POST /api/assemblies/import` (Domain write permission) - import legacy JSON assembly.
    - `GET /api/assemblies/<assembly_guid>/export` (Token Authenticated) - export legacy JSON.
    - `POST /api/assemblies/<assembly_guid>/official-update` (Admin) - update one official Aurora assembly from the active catalog.
    - `POST /api/assemblies/official/update-all` (Admin) - sync all official Aurora assemblies, including newly added catalog entries.
    - `POST /api/scripts/quick_run` (Token Authenticated) - quick agent-side script job (`powershell`, `batch`, or `bash`, depending on the target agent platform/runtime) for in-scope devices only; current-user runs may also specify `session_target` (`all_active_sessions` or `specific_session`) plus `target_session_id`.
    - `GET /api/device/activity/<hostname>` (Token Authenticated) - device activity history for an in-scope device.
    - `DELETE /api/device/activity/<hostname>` (Token Authenticated) - clear activity history.
    - `GET /api/device/activity/job/<int:job_id>` (Token Authenticated) - activity record details for an in-scope device activity.

    Playbook execution currently happens through scheduled jobs with `execution_context` set to `local`, `ssh`, `ssh_individual`, `winrm`, or `winrm_individual`.

    ### Scheduled Jobs
    - `GET /api/scheduled_jobs` (Token Authenticated) - list scheduled jobs visible within the current operator's site scope.
    - `POST /api/scheduled_jobs` (Token Authenticated) - create scheduled job with targets constrained to the current operator's site scope.
    - `GET /api/scheduled_jobs/<int:job_id>` (Token Authenticated) - get a scheduled job if it is visible within the current operator's site scope.
    - `PUT /api/scheduled_jobs/<int:job_id>` (Token Authenticated) - update a scheduled job within the current operator's site scope.
    - `POST /api/scheduled_jobs/<int:job_id>/toggle` (Token Authenticated) - enable/disable.
    - `POST /api/scheduled_jobs/<int:job_id>/rerun` (Token Authenticated) - queue a fresh immediate occurrence for an enabled scheduled job.
    - `DELETE /api/scheduled_jobs/<int:job_id>` (Token Authenticated) - delete scheduled job.
    - `GET /api/scheduled_jobs/<int:job_id>/runs` (Token Authenticated) - run history. Active SSH/WinRM readiness rows include `status = Establishing Connection` and `connection_probe_deadline_ts`.
    - `GET /api/scheduled_jobs/<int:job_id>/devices` (Token Authenticated) - device results. SSH/WinRM readiness rows expose `job_status = Establishing Connection` plus `connection_probe_deadline_ts`; scheduled patch install rows include `patch_progress` and may include `display_status_label` while keeping canonical `job_status` unchanged.
    - `DELETE /api/scheduled_jobs/<int:job_id>/runs` (Token Authenticated) - clear run history.
    - `job_kind = onboarding` on scheduled-job create/update creates an automatic local-network onboarding job. Payloads use a `device_onboarding` component and an `onboarding_scope` target. The component accepts `agent_platform` (`linux` or `windows`), `ssh_port`, `windows_port`, `winrm_port`, optional `onboarding_methods` (`smb_scm`, `scheduled_task`, `wmi_dcom`, `winrm`), and optional `onboarding_concurrency` (default `5`). The target accepts `entries` for discovery scope and optional `exclusions` for IP/FQDN/CIDR/range blacklist entries.
    - `job_kind = patch_install` on scheduled-job create/update creates a Windows patch install job. Payloads use one `patch_install` component with `patch_key`, optional `kb`, `title`, `source`, `classification`, `severity`, and `metadata`; targets are normal scheduled-job device/filter targets scoped to the operator. Execution uses system context and stores per-device result/output in Scheduled Job history.
    - `POST /api/onboarding/jobs/<int:job_id>/redeploy` (Token Authenticated) - delete prior run history for one onboarding job and dispatch a fresh immediate onboarding occurrence.
    - `GET /api/onboarding/jobs/<int:job_id>/targets` (Token Authenticated) - per-target onboarding status, SSH port, approval reference, approval id, current approval status when available, and a persistent `timeline`/`events` array of sanitized task events with status, task, start/finish timestamps, and stdout/stderr snippets.
    - `POST /api/internal/job-scheduler/worker-authority` is internal to the protected build. The caller uses its projected Pod bearer and trusted HTTPS edge. The API validates a fixed request of at most 4096 bytes with the installation, deterministic Worker and Site, Pod, node, route generation, effect, kind, Agent, job, token and nonce digests and a fresh challenge. The response binds the challenge and exact request digest to the existing owner's generation, open epoch, observed SQL time and deadline. A positive result cannot replace the original charge or authorize a different dispatch. After admission closes, a Worker retains terminal evidence and can only settle it through the normal result protocol once the underlying database is safe.
    - `POST /api/internal/job-scheduler/agent-result` accepts only a clustered Site Worker's Pod-bound bearer. The fixed report contains the positive site, generation and job IDs, Pod and Agent UUIDs, 32-hex operation token, terminal status, and UTF-8 stdout/stderr up to 256 KiB each. The canonical receipt is limited to 1 MiB. HTTP 202 means staged. HTTP 200 returns the elected scheduler's exact committed acknowledgement. HTTP 409 with `operation_specific_receipt` directs the authenticated worker to its existing handler for a different operation. Other failures leave the Agent's receipt pending.

    - `POST /api/internal/job-scheduler/worker-shell` is a cluster-only HTTP/1.1 upgrade (`borealis-shell-v1`). Requires the Pod-bound bearer verified by the Operator and the Engine-signed shell approval. No browser origin or query parameters. The JSON body is limited to 20 KiB with exactly four fields. `pod_uid` is a UUID, `job_id` is a positive safe integer, `token` is a 32-character lowercase hex operation identifier and `approval` is a signed session token up to 16 KiB. No client-selected host or port. The VIP owner checks active placement, ungranted shell operation, assigned device and local peer before switching protocols. Readiness probes, one matching bind, granted shell input and close are the only accepted worker frames. See [Remote Shell](../../Using%20the%20Platform/remote-shell.md).
    - Except for the worker result and shell routes, internal job-scheduler endpoints under `/api/internal/job-scheduler/*` are HMAC-authenticated with the Engine secret and are not public operator APIs. They let workers fetch decrypted credentials at execution time, fetch the Engine public base URL, ask `api-backend` to emit host-service events over existing agent sockets, start workflow runs, and bridge WireGuard session lookup/preparation for scheduled Ansible dispatch.

    ### Notifications
    - `POST /api/notifications/notify` (Token Authenticated) - broadcast toast notification.

    ### VPN and Remote Access
    - `POST /api/tunnel/connect` (Token Authenticated) - ensure WireGuard tunnel material for an in-scope agent.
    - `GET /api/tunnel/status` (Token Authenticated) - tunnel status by in-scope agent.
    - `GET /api/tunnel/active` (Token Authenticated) - list active tunnels visible in the current operator's site scope.
    - Clustered API replicas use shared PostgreSQL session rows for connect/status, Agent-ready callback, scheduler admission, activity, and transport confirmation. One replica restart or edge-owner change therefore keeps active tunnel identity and readiness. Signed tunnel tokens are regenerated and never persisted.

    ### Remote Desktop
    - `POST /api/agent/vnc/ensure` (Device Authenticated) - ensure always-on VNC tunnel/readiness state and return listener/session metadata for the agent without caching or echoing the VNC password.
    - `POST /api/agent/rdp/ensure` (Device Authenticated) - ensure native Windows RDP role and return Agent/Engine WireGuard `/32` firewall scope plus service/listener health.
    - `GET /api/vnc/viewers` (Token Authenticated) - report Apache Guacamole availability plus supported `vnc` and `rdp` protocols; default protocol is `vnc`.
    - `POST /api/vnc/establish` (Token Authenticated) - establish remote desktop session for in-scope device. Optional `viewer` accepts `guacamole`. Optional `protocol` accepts `vnc` or `rdp` and defaults to `vnc`. RDP requires positive `credential_id` or manual `rdp_username`, `rdp_password`, and optional `rdp_domain`. VNC banner-readiness failures return stable error `vnc_backend_no_rfb_banner` with `probe_stage` (`dial_failed`, `banner_read_timeout`, `banner_short_read`, or `invalid_banner`), `probe_attempts`, and `probe_elapsed_ms`; raw socket errors remain Engine-log only.
    - `POST /api/vnc/disconnect` (Token Authenticated) - leave or close selected `vnc` or `rdp` session for in-scope device.
    - `POST /api/vnc/handoff` (Token Authenticated) - reassign session-owner metadata inside an active shared VNC collaboration session.
    - `GET /api/vnc/sessions` (Token Authenticated) - list active VNC collaboration sessions visible within the current operator's site scope.
    - `POST /api/vnc/session` (Token Authenticated) - legacy alias for establish.

    ### Remote Shell
    - `POST /api/shell/establish` (Token Authenticated) - establish remote shell session for an in-scope device.
    - `POST /api/shell/disconnect` (Token Authenticated) - disconnect remote shell session for an in-scope device.

    ### Server Info and Logs
    - `GET /api/server/time` (Operator Session) - server clock.
    - `GET /api/server/timezones` (Operator Session) - current Engine timezone metadata for Server Info. Timezone mutation is not supported by this endpoint.
    - `GET /api/server/overview` (Admin) - consolidated Engine host overview used by the Server Info dashboard, including Compose-backed and K3s-backed service state in container mode, WebUI traffic owner/upstream metadata, retired Compose workload state when K3s owns a route, public cert status, live operator sessions, WireGuard runtime state, Aegis state, and host resource basics.
    - `GET /api/server/workers` (Admin) - active and recent scheduler/site-worker state, all site names plus total/online device counts, recent assigned work, short Docker container IDs, normalized Docker stats, K3s Metrics Server CPU/RAM stats for bridge workers when `borealis-operator` can read podmetrics, and optional Docker inspect size metadata when Docker metadata is available.
    - `GET /api/server/site-worker-settings` (Admin) - read the profile-managed site-worker scheduled-lane task concurrency limit.
    - `POST /api/server/services/<service_key>/action` (Admin) - queue a detached runtime service action through `job-scheduler`; supported K3s workload restarts route through `borealis-operator`, and K3s WireGuard reconcile routes through the mounted control socket. Docker/Compose helper actions are retired after Stage 11. Supported actions are `api-backend restart`, `webui-frontend restart`, `postgres-db restart`, `remote-desktop-guacd restart`, `traefik-edge reload`, and `wireguard-tunnel reconcile`. WebUI rebuilds are CLI-only through `Engine.sh --network-mode public|local --service webui-frontend rebuild prod|dev`.
    - `POST /api/server/services/<service_key>/restart` (Admin) - queue a detached `systemd-run` restart for `borealis_engine`, `borealis_traefik`, or a `postgresql_cluster` instance on non-container/systemd installs. Container service operations use `Engine.sh --service ...`.
    - `POST /api/server/wireguard/recover` (Admin) - queue a WireGuard tunnel reconcile when active VPN sessions exist.
    - `GET /api/server/cluster` and `GET /api/server/cluster/events` (Admin) - cluster roles, node/probe/release state, quorum, HMR, operations, and event history.
    - The Admin cluster snapshot returns `cluster_profile_eligible` for the Enable Cluster control. Conversion validates the installed Enterprise Clustered profile and the 16-vCPU, 46.86-GB guest-visible minimum before queueing the operation. Both SSH joining targets must independently meet the same floor and pass workload-specific readiness checks.
    - `POST /api/server/cluster/enable`, `/invitations`, `/admissions/{id}/approve`, and `/membership/scale` (Admin) - gated enablement and paired `1 -> 3` membership workflow. Enable accepts only private `cluster_vip` IPv4; API derives current Kubernetes node name, host management IPv4, AMD64 architecture, and commit-pinned stable or `dev-<SHA-prefix>` baseline from runtime metadata. Scale accepts `desired_size=3` only. Invitation creation/consumption and admission approval require active size one; requests that could form five-plus membership fail closed.
    - `POST /api/server/cluster/nodes/{id}/maintenance`, `/nodes/{id}/remove`, `/postgres/switchover`, and `/postgres/emergency-failover` (Admin) - node/database maintenance operations. Current release removal starts from three active nodes only. Normal `3 -> 1` remove requires distinct canonical paired node and exact `REMOVE NODE PAIR`; emergency remove requires exact external-power-fence and removal acknowledgements. These acknowledgements allow an Admin to supersede an uncertain automatic startup repair on that exact Engine. The removal retains the original Kubernetes and Ubuntu identities across retries. Shrinking from five-plus membership remains future roadmap work.
    - `GET /api/server/cluster/releases` (Admin) - published GitHub stable and qualification release catalog with immutable SHA, `stable|qualification` channel, ancestry result, and compatibility result. Qualification requires `YYYY.MM.REVISION[.HOTFIX]-rc.N` plus GitHub prerelease status; stable tag requires normal release status.
    - `GET /api/server/cluster/releases?channel=development` (Admin) lists local digest-bound snapshots and their compatibility with the current member baseline. An opted-in coordinator can queue a whole-cluster snapshot update with `POST /api/server/cluster/updates`, the exact `dev-<64 lowercase hex digits>` ID and typed `DEPLOY DEVELOPMENT`. A single active Engine also requires `ACCEPT OUTAGE`. Full validation is recorded as pending.
    - `POST /api/server/cluster/hmr/start`, `/hmr/exit`, and `/updates` (Admin) - exclusive cluster-wide HMR, rolling Engine release, or distinct ordered K3s workflow. Stable Engine update accepts node or all scope with exact `UPDATE CLUSTER`. Qualification Engine update accepts all scope only with exact `DEPLOY QUALIFICATION`. K3s update accepts stable `vX.Y.Z+k3sN`, all scope only, exact `UPDATE K3S`, and one-node outage acknowledgement.
    - `POST /api/server/cluster/operations/{id}/retry` and `/cancel` (Admin) - explicit recovery for halted operations.
    - `POST /api/bootstrap/cluster/join` and `GET /api/bootstrap/cluster/join/{id}/events` (Invitation Authenticated) - bounded one-use node enrollment and approval event polling.
    - `/api/server/logs*` (Admin) - retired log access surface. Authenticated administrators receive `410 Gone`; log inspection is CLI-only through [Engine Log Access](../../Using%20the%20Platform/engine-log-management.md).

    ### Related documentation

    - [Engine Runtime](../Core%20Runtimes/engine-runtime.md)
    - [Managing Engine Clusters](../../Engine/managing-engine-clusters.md)
    - [Database Reference](db-reference.md)
    - [Device Auditing](../../Using%20the%20Platform/device-auditing.md)
    - [Watchdogs](../../Using%20the%20Platform/watchdogs.md)
    - [Alerts](../../Using%20the%20Platform/alerts.md)
    - [Assemblies](../../Using%20the%20Platform/Assemblies/assemblies.md)
    - [Scheduled Jobs](../../Using%20the%20Platform/scheduled-jobs.md)
    - [Remote Shell](../../Using%20the%20Platform/remote-shell.md)
    - [Software Icon Overrides](../software-icon-overrides.md)
    - [Software Uninstall Overrides](../software-uninstall-overrides.md)
    - [Software Uninstall Blocklist](../software-uninstall-blocklist.md)

    ### Where endpoints are defined
    - Production public routes are registered in Go domain files under `Data/Engine/Containers/api-backend/cmd/api-backend/`.
    - `Data/Engine/Containers/api-backend/cmd/api-backend/main.go` composes route groups and shared authentication boundaries.
    - Generated [API Route Inventory](api-route-inventory.md) records every literal mux route, source location, class, auth classification, and focused-test linkage.

    ### How to keep this doc accurate
    - When you add or remove a route, update:
      1) The Go domain source and focused route test.
      2) This `api-reference.md` page.
      3) The domain page (example: `device-auditing.md`).
      4) `Tests/manifests/api-routes.json` through `python3 Tests/tools/generate_api_route_inventory.py`.

    ### Quick discovery workflow
    - Run `python3 Tests/policy/check_api_routes.py` to compare Go mux registrations with committed inventory and rendered reference.
    - Cross-check auth requirements in each handler (`requireUser`, device authentication, administrator checks, or narrow internal HMAC contract).
    - If a route is Socket.IO only, document it in the relevant domain page instead of this REST list.

    ### Auth labels used in this doc
    - No Authentication: open endpoints (rare).
    - Token Authenticated: operator session or bearer token.
    - Device Authenticated: agent JWT access token.
    - Admin: operator must have Admin role.

    ### Agent update input contract

    - `device_guid` is canonical GUID path input. `operation_id` is identifier-class text capped at 128 characters in body/query. Agent Updates frontend does not expose free-form entry for either value; backend validates both before storage or lookup.
    - `source` is enum-class text: `operator_initiated` or `hourly_update_checker`. `requested_by` is attribution text capped at 128 characters. Build identifiers are bounded to 128 characters.
    - Progress `event_id` is required opaque event identity capped at 256 characters. `phase_id` and optional `parent_phase_id` are phase identifiers capped at 96 characters. `state` and `terminal_status` use closed enums.
    - `summary` is diagnostic display text capped at 240 characters; `detail` is diagnostic display text capped at 1024 characters. Agent and Engine remove NULs, bound lengths, and redact access-token, refresh-token, private-key, and password labels. Frontend renders values as React text, never HTML. Focused Engine and WebUI tests cover validation, redaction, deep links, and topology mapping.

    ### Example update scenario
    - You add `POST /api/devices/retire`:
      - Add handler and registration to relevant Go domain file under `Data/Engine/Containers/api-backend/cmd/api-backend/`.
      - Add the endpoint under the Devices and Inventory section here.
      - Update `device-auditing.md` with behavior and UI impact.
      - Add focused test and regenerate route inventory.
