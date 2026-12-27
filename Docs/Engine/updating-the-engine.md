# Updating the Engine
Use this page to update a standalone Engine installed from the first clustering release or a compatible later stable release.

!!! warning "Check the original installation first"
    Earlier standalone releases, including `2026.08.7`, have no supported in-place upgrade to the clustering generation. Keep the original installation, data and recovery material intact. [Install a new Engine](deploying-the-engine.md) on a clean host with independent storage and trust. Do not point the new installer at the old database, copy the old checkout over it or use restore as a migration procedure.

Back up the database and recovery material off the host. Record an existing device or Site for verification. Use the original installation directory and network mode for a compatible update. If the launcher cannot determine membership or database ownership, stop and recover access to the original installation. Changing directories or removing an existing volume is unsafe.

!!! warning "Clustered Engines"
    Do not run host-by-host `git pull` or direct production deploy on clustered Engine. Use **Admin > Cluster Management > Updates** so Borealis pins immutable release SHA, drains one node, transfers roles, validates candidate, and restores service before moving to next node. See [Managing Engine Clusters](managing-engine-clusters.md).

After a clustered update changes the Site Worker software, a worker finishes its current work before Borealis replaces it. Agents reconnect to the new worker automatically. You can follow the move on the **Nodes** tab in **Cluster Management**.

!!! info "Expected path"
    Run these commands from Engine host. Choose release version explicitly and keep same network mode used during install. Standalone bootstrap verifies selected identity but does not choose version for operator; Cluster Management separately limits cluster choices to compatible same-or-newer releases.

Review the installer for your selected release before running the update command.

=== "Public"

    ```sh
    BOREALIS_RELEASE="YYYY.MM.REVISION" && curl --fail --location --proto '=https' --tlsv1.2 --output Install-Engine.sh "https://github.com/bunny-lab-io/Borealis/releases/download/${BOREALIS_RELEASE}/Install-Engine.sh" && sudo bash Install-Engine.sh --release "$BOREALIS_RELEASE" --network-mode public
    ```

=== "Local"

    ```sh
    BOREALIS_RELEASE="YYYY.MM.REVISION" && curl --fail --location --proto '=https' --tlsv1.2 --output Install-Engine.sh "https://github.com/bunny-lab-io/Borealis/releases/download/${BOREALIS_RELEASE}/Install-Engine.sh" && sudo bash Install-Engine.sh --release "$BOREALIS_RELEASE" --network-mode local
    ```

Installer requires stable `YYYY.MM.REVISION` or `YYYY.MM.REVISION.HOTFIX` tag backed by published, non-prerelease, immutable GitHub release. It verifies release assets and exact tag commit before replacing checked-out source. No stable update command resolves `latest` or falls back to `main`.

!!! warning "Local changes"
    Stable update resets tracked source to selected release commit and removes untracked source outside preserved `Engine`, `Engine.old`, and `Agent` runtime roots. Review and commit development changes before update.

!!! info "GitHub unavailable"
    New release install or update stops before source changes when GitHub release metadata or assets cannot be verified. Existing standalone Engine can still reconcile its already checked-out release with local `sudo bash Engine.sh --network-mode public|local deploy prod` command.

Every redeploy rebuilds Engine-hosted Agent artifact from `Data/Agent` on Engine host. Sites install links and Agent updates use that artifact exclusively; Borealis does not publish or retrieve Agent binaries through GitHub.

When only Agent source changed, use `bash Engine.sh --redeploy-agent-binaries` from [Engine Maintenance Commands](engine-maintenance-commands.md). It publishes current binaries and rotates outdated active site workers without rebuilding or redeploying unrelated Engine workloads.

??? note "Optional: Development Redeploy"
    Use development mode only when testing WebUI or Engine changes interactively. Development deploys refresh the HMR runtime source from staged WebUI source under `Data/Engine/Containers/webui-frontend/data/web-interface/`.

    For frontend-only work, prefer the scoped HMR workflow in [WebUI HMR Development](webui-hmr-development.md). It keeps API, scheduler, PostgreSQL, Traefik, WireGuard, and guacd workloads untouched when their inputs have not changed.

    === "Public"

        ```sh
        cd /opt/Borealis
        git pull --ff-only
        sudo bash Engine.sh --network-mode public deploy dev
        ```

    === "Local"

        ```sh
        cd /opt/Borealis
        git pull --ff-only
        sudo bash Engine.sh --network-mode local deploy dev
        ```

