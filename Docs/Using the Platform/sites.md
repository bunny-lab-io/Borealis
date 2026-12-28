# Sites

Sites group devices for enrollment, operator visibility, targeting, onboarding, and organization. Create sites before enrolling agents so every new device lands in the right operational boundary.

<figure class="bo-screenshot">
  <img src="../Reference/images/repo_screenshots/Site_List.png" alt="Borealis Site List" loading="lazy">
  <figcaption>Sites group devices for enrollment, operator visibility, targeting, and organization.</figcaption>
</figure>

## Create Site

1. Open `Sites > Sites`.
2. Select `Create Site`.
3. Enter name and optional description.
4. Save.
5. Expand the site install-link drawer when deploying agents for that site.

Each site has its own enrollment code. Agent enrollment uses the selected Engine URL and site enrollment code. Internal-Only Engine enrollments also include Borealis local CA data so the Agent can validate the Engine FQDN without disabling TLS verification. Internal-Only enrollments also include an Engine IP fallback so agents without private DNS can enroll and reconnect while keeping the FQDN as the trusted HTTPS identity. Linux agents also use that fallback to start WireGuard when endpoint DNS fails. The copied install command uses the supplied public CA for the initial HTTPS download. On Windows the Internal-Only command uses `curl.exe`. If DNS lookup fails, the command retries at the fallback IP and verifies the same hostname. A failed download stops before the Agent runs.

On Windows, use a current `curl.exe` with Schannel for an Internal-Only installation. The Engine’s private certificates do not publish a revocation list. The copied command allows missing revocation information for this download only. It still checks the certificate chain, hostname, validity dates and known revocations. If verification fails, check the Engine name, device clock and CA. Never disable TLS verification or paste the full command into a support ticket.

For an Internal-Only cluster, the Engine hostname must point to the cluster VIP from the device. A public DNS answer can send the installer to a different server even when the name lookup succeeds. Check name resolution on the device you are enrolling. A hosts-file entry on the workstation where you copied the command applies only to that workstation. Use internal DNS for the VIP or, if appropriate, a hosts-file entry on the individual device. Confirm the device no longer resolves the name to a different server before retrying.

!!! tip

    For a Linux download that reports `wrong version number`, check the destination and any HTTPS proxy first. A successful lookup can still point to the wrong listener. The copied command only uses the fallback for a failed lookup. Overriding the download destination alone leaves the running Agent using the original name resolution. Keep the Engine hostname and certificate checks intact.

Choose the matching platform on an approved x64 endpoint. Use an elevated PowerShell session on Windows or a root-capable shell on a systemd Linux host. Confirm the Site and certificate trust before running the command. Check the [Agent runtime requirements](../Reference/Core%20Runtimes/agent-runtime.md), including WireGuard dependencies, before installing on an existing machine. Linux inventory and refresh work without enabling software changes or patching.

The install-link drawer uses the current Engine-compiled Agent artifact only. Engine deploys rebuild that artifact from checked-out `Data/Agent` source on Engine host. Links use signed, non-enumerable Engine download URLs. Agent binaries are never fetched from GitHub.

In a cluster, every serving Engine uses the original Engine’s published build to generate the Windows and Linux links. If the selected archive is missing or differs from the published build, the drawer shows the installer as unavailable.

Use the download icon beside a site name to expand the in-grid install-link drawer. The drawer shows a nested Agent install-link table for Windows and Linux, including Agent type, Agent compile date, issue time, expiry, download count, and last successful download. Agent compile date is Engine artifact build time. Platform status shows whether Engine-compiled Agent link is `Up-to-Date`, still `Compiling...`, `Out-of-Date`, or waiting while Borealis is `Sending to Site Worker...`. Select `Install on Windows` or `Install on Linux` to copy that platform's full Engine download command. Platform row action can revoke that platform link. Revoke replaces only that platform link and leaves other platform link active.

Use `Network-Based Device Onboarding` from a site row action menu when the Engine should attempt local-network agent installation against Linux or Windows targets for that site.

Site names also feed K3s bridge site-worker pod names. Borealis strips symbols, converts whitespace to dashes, and requires the resulting worker slug to be unique and no longer than 51 characters. For example, `Bunny's Lab` becomes `site-worker-bunnys-lab`.

## Assign Devices

Use site assignment actions when a device was approved without the expected site, moved between customers, or needs admin review. Devices without site assignment are admin-only.

