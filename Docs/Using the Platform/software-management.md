# Software Management

Software Management helps operators audit installed applications, refresh software inventory, run supported uninstall actions, and govern global software metadata fixes.

<figure class="bo-screenshot">
  <img src="../Reference/images/repo_screenshots/Installed_Software.png" alt="Borealis Installed Software inventory" loading="lazy">
  <figcaption>Installed Software shows per-device package state and software actions.</figcaption>
</figure>

## Audit Software

- Open `Alerting & Reporting > Software Audit` for fleet-level software review.
- Open a device and select `Installed Software` for device-level software inventory.
- Use filters and sorting to find package name, version, source, publisher, or installation metadata.
- Device-level `Installed Software` shows `Install Date` when endpoint inventory includes that metadata. Some dates are exact, and some are estimated from endpoint timestamps when installer metadata is missing.

**Linux supports inventory and refresh only.** Package installation, removal and updating are deferred. Windows uninstall actions and overrides are unavailable on Linux.

On Linux, Installed Software lists native packages from dpkg, RPM or pacman. On Arch Linux and CachyOS, the Agent reads package names and versions with `pacman -Q`. Select **pacman** in Software Audit's source filter to see those packages across devices.

## Refresh Inventory

Select `Query Software Changes` on either platform. Wait for the device to report a new snapshot before checking the results. A queued request alone does not confirm a refresh.

## Uninstall Software

1. Open a Windows device.
2. Open `Installed Software`.
3. Select `Uninstall` on an eligible row.
4. Review the target and confirm the action.
5. Track output in Activity History and refresh software inventory after completion.

Borealis only exposes uninstall when it can build a supported unattended uninstall plan.

## Manage Global Overrides

Right-click a Windows software row to create the following overrides.

- Global icon overrides.
- Global uninstall overrides.
- Global uninstall blocks.
- Uninstall unblock rules.

These hotload immediately in the Engine. Commit file-backed rules later when they should ship with Borealis.

??? example "Detailed Codex Breakdown"

    A software report replaces the device snapshot and the searchable package rows in one PostgreSQL transaction. A status or service report that omits software preserves the last package inventory.

    ### API endpoints

    - `POST /api/device/software/<hostname>/refresh` - request fresh software inventory.
    - `POST /api/device/software/<hostname>/icon-override` - save hotloaded icon override.
    - `POST /api/device/software/<hostname>/uninstall-override` - save hotloaded uninstall override.
    - `POST /api/device/software/<hostname>/uninstall-block` - save hotloaded block rule.
    - `POST /api/device/software/<hostname>/uninstall-unblock` - remove matching block rules.
    - `POST /api/device/software/<hostname>/uninstall` - queue supported uninstall quick job.
    - `GET /api/agent/software-management/overrides` - agent override payload fetch.

    ### Related documentation

    - [Software Icon Overrides](../Reference/software-icon-overrides.md)
    - [Software Uninstall Overrides](../Reference/software-uninstall-overrides.md)
    - [Software Uninstall Blocklist](../Reference/software-uninstall-blocklist.md)
    - [Device Filters](device-filters.md)
    - [API Reference](../Reference/Data%20and%20Schema/api-reference.md)

    ### Source map

    - Installed Software UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Installed_Software.jsx`
    - Software APIs: `Data/Engine/Containers/api-backend/cmd/api-backend/software.go`, `software_audit.go`, and `software_uninstall_dispatch.go`
    - Override loaders: `Data/Engine/Containers/api-backend/cmd/api-backend/software_overrides.go` and `agent_reads.go`
    - Agent software role: `Data/Agent/internal/roles/software_management/`

    ### Runtime behavior

    - Linux publishes names, versions and the native package source. The Agent reads the installed state from dpkg, the version and release from RPM or the version string from pacman. It excludes residual configuration and incomplete dpkg installations. Compare the refreshed rows with native output from the same endpoint.
    - Device Summary keeps the refresh path on Linux and omits uninstall, history polling for uninstall jobs and Windows row overrides. Fleet grouping separates platforms even when displayed names match. The API independently rejects non-Windows uninstall requests before creating an activity or dispatching work.

    - Agent publishes raw software blobs for device detail display.
    - Windows Agent software inventory stores install dates as `metadata.install_date` with `metadata.install_date_source` and `metadata.install_date_confidence`.
    - Windows install-date collection prefers exact installer metadata, then falls back to MSI product info, uninstall registry key LastWriteTime, install folder creation time, display icon file creation time, quiet uninstall command file creation time, and uninstall command file creation time.
    - The device-level Installed Software UI formats `metadata.install_date` into the `Install Date` column and exposes source/confidence in a tooltip.
    - Engine normalizes rows into `device_software_inventory` for reliable filtering.
    - Uninstall actions run through signed quick-job execution and write Activity History.
    - Override and blocklist JSON paths are runtime configuration selected by `BOREALIS_SOFTWARE_ICON_OVERRIDES_PATH`, `BOREALIS_SOFTWARE_UNINSTALL_OVERRIDES_PATH`, and `BOREALIS_SOFTWARE_UNINSTALL_BLOCKLIST_PATH`; they are not API source files.