## Verify the update

Sign in with your existing administrator account. Verify the installed version, the device or Site you recorded and Agent connectivity. For a supported move from standalone to clustered operation, follow [Managing Engine Clusters](managing-engine-clusters.md) after the standalone checks pass.

??? example "Detailed Codex Breakdown"

    ### Related documentation

    - [Engine Deployment](deploying-the-engine.md)
    - [Publishing Engine Releases](publishing-engine-releases.md)
    - [Managing Engine Clusters](managing-engine-clusters.md)
    - [WebUI HMR Development](webui-hmr-development.md)
    - [Service Maintenance Commands](engine-maintenance-commands.md)
    - [Engine Runtime](../Reference/Core%20Runtimes/engine-runtime.md)
    - [Docker Stack Breakdown](../Reference/Core%20Runtimes/Stack_Breakdown.md)

    ### Stable release publication

    Use [Publishing Engine Releases](publishing-engine-releases.md) for qualification tags, stable draft packaging, asset inspection, immutable publication, and correction rules. Do not duplicate release-creation commands here; this page covers Engine consumer update path.

    ### Runtime behavior

    - A clustered update pins the action image at submission. The starting image must support the applicable startup recovery behavior. A replacement node manager can briefly leave a Job with an unusable single-file socket mount. For `InspectCandidateHealth` only, a failed Unix dial to the default socket before dispatch (access denied, refused or absent) exits 128. The existing update Job allows one new Pod to remount the socket. A failed health response, ambiguous request or mutation does not use this retry.
    - For a halted candidate soak, compare Job exit status and timestamps with the node-manager service journal. Check the socket type and owner after restart. Preserve the drain and operation identity. Use the authenticated operation retry only after the cause has cleared and the serving management route is available. Never substitute a candidate endpoint, change socket permissions or force promotion.

    - The verified launcher runs the membership gate from `main` before bootstrap, sync and ownership changes. An empty cluster-state table on the original K3s-owned database permits current-generation standalone redeployment. A failed query never authorizes a deployment. The read-only legacy probe distinguishes a known earlier schema for diagnostics only. A missing owner, retained claim or ambiguous host blocks eligibility. Keep the managed cluster path and schema phases separate.
    - Stable update starts from exact `Install-Engine.sh` release asset. Bootstrap requires immutable, published, non-prerelease GitHub release; verifies GitHub asset digests plus manifest release, repository, Linux platform, artifact URLs, sizes, and hashes; resolves tag commit SHA; then calls `Engine.sh --release VERSION --release-sha COMMIT_SHA`.
    - Stable `Engine.sh` sync fetches exact tag and refuses missing, malformed, or mismatched release/SHA identity. It never resolves latest tag and never falls back to mutable branch.
    - Development repo sync requires explicit `--release-channel unstable`; ref defaults to `main` when developer does not provide `--repo-branch`.
    - `Engine.sh --network-mode public|local deploy prod` stages source, checks dependencies, builds the local Agent installer cache from `Data/Agent/build-agent.sh`, builds changed images, writes deploy manifests, reconciles K3s-owned workloads, and keeps Docker Compose retired through the empty manifest/policy check.
    - `Engine.sh --redeploy-agent-binaries` is scoped Agent maintenance. It uses existing deployed mode/network state, does not rebuild API/WebUI/Traefik/PostgreSQL/WireGuard/guacd, and updates job-scheduler only to change desired site-worker image after validated blue/green cutover.
    - Production mode serves the static WebUI from the K3s `webui-frontend` workload through the existing Traefik edge. The retired Compose WebUI container is removed during deploy.
    - Development mode keeps the same stack shape, syncs staged WebUI source into `Engine/Services/webui-frontend/data/web-interface/`, and runs the WebUI through Vite/HMR behind Traefik.