## Network-Based Device Onboarding

Use `Network-Based Device Onboarding` from the Sites row action menu when the Engine should attempt local-network agent installation against Linux or Windows targets.

Onboarding jobs still send agents through Device Approvals. Successful remote install means the agent reached Borealis, not that it is trusted yet.

## Read Worker Resource Usage

The Sites grid shows live resource usage for each active site-worker when Engine runtime metadata is available. Docker-backed workers show CPU, RAM, NET, and DISK mini-trends. K3s bridge workers show CPU and RAM from Metrics Server through `borealis-operator`.

Resource mini-trends refresh with the site-worker payload every 5 seconds and keep only the last 60 seconds in the browser. On page load, Sites renders site records first, then starts worker polling immediately after the first render without blocking site names or descriptions. Site Worker Container shows `Polling Site Worker Metrics` and Connected Devices shows `Analyzing Agent Connections` until the first successful worker payload arrives. Mini-trends and connection bars display as soon as Docker stats or K3s pod metrics are available. K3s Metrics Server does not provide pod network or filesystem stats, so K3s bridge rows render CPU/RAM only. Navigating away from Sites clears that short history. Sites with no active site worker show `Site Worker Not Running`.

The Connected Devices bar uses the last known connected breakdown for a short grace window before showing an all-reconnecting state. This prevents one missed site-worker heartbeat or zero-connected poll from briefly making healthy sites look broken.

Select any colored section of the Connected Devices bar, or its `Connected`, `Reconnecting`, or `Offline` label, to open Device Inventory filtered to that site and connection status. `Reconnecting` means the Agent heartbeat is still reaching the Engine, but the site-worker management socket has not reattached yet.

!!! tip

    Keep one site per customer, lab, or security boundary. Filters and scheduled jobs become easier to reason about when site scope matches real ownership.

??? example "Detailed Codex Breakdown"

    ### API endpoints

    - `GET /api/sites` - list visible sites and install-command metadata.
    - `POST /api/sites` - create site.
    - `POST /api/sites/delete` - delete sites.
    - `GET /api/sites/device_map` - hostname-to-site map.
    - `POST /api/sites/assign` - assign devices to site.
    - `POST /api/sites/rename` - rename site.
    - `POST /api/sites/<site_id>/auto-approval` - set or clear temporary site auto-approval.
    - `GET /api/agent/install/download/{platform}?site_id=<id>&artifact=<artifact_id>&expires=<rfc3339>&download_signature=<signature>` - signed, no-session Agent binary download used by Engine-compiled site install commands. Supported platforms are `windows-amd64` and `linux-amd64`.
    - `POST /api/sites/{site_id}/agent-install-links/{platform}/revoke` - admin-only platform link revoke. Supported platforms are `windows-amd64` and `linux-amd64`; the response includes replacement metadata for the same site/platform.
    - `GET /api/server/workers?history_seconds=300` - active/recent worker state used by Sites, including K3s CPU/RAM pod metrics when `borealis-operator` can read Metrics Server and legacy Docker metadata only when an explicit Docker metadata endpoint is configured during migration.

    ### Related documentation

    - [Device Approvals](device-approvals.md)
    - [Site Assignments](site-assignments.md)
    - [Scheduled Jobs](scheduled-jobs.md)
    - [Database Reference](../Reference/Data%20and%20Schema/db-reference.md)

    ### Source map

    - Site API: `Data/Engine/Containers/api-backend/cmd/api-backend/sites.go`
    - Agent install download API: `Data/Engine/Containers/api-backend/cmd/api-backend/agent_update.go`
    - Sites UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Sites/Site_List.jsx`
    - Shared row context menu: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Row_Context_Menu.jsx`
    - Device List UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Device_List.jsx`
    - Site assignment UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Sites/Site_Assignment.jsx`

    ### Runtime behavior

    - Sites live in `sites`.
    - Device membership lives in `device_sites`.
    - Enrollment codes live on `sites.enrollment_code`.
    - The original Engine publishes its selected Agent build ID, SHA-256, size and compile time in `borealis-agent-publisher` after active API reconciliation and during an Agent-only rebuild. It verifies the selected archive on the shared volume first. If a copy is needed, it checks the temporary file against the publisher digest before replacing the archive. Each API replica reads the projected selection and checks the archive on `borealis-agent-artifacts` before offering links. The local publisher configuration remains the standalone and backup source.
    - Active Engine install link state lives in `engine.site_agent_install_links`. Borealis keeps one active Windows row and one active Linux row per site. Expired, revoked, or artifact-stale rows are retained for audit and replaced automatically when `GET /api/sites` builds install metadata.
    - `GET /api/sites` returns install/download metadata: `public_base_url`, `public_hostname`, `deployment_profile`, `engine_ca_required`, Internal-Only `engine_ca.pem_b64`, Internal-Only `server_ip_fallback`, `agent_binary_source=engine`, and `agent_install_artifact` with Engine cache availability, link-state availability, build status, artifact identity, desired Agent build ID, and artifact `compiled_at`. Site rows include `site_worker_slug`, `site_worker_name`, and `agent_install_downloads` for signed per-site platform download URLs when Engine artifact is usable.
    - Engine deploys run `Data/Agent/build-agent.sh` against the staged source and package the resulting Windows/Linux binaries into `Engine/Services/api-backend/cache/AgentUpdates`. Engine-compiled Agent artifact identity is derived from the `Data/Agent` source tree digest, not the broader Engine Git commit. This prevents a dirty or locally edited Agent source tree from reusing an older cached Agent binary. `compiled_at` is written when the deploy packages the artifact and never falls back to `promoted_at` or `refreshed_at`.
    - Sites renders install-link details as a synthetic full-width AG Grid row below expanded site row. That row contains a nested two-row AG Grid for `windows-amd64` and `linux-amd64`; Agent type cell copies full Engine-hosted platform install command, and per-platform context action revokes current link. Platform status derives from Engine build/cache state, active link artifact identity, and current site-worker readiness. Borealis keeps one API-owned Agent cache shared through hostPath mounts, not separate binary copies per site worker. `Engine.sh --redeploy-agent-binaries` rotates outdated worker runtime images only after publishing that shared cache.
    - In `Sites/Site_List.jsx`, `normalizeInstallEngineCA` retains the explicit Internal-Only profile. Only Windows downloads requiring that local CA use [curl’s Schannel best-effort revocation option](https://curl.se/docs/manpage.html#--ssl-revoke-best-effort). This applies to the primary request and the DNS-only fallback, both with the supplied CA and zero redirects. A certificate error stops execution. Public trust, Linux and Agent runtime TLS behavior remain unchanged.
    - Agent install download URLs expose readable `site_id`, `artifact`, and `expires` query fields plus `download_signature`. The signature is calculated over those visible fields, platform, hidden `link_nonce`, and the current site enrollment-code hash, so changing visible fields, rotating the site enrollment code, or revoking the active link invalidates the URL. The default URL TTL is 24 hours and can be tuned with `BOREALIS_AGENT_INSTALL_DOWNLOAD_TOKEN_TTL_SECONDS`.
    - Successful signed-query binary responses increment `download_count` and `last_downloaded_at` on the active link row. Invalid, expired, revoked, tampered, and legacy-token requests do not increment counters.
    - `agent_update.go` still accepts the older `/api/agent/install/download/{token}/{platform}` shape for already-issued URLs until they expire. New Site install commands should use the readable signed-query shape, and the UI does not display legacy token URLs.
    - `POST /api/sites` and `POST /api/sites/rename` reject names whose normalized K3s worker slug is empty, longer than 51 characters, or duplicates another site's slug.
    - Operators with no assigned sites see no normal device/site inventory unless they are admins.
    - Site-worker resource usage comes from Docker stats/Docker inspect for Docker-backed workers and K3s Metrics Server podmetrics for K3s bridge workers. Sites does not fetch worker metrics from the route loader; browser polling starts immediately after the page renders and continues every 5 seconds.
    - Docker rows render CPU, RAM, NET, and DISK. K3s rows render CPU/RAM only because Metrics Server does not expose pod network counters or writable-layer disk usage.
    - The Connected Devices bar caches the last non-zero connected breakdown in browser state and reuses it for brief zero-connected worker polls. Sustained zero-connected payloads still render as reconnecting after the grace window.
    - Connected Devices bar segments and labels deep-link to `/devices?site=<site_id>&status=<connected|disconnected|offline>`. The `disconnected` URL token is preserved for compatibility, but Device Inventory renders those API-online, socket-missing devices as `Reconnecting`.
