# Deploying the Engine

Install your first Borealis Engine on a dedicated Linux host, then sign in through its WebUI. If you plan to add two more Engines, review [Managing Engine Clusters](managing-engine-clusters.md#webui-cluster-deployment) before installing the first one.

!!! warning "Fresh installation baseline"
    The first clustering release starts a new installation generation. Use a clean host and empty destination. Keep any pre-clustering installation and its backups separate. For an existing Engine from this generation, see [Updating the Engine](updating-the-engine.md).

## Prepare the host

Use an updated Linux host with a sudo-capable operator account. Ubuntu Server 24.04 LTS or newer is the preferred baseline. The stable installer supports AMD64 and ARM64. Use a dedicated host because deployment prunes unused Docker images and build cache.

Choose the Engine’s fully qualified domain name (FQDN) and network mode before installation. Use the same mode on subsequent deployments.

- **Public** — Point public DNS at your ingress. Allow TCP 443 through to the built-in Traefik with TLS and ALPN intact so it can obtain a Let’s Encrypt certificate. Have a registration email ready. If you already run Traefik, configure the [optional outer proxy](#using-borealis-behind-an-existing-traefik-proxy) before installation.
- **Local** — Point private DNS at the Engine. Borealis issues a certificate from its own local CA. Import that CA into the trust store on devices you use to access the WebUI.

Allow UDP 30000 to reach the Engine for Agent WireGuard connections.

### Engine deployment profiles

Borealis selects tuning from the CPU and RAM visible to Linux. When CPU and RAM fall into different bands, it uses the lower profile. Disk size does not select the profile.

| Profile | vCPUs | Guest-visible RAM | System disk per Engine |
| --- | ---: | ---: | --- |
| Homelab | Below 8 | Below 17.18 GB | 86–161 GB for standalone planning |
| Small Business | 8–15 | 17.18 GB to below 46.86 GB | 161–268 GB for standalone planning |
| Enterprise Clustered | 16 or more | 46.86 GB or more | 240 GB minimum |

Homelab and Small Business run one Engine. For a new three-Engine cluster, provision all three hosts for **Enterprise Clustered**. The first Engine starts standalone. Cluster conversion is a separate WebUI action. The installer measures the memory Ubuntu can see. For example, a Proxmox assignment of 49,152 MiB previously exposed about 49.4 GB in this lab. A VM configured with exactly 46.86 GB can fall below the guest-visible minimum.

Allow additional disk space for your data and growth.

## Configure the Timezone

Set the host timezone before deployment so the Engine displays local time correctly. Substitute your own timezone.

```sh
sudo timedatectl set-timezone America/Denver
timedatectl show --property=Timezone --value
```

## Deploy the Engine

Run the following commands **on the host that will become the Engine**. Choose either a published release or a development checkout. Before running an install command, review the scripts for your selected release or commit using your preferred viewer.

### Install a published release

Start in your home directory. The stable installer creates `/opt/Borealis`, installs Git if needed, verifies the release and checks out its exact source there. A manual clone is unnecessary for this path.

On Ubuntu Minimal, install the bootstrap tools:

```sh
sudo apt-get update
sudo apt-get install -y ca-certificates curl git python3 coreutils
```

Choose an exact immutable [Borealis release](https://github.com/bunny-lab-io/Borealis/releases). Replace `YYYY.MM.REVISION` with its tag and set `NETWORK_MODE` to `public` or `local`.

```sh
cd ~ && BOREALIS_RELEASE="YYYY.MM.REVISION" && NETWORK_MODE=public && curl --fail --location --proto '=https' --tlsv1.2 --output Install-Engine.sh "https://github.com/bunny-lab-io/Borealis/releases/download/${BOREALIS_RELEASE}/Install-Engine.sh" && sudo bash Install-Engine.sh --release "$BOREALIS_RELEASE" --network-mode "$NETWORK_MODE"
```

### Install a published prerelease

Use this path on a clean host for a qualification RC that includes the standalone installer. Install the Ubuntu bootstrap tools listed above. Copy the exact RC tag from GitHub Releases. The installer creates `/opt/Borealis` and runs the production serving stack. A published RC supplies its own onboarding artifacts.

```bash
cd ~ && read -r -p 'Published RC tag: ' RC && curl --fail --location --proto '=https' --tlsv1.2 --output Engine.sh "https://github.com/bunny-lab-io/Borealis/releases/download/${RC}/Engine.sh" && sudo bash Engine.sh --network-mode public --prerelease "$RC"
```

Use `local` for a Local installation. Older RCs without installer assets support their original cluster update workflow.

### Install from a development branch

For unpublished development work, select the full 40-character Git commit that passed validation on your branch. Use a trusted copy of a launcher that supports `--dev-commit` (for example, `Engine.sh` from an installer-capable RC). On a fresh host, the launcher fetches the specified commit into `/opt/Borealis` and starts the production serving stack.

```bash
read -r -p 'Validated full commit SHA: ' REV && sudo bash Engine.sh --network-mode public --dev-commit "$REV"
```

For an Engine that will consume a retained local development candidate, use its installation base and [enable the development catalog](managing-engine-clusters.md#before-installing-a-development-baseline) before installing.

??? note "Manual checkout or an older launcher"

    **1. Get the source.** Start on a fresh host with an empty or absent `/opt/Borealis`. Install Git and create the checkout directory for your operator account. Run Git as that account.

    ```sh
    sudo apt-get update && sudo apt-get install -y ca-certificates git && sudo mkdir -p /opt/Borealis && sudo chown "$(id -u):$(id -g)" /opt/Borealis && cd /opt/Borealis && git clone --no-checkout --branch issue/cluster-central-ssh-onboarding --single-branch https://github.com/bunny-lab-io/Borealis.git .
    ```

    **2. Check out the approved revision.** In Bash, paste the full, validated 40-character SHA when prompted. These commands check that the commit belongs to the fetched branch and that the checkout matches it.

    ```bash
    cd /opt/Borealis && read -r -p 'Validated full commit SHA: ' BOREALIS_DEV_SHA && [[ "$BOREALIS_DEV_SHA" =~ ^[0-9a-f]{40}$ ]] && git merge-base --is-ancestor "$BOREALIS_DEV_SHA" origin/issue/cluster-central-ssh-onboarding && git checkout --detach "$BOREALIS_DEV_SHA" && test "$(git rev-parse HEAD)" = "$BOREALIS_DEV_SHA"
    ```

    **3. Start the Engine installer.** In the same shell, run the command below. Use `local` in place of `public` for a Local deployment. The unstable channel selects development source. `deploy prod` starts the production serving stack.

    ```bash
    cd /opt/Borealis && test "$(git rev-parse HEAD)" = "${BOREALIS_DEV_SHA:?Select the approved revision first}" && sudo bash Engine.sh --network-mode public --release-channel unstable --ref "$BOREALIS_DEV_SHA" deploy prod
    ```

## Review the installation settings

On a fresh host, the installer collects the following settings before it installs dependencies, builds images or starts services. A published release verifies its bootstrap files first. If you supplied a setting on the command line, the installer uses that value.

1. Select **public** or **local** if you did not supply the network mode. Enter the Engine FQDN, for example `borealis.example.com`.
2. In Public mode, enter your Let’s Encrypt registration email to request a publicly trusted certificate. If an outer proxy forwards traffic to Borealis, enter its source IP or trusted CIDR, for example `10.60.8.17`. Leave the proxy field blank for a direct connection.
3. On a fresh **Enterprise Clustered** production installation, enter the private management IPv4 addresses for the first Engine and both future Engines. Leave this field blank to keep the Engine standalone. Choose the smallest range you trust. Every IP in a listed network can reach the K3s peer ports.

    !!! warning
        Clusters support up to 3 Engines. Verify and reserve all three management addresses before conversion. Changing trusted peers afterward requires redeployment. Reserve a separate address for the floating VIP.

    | Planned peers | Example input |
    | --- | --- |
    | Three individual Engines (recommended) | `10.60.8.18,10.60.8.19,10.60.8.20` |
    | The same three hosts with explicit masks | `10.60.8.18/32,10.60.8.19/32,10.60.8.20/32` |
    | One dedicated, trusted management network | `10.60.8.0/24` |
    | A small network plus one host | `10.60.8.16/30,10.60.8.20/32` |

4. Review the settings. Enter **y** to start deployment. If a value is wrong, enter **n** and run the installer again. The first Engine stays standalone until you enable clustering in the WebUI.

## Complete first-run setup

1. During a full standalone production deployment, the installer runs ten K3s startup and liveness probe trials unless the installed version already has a passing result. When the installer finishes, the terminal displays `Borealis Engine Successfully Deployed: https://<your-engine-fqdn>`. Earlier installers, including `2026.12.1-rc.1`, show the URL in the **WebUI Accessible** dashboard row. Public deployment verifies the certificate for your hostname. If that check fails, see `/opt/Borealis/Engine/Deploy/build.log` and check DNS, TCP 443 reachability and any outer TLS passthrough.
2. Open the displayed URL. Initialize Aegis, create the first administrator, enroll MFA and confirm you can sign in to the dashboard.

For a routine standalone reboot, plan for an outage. After startup, unlock Aegis and verify the original data and Agent connections. For one member of a healthy three-Engine cluster, use **Maintenance Mode** first. For a cold checkpoint, save the [shutdown and resume procedure](managing-engine-clusters.md#prepare-for-a-planned-shutdown) off the Engine before taking services offline.

!!! note "Installers through 2026.12.1-rc.5"
    These releases ask for settings at different points during deployment. Supply the network mode on the command line. They require a manual probe check and peer configuration before cluster conversion. See [Prepare the first host for conversion](managing-engine-clusters.md#prepare-the-first-host-for-conversion).

!!! warning "Keep your Aegis Cipher safe"
    Store the cipher securely. Resetting a lost cipher requires re-entering the credentials it protected. Jobs that depend on those credentials are suspended until you restore them.

For a later version change, use [Updating the Engine](updating-the-engine.md).

### Using Borealis behind an existing Traefik proxy

This optional setup is for Public deployments where your existing Traefik receives traffic for the Engine hostname. The example uses `borealis.example.com`, an outer proxy at `10.60.8.17` and a standalone Engine at `10.60.8.18`. Substitute your own hostname and addresses.

1. **On your existing Traefik**, forward traffic to the Engine. The example uses the static entrypoints `web` (TCP 80), `websecure` (TCP 443) and `borealis-wireguard` (UDP 30000). Match the names to your entrypoints and place the YAML below in a file watched by your Traefik file provider.
2. **On Borealis**, enter the outer proxy’s source address as seen by the Engine at the installer’s **Outer reverse proxy IP/CIDR** prompt. The equivalent setting in this example is `BOREALIS_TRAEFIK_TRUSTED_PROXY_IPS=10.60.8.17`. This lets the built-in Traefik trust client addresses reported by that proxy. Clients still verify the Engine hostname against the certificate served by Borealis.

??? note "Example dynamic configuration for your existing Traefik"

    ```yaml
    http:
      routers:
        borealis-web:
          entryPoints:
            - web
          rule: "Host(`borealis.example.com`)"
          service: borealis-web
          priority: 100

      services:
        borealis-web:
          loadBalancer:
            servers:
              - url: "http://10.60.8.18:80"
            passHostHeader: true

    tcp:
      routers:
        borealis-websecure:
          entryPoints:
            - websecure
          rule: "HostSNI(`borealis.example.com`)"
          service: borealis-websecure
          tls:
            passthrough: true

      services:
        borealis-websecure:
          loadBalancer:
            proxyProtocol:
              version: 2
            servers:
              - address: "10.60.8.18:443"

    udp:
      routers:
        borealis-wireguard:
          entryPoints:
            - borealis-wireguard
          service: borealis-wireguard

      services:
        borealis-wireguard:
          loadBalancer:
            servers:
              - address: "10.60.8.18:30000"
    ```

HTTPS passes through to the built-in Traefik with SNI and ALPN intact for certificate issuance. PROXY protocol v2 carries the client address. The HTTP route preserves the Host header so Borealis can redirect ordinary HTTP requests to HTTPS.

??? example "Detailed Codex Breakdown"

    For development qualification, follow the control host and authorization checks in `AGENTS.md` and the [cluster qualification guidance](managing-engine-clusters.md). Use verified inventory rather than example addresses.

    ### API endpoints

    - `GET /health` (No Authentication) - Engine liveness probe.
    - `GET /api/server/time` (Operator Session) - quick sanity check after login.

    ### Related documentation

    - [Managing Engine Clusters](managing-engine-clusters.md#webui-cluster-deployment)
    - [Architecture Overview](../Reference/architecture-overview.md)
    - [Engine Runtime](../Reference/Core%20Runtimes/engine-runtime.md)
    - [Docker Stack Breakdown](../Reference/Core%20Runtimes/Stack_Breakdown.md)
    - [WebUI HMR Development](webui-hmr-development.md)
    - [Agent Runtime](../Reference/Core%20Runtimes/agent-runtime.md)
    - [Security Whitepaper](../Reference/security-whitepaper.md)
    - [Engine Log Access](../Using%20the%20Platform/engine-log-management.md)

    ### Deploy a development version by commit SHA

    Prefer the native `--prerelease TAG` and `--dev-commit FULL_SHA` commands above for fresh hosts. Stable installs retain their explicit `--release` contract. With an older launcher, a fresh Engine can still run a published Git commit without a release tag. For a standalone test, select the requested commit on the development branch and verify its required CI checks. If the operator intends to promote a retained development candidate, select the verified package’s exact `--base-sha` for installation and record its descendant source SHA for the later upgrade. Use the current package and CI evidence each time. [Development baseline requirements](managing-engine-clusters.md#before-installing-a-development-baseline)

    **On the control workstation**, confirm the selected full SHA belongs to the intended remote branch in an up-to-date trusted checkout. Compute the launcher checksum from that Git object with `(set -o pipefail; git show "${REV}:Engine.sh" | sha256sum)`. Give the operator the full SHA and the resulting SHA-256 together.

    **Only for a fresh lab Engine that will consume managed development candidates**, configure its catalog before the first deployment:

    ```bash
    (
      set -e -o pipefail
      sudo install -d -o root -g root -m 0755 /etc/borealis
      sudo install -d -o root -g 64646 -m 0750 /var/lib/borealis-artifacts/candidates
      printf '%s\n' 'BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES=/var/lib/borealis-artifacts/candidates' |
        sudo install -o root -g root -m 0644 /dev/stdin /etc/borealis/development-catalog.env
    )
    ```

    This opts the Engine in with an empty catalog. Import the verified candidate with the matched native verifier before selecting it for promotion. [Candidate import and managed deployment](publishing-engine-releases.md#deploy-a-retained-development-snapshot)

    **On the clean Engine host**, the following is the direct-download alternative to the manual Git checkout above. Supply the verified values at the prompts. Use the operator’s chosen network mode (`public` below). The launcher creates `/opt/Borealis` and fetches the exact commit. `--release-channel unstable` permits development source, while `deploy prod` selects the normal production serving stack.

    ```bash
    (
      set -e -o pipefail
      read -r -p 'Validated full commit SHA: ' REV
      read -r -p 'Expected Engine.sh SHA-256: ' DIGEST
      [[ "$REV" =~ ^[0-9a-f]{40}$ && "$DIGEST" =~ ^[0-9a-f]{64}$ ]]
      sudo apt-get update
      sudo apt-get install -y ca-certificates curl git python3
      workdir=$(mktemp -d)
      launcher="$workdir/Engine.sh"
      trap 'rm -f -- "$launcher"; rmdir -- "$workdir"' EXIT
      curl --fail --location --proto '=https' --tlsv1.2 --output "$launcher" \
        "https://raw.githubusercontent.com/bunny-lab-io/Borealis/${REV}/Engine.sh"
      printf '%s  %s\n' "$DIGEST" "$launcher" | sha256sum --check -
      sudo bash "$launcher" --network-mode public --release-channel unstable --ref "$REV" deploy prod
    )
    ```

    ### Bootstrap and runtime separation

    - On an existing standalone install, run `cd /opt/Borealis` before `sudo bash Engine.sh --network-mode public deploy prod` to redeploy the checked-out version. Use the original network mode. A redeploy propagates a changed host timezone. For development-only Vite serving, see [WebUI HMR Development](webui-hmr-development.md).

    - During source bootstrap, the installer reopens a controlling terminal when available and otherwise preserves the launcher's standard input. When a service launcher omits `HOME`, the installer uses the account's home directory so kubectl discovery caches stay outside the checkout. Cluster conversion requires a clean source tree.
    - Stable fresh installs start with release asset `Install-Engine.sh`, never raw branch content. Bootstrap reads exact GitHub release, requires `draft=false`, `prerelease=false`, and `immutable=true`, validates GitHub SHA-256 asset digests, validates manifest repository/release/platform/asset URL/hash/size identity, resolves tag to full commit SHA, and passes exact release/SHA pair to `Engine.sh`.
    - `Engine.sh` fetches exact tag ref, verifies tag commit and checked-out `HEAD` against bootstrap-provided SHA, then re-executes checked-out script. Stable sync has no latest-tag lookup and no fallback to `main`.
    - Mutable branch/ref sync is development-only and requires explicit `--release-channel unstable`. Existing local `Engine.sh` execution performs no Git sync unless repo/release options request it.
    - Engine public API source lives in `Data/Engine/Containers/api-backend/cmd/api-backend/`. Python under `Data/Engine/Containers/site-worker/data/` belongs to site workers and pre-API schema bootstrap; API image does not ship it.
    - Engine WebUI source lives in `Data/Engine/Containers/webui-frontend/data/web-interface/`.
    - Engine WebUI dev/HMR runtime source lives in `Engine/Services/webui-frontend/data/web-interface/` after first Engine deploy.
    - Agent source code lives in `Data/Agent/`.
    - Runtime copies are staged to `Engine/` and `Agent/` every launch; these are disposable.
    - Engine container source lives in `Data/Engine/Containers/`; generated runtime state lives under `Engine/Deploy/` and sparse service-owned folders under `Engine/Services/<role>/`.
    - Edit durable source under `Data/` and re-run the appropriate launcher/build: `Engine.sh` for Linux Engine first install and redeploys, `Data/Agent/build-agent.sh` for Go Agent binaries, and `Agent.exe` for installed Agent service control. For WebUI HMR testing, use [WebUI HMR Development](webui-hmr-development.md).

    ### Protected first Engine development path

    The private C2 build accepts a fixed first-host invocation from the trusted installer. The public deployment commands above remain unchanged. A verified package alone carries no allocation authority. The resource owner must supply a root-owned mode 0600 `/etc/borealis/first-host.json` and an independently verified digest. The original installation and operation IDs, machine, local filesystem, absence of a predecessor and external custody, release plan and executable digests are bound to the first create-only journal receipt. Unknown custody, external stores and attempts to adopt existing data are ineligible.

    Before publishing the K3s unit, the private first server requires a prepared Ubuntu base with ca-certificates, curl, kmod, open-iscsi and Python 3. Under the existing allocation and installer journal locks it can supply missing iptables and nfs-common prerequisites from the verified suite archive. The offline APT simulation must match the exact planned packages, with no downloads, removals or upgrades. Recheck installed state before continuing. A partial or inconsistent package transaction requires reconciliation.

    The manager checks the installed source against the private catalog, publishes verified imports without replacement and starts one embedded-etcd server. The short-lived pre-seal installer checks resource ownership and routes the canonical fresh schema and seed through the restricted initializer. Its single application URI projection is confined to that Job. A failed response requires independent readback. Neither the serving manager nor the controller inherits the installer kubeconfig.

    Installer re-entry uses the original allocation and the existing receipt chain. After sealing it cannot reconcile installer-owned mutations. A running manager, a sealed installer and a valid schema are insufficient to establish application readiness. The installed controller handoff and operating workloads still require separate proof. Do not use this private path for upgrades, restoration or production deployment.

    ### Launch mechanics

    - `Engine.sh` is Linux Engine first-run and redeploy path after verified release bootstrap. It starts by printing `Starting Borealis Engine Bootstrap`, then ensures pinned Gum binary is available under `Dependencies/Gum/bin/gum` before deployment dashboard starts. Gum dashboard renders stable task rows with `Resource`, `Status`, `Task`, and `Sub-Task` columns. `Resource` names are Borealis blue, `Status` shows coarse row state, `Task` shows task progress bar plus `[completed/total] Task`, and `Sub-Task` shows current muted detail. Intermediate checkpoint completions tick task counter forward, so K3s bootstrap, storage, workloads, site workers, and Docker cleanup expose staged progress without jumping around table or permanently expanding every checkpoint row.
    - Every sudo-origin launch validates `SUDO_USER`, `SUDO_UID`, and `SUDO_GID` against local account records after optional Git checkout. It transfers ownership of checkout root, `.git`, and non-runtime source to that operator before command dispatch, then restores ownership after successful dispatch in case root-run Git inspection refreshed index metadata. `Engine`, `Engine.old`, and `Agent` remain pruned; root automation without validated sudo-origin identity does not change ownership.
    - Debian-family package commands use a 300-second `DPkg::Lock::Timeout`, allowing normal unattended package activity to finish without killing package-manager processes or requiring a manual retry.
    - `Engine.sh --network-mode public|local deploy` installs missing Engine OS dependencies, builds Windows/Linux Agent binaries from `Data/Agent/build-agent.sh` into `Engine/Services/api-backend/cache/AgentUpdates`, reconciles a single-node K3s baseline plus the restricted `borealis-operator` bridge, applies PostgreSQL/API/scheduler/WireGuard/Traefik/WebUI/guacd K3s workloads, defaults to production, and keeps Docker Compose retired under project name `borealis-engine`.
    - `Engine.sh --network-mode public|local deploy dev` runs the same service set but sets the WebUI frontend to Vite HMR behind Traefik and refreshes the runtime HMR source from staged WebUI source. Switching between prod and dev should only recreate WebUI after the stack is already current.
    - `Engine.sh` owns runtime identity setup for Linux Engine containers. It creates/repairs `borealis-engine`, chowns writable service paths under `Engine/Services/`, and writes resource cap env vars into `Engine/Deploy/compose.env`.
    - Stage 1 K3s baseline writes Borealis-owned config to `/etc/rancher/k3s/config.yaml.d/10-borealis.yaml`, records the config hash in `Engine/Deploy/k3s-baseline.sha256`, installs K3s only when missing, restarts K3s only when the Borealis config changes, and never calls K3s teardown or uninstall helpers.
    - For the pinned default Longhorn install with instance-manager bounds, standalone setup applies the namespace, service account and RBAC, then checks the same CREATE policy used by cluster conversion through a server dry run as Longhorn. It starts the manager only after the probe receives the configured bounds. Existing storage processes retain their applied resources. [Storage-process bounds](managing-engine-clusters.md#set-storage-process-bounds)
    - Fresh Longhorn apply first waits initial manifest workloads, then waits for controller-created `daemonset/longhorn-csi-plugin` before applying required 200-second liveness guard. Second rollout inventory catches CSI controller Deployments and DaemonSets created after initial manifest snapshot before storage-class reconciliation continues.
    - [Technical debt #546](https://github.com/bunny-lab-io/Borealis/issues/546) tracks the pinned K3s watcher timestamp precision and the condition for removing normalization.
    - Stage 1 K3s baseline owns `borealis-k3s-api-firewall.service`, which reapplies the TCP `6443` iptables guard on boot and deploy.
    - Stage 2 deploys `borealis-operator` into the `borealis` namespace as a single-replica Deployment, ClusterIP Service, Secret, ServiceAccount, Role, and RoleBinding.
    - Stage 3 keeps runtime services Kubernetes-blind by routing lifecycle work through `borealis-operator`. Its API is `POST /v1/command` with `X-Borealis-Operator-Token`.
    - Operator status verbs are `GetClusterSummary`, `ListWorkloads`, `GetWorkloadStatus`, and `ListSiteWorkers`. Operator lifecycle verbs are `RolloutKnownWorkload`, `RestartKnownWorkload`, `ScaleKnownWorkload`, `LaunchSiteWorker`, and `RetireSiteWorker`.
    - Stage 4 deploys fixed-template `webui-frontend` and `remote-desktop-guacd` bridge workloads into K3s with ClusterIP Services only. `Engine/Deploy/k3s-webui-frontend.sha256` and `Engine/Deploy/k3s-remote-desktop-guacd.sha256` record separate manifest inputs so a WebUI-only image or dev-mode change does not reconcile guacd. `Engine/Deploy/k3s-bridge-workloads.sha256` remains an aggregate bridge record.
    - Stage 7 made K3s `api-backend` the API traffic owner. It uses `Engine/Deploy/k3s-api-backend.sha256`, the `api-backend.borealis.svc.cluster.local:5001` ClusterIP Service, narrow API cache/config/logs/secrets hostPath mounts, fixed Traefik/WireGuard hostPath mounts, generated Secret env mirroring, and `BOREALIS_API_BACKGROUND_LOOPS=1`. `Engine.sh` removes stale Compose API containers during deploy.
    - Stage 6 WebUI cutover changes Traefik's core WebUI upstream to the K3s `webui-frontend` ClusterIP by writing `BOREALIS_WEBUI_TRAFFIC_OWNER=k3s` and `BOREALIS_WEBUI_UPSTREAM_HOST=<cluster-ip>` into `Engine/Deploy/compose.env`. Production and dev WebUI traffic both use this K3s route. `Engine.sh` removes stale Compose WebUI containers during deploy.
    - Stage 8 made K3s `job-scheduler` the scheduler traffic owner. It runs one `Recreate` Deployment, owns scheduled ticks, service-action queueing, and K3s site-worker reconciliation, and removes stale Compose scheduler containers during deploy.
    - Stage 9 made K3s `postgres-db` the database traffic owner. It uses one Longhorn-backed PVC, runs schema initialization as a K3s Job, points runtime `BOREALIS_DATABASE_URL` at `postgres-db.borealis.svc`, and removes stale Compose PostgreSQL containers during deploy.
    - Stage 10 made K3s `wireguard-tunnel` the tunnel traffic owner. Its control process creates or validates group-readable server keys, atomically renders base config, activates `borealis-wg`, installs peer route and restrictive firewall chains, and opens UDP `30000` before readiness can pass. Engine keeps only WireGuard `config/` and `secrets/` directories owner/group-writable at `0770` so root control process running with Borealis group can create files without `DAC_OVERRIDE`; contained key/config files remain `0640`. API starts afterward and reuses same identity for peer reconciliation. Lifecycle withdrawal persists a short reactivation fence until Pod exits; explicit reconcile clears that fence and repairs owner runtime. Failed rollout automatically appends Pod and host diagnostics to `Engine/Deploy/build.log`. Later deploy detects retained `ProgressDeadlineExceeded`, restarts unchanged failed Deployment, then performs normal bounded rollout wait instead of failing immediately on stale status.
    - Stage 11 made K3s `traefik-edge` the public edge owner. It runs one host-network Deployment, preserves HTTP/HTTPS ports, ACME/local CA state, and watched dynamic route files, and removes stale Compose Traefik plus site-worker-orchestrator containers during deploy. Public ACME uses TLS-ALPN-01 on TCP `443`; standalone deployment verifies hostname directly against local Traefik and refuses to report WebUI readiness while only default self-signed certificate is available.
    - In K3s-owned site-worker mode, `job-scheduler` talks to `borealis-operator` for site-worker lifecycle. The operator creates and deletes fixed-template site-worker pods plus matching ClusterIP Services, and scheduler route files target the worker Service IP or DNS name. The retired `site-worker-orchestrator` Unix socket and Docker fallback are no longer generated or called.
    - K3s API exposes authenticated admin status at `GET /api/server/k3s/operator`; it returns operator reachability and summary data without exposing the operator secret.
    - `Agent.exe` handles dependency setup, runtime staging, repair, update checks, service install/uninstall, and runtime for Agent installs.
    - Dev mode (`Engine.sh --network-mode public|local deploy dev`) uses Vite for the WebUI behind the K3s Traefik edge pod, while the Engine API stays cluster-internal behind the `api-backend` Service.
    - Production (`Engine.sh --network-mode public|local deploy prod`) runs the Engine API behind the K3s `api-backend` Service, serves the static WebUI from the K3s `webui-frontend` workload, and publishes the app through K3s Traefik.
    - Engine and Agent dependency checks live in their domain launchers.
    - `Engine/Deploy/image-manifest.json` records image hashes and tags. `Engine/Deploy/deploy-manifest.json` records mode, Compose/env hashes, service image hashes, changed services, and whether Compose ran or was skipped.

    ### Public edge and trust

    - Borealis embedded Traefik manages the HTTPS identity and dynamic route state under `Engine/Services/traefik-edge/state/` and `Engine/Services/traefik-edge/config/`.
    - `Engine.sh --network-mode public|local` or `BOREALIS_ENGINE_NETWORK_MODE=public|local` selects the network mode. A fresh interactive installation asks for the mode when omitted. Unattended installations require an explicit mode and `BOREALIS_PUBLIC_HOSTNAME`. Set `BOREALIS_ACME_EMAIL`, `BOREALIS_TRAEFIK_TRUSTED_PROXY_IPS` and `BOREALIS_K3S_PEER_CIDRS` as applicable. Unattended installs validate the settings and proceed without confirmation.
    - `--deployment-profile externally-accessible|internal-only` and `BOREALIS_ENGINE_DEPLOYMENT_PROFILE` remain compatibility aliases. New docs and operator commands should use `--network-mode public|local`.
    - Public mode maps to legacy `externally-accessible`, uses ACME/Let's Encrypt, and prompts for optional outer reverse-proxy trusted IPs only when interactive.
    - Local mode maps to legacy `internal-only`, disables ACME, skips outer reverse-proxy prompts, and generates a Borealis local CA plus DNS-only Engine leaf certificate under `Engine/Services/traefik-edge/state/local-ca/` and `Engine/Services/traefik-edge/state/local-certs/`.
    - Local-mode CA/cert material is included in Backup/Restore. Keep the same FQDN when migrating a live Local Engine so existing agents and browsers keep trusting the restored service.
    - Agents must use the HTTPS FQDN and rely on CA + hostname validation. Local-mode installs can persist `server_ip_fallback` in `agent.json`; this changes REST/Socket.IO TCP dial targets only after normal FQDN connection fails. For Linux WireGuard, every Engine mode sends the detected Engine host IP as a secondary endpoint inside the device-authenticated tunnel session. Agent tries public/local FQDN first, waits for a fresh peer handshake, then tries host IP when DNS fails or FQDN path produces no handshake. This handles agents running on same host that owns public UDP forwarding without exposing host IP in public-mode install commands.
    - The Python Engine is not a direct public TLS endpoint in production.

    ### Agent install and enrollment notes

    - Windows Agent must run elevated to create the `BorealisAgent` service plus AutoUpdater/Watchdog scheduled tasks.
    - Enrollment requires a site enrollment code and operator approval. See [Device Approvals](../Using%20the%20Platform/device-approvals.md).
    - If enrollment fails, inspect `Agent/Logs/Agent/agent.log` and `Engine/Services/api-backend/logs/engine.log`.

    ### Health verification

    - Use `GET /health` to confirm the API is alive.
    - Use `GET /api/server/time` after login to verify session auth and API reachability.
    - Confirm WebSockets by opening the UI and checking that toasts and live updates work.

    On the affected Ubuntu 26.04.1 AppArmor package, a standard installation verifies the enforcing host policies before starting Engine workloads. It installs scoped rules for the affected K3s runtime and WireGuard. On a standalone Engine, the listener can reread its existing key after restart. In a cluster, it reads the same named key from Kubernetes’ numeric Secret generations. Both rules grant read access only. If an existing local policy conflicts, deployment stops and identifies its path. Original policy evidence and exact diffs are kept under `/var/lib/borealis/apparmor`. Review the removal criteria before upgrading a host carrying these corrections. [PostgreSQL signaling](https://github.com/bunny-lab-io/Borealis/issues/543) · [WireGuard startup](https://github.com/bunny-lab-io/Borealis/issues/544)

    ### Standalone K3s diagnostics

    Borealis enables conditional image imports so K3s can start its kubelet without reimporting unchanged archives after every restart. K3s records each successful import itself. The first import of an archive still processes its contents. When upgrading, existing Borealis archives with fractional-second timestamps can import once more as Borealis rounds their modification times up to match the precision of the K3s cache.

    !!! note "Recovering a manually removed image"
        If an image has been pruned from containerd, an unchanged local archive may be skipped at startup. Verify the retained archive against its release inventory, then set that archive’s modification time to a whole second later than its previous timestamp to request a native reimport. For a verified archive with a past timestamp, `touch -m -d "@$(($(date +%s) + 1))" -- "$archive"` does this. Confirm the required digest is present and that the affected workload becomes Ready. See [K3s conditional image imports](https://docs.k3s.io/installation/airgap/#enable-conditional-image-imports).

    K3s keeps bundled Traefik and ServiceLB disabled so Borealis-owned Traefik remains the only public ingress. Borealis also installs `borealis-k3s-api-firewall.service`, which applies a host iptables chain for TCP `6443`. The rule allows loopback and IPv4 K3s CNI/flannel traffic, then drops other inbound API traffic.

    The first K3s-hosted Borealis workload is `borealis-operator`. It is an internal bridge for cluster status and restricted lifecycle verbs, exposed as a ClusterIP service inside the `borealis` namespace. Runtime services do not receive kubeconfig or kubectl access; the K3s API backend and K3s job-scheduler reach the operator through `BOREALIS_OPERATOR_BASE_URL` and an HMAC-authenticated Borealis API.

    `postgres-db`, `api-backend`, `job-scheduler`, `wireguard-tunnel`, `traefik-edge`, `webui-frontend`, and `remote-desktop-guacd` workloads are reconciled into K3s. PostgreSQL is the authoritative database after Stage 9, uses one Longhorn-backed PVC, stays ClusterIP-only at `postgres-db.borealis.svc`, and is initialized through a K3s schema Job. The API backend owns traffic through the `api-backend.borealis.svc.cluster.local:5001` ClusterIP Service, and production/dev WebUI traffic is routed by K3s `traefik-edge` to the K3s `webui-frontend` ClusterIP after that Service is ready. The K3s `remote-desktop-guacd` Service is the guacd target for API and site-worker VNC flows. Site-worker routes target per-worker ClusterIP Services, so site-worker pods do not need host-network loopback. The K3s WireGuard tunnel pod creates or reuses server identity, raises its host-network UDP listener and protected peer route, then becomes Ready before API deployment. K3s `traefik-edge` owns HTTP/HTTPS, ACME or local CA certificate state, and watched dynamic route files under `Engine/Services/traefik-edge/config/dynamic/`. Later deploys remove stale retired Compose containers instead of recreating them. Scoped WebUI, API, scheduler, PostgreSQL, guacd, WireGuard, and Traefik rebuilds refresh K3s workloads so they follow the current image manifest before the next full deploy.

    If WireGuard does not become Ready, `Engine/Deploy/build.log` includes Deployment state, Pod events, current and previous container logs, host interface/listener state, and WireGuard control log. Fresh deployment requires no manual key or interface preparation.

    Quick checks after a deploy:
    ```sh
    sudo systemctl is-active k3s
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get nodes
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get namespace borealis --show-labels
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/borealis-operator
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status statefulset/postgres-db
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/api-backend
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/job-scheduler
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/wireguard-tunnel
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/traefik-edge
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/webui-frontend
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis rollout status deployment/remote-desktop-guacd
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis get service postgres-db api-backend webui-frontend remote-desktop-guacd
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis exec deployment/api-backend -- borealis-api-backend-go api-healthcheck
    sudo k3s kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n borealis exec deployment/job-scheduler -- sh -lc 'case "$BOREALIS_INTERNAL_API_BASE_URL" in http://api-backend.borealis.svc.cluster.local:5001) echo scheduler-api-url=k3s ;; *) exit 1 ;; esac'
    curl -fsS http://127.0.0.1:8082/ping
    rg "BOREALIS_POSTGRES_TRAFFIC_OWNER|BOREALIS_DATABASE_URL|BOREALIS_API_BACKEND_UPSTREAM_HOST|BOREALIS_INTERNAL_API_BASE_URL|BOREALIS_WEBUI_TRAFFIC_OWNER|BOREALIS_WEBUI_UPSTREAM_HOST|BOREALIS_TRAEFIK_EDGE_RUNTIME_OWNER" Engine/Deploy/compose.env
    sudo iptables -C INPUT -p tcp --dport 6443 -j BOREALIS-K3S-API
    ```

    ### Docker Storage Cleanup
    Every Engine deploy cleans Docker storage after the stack has reconciled successfully. Borealis prunes inactive non-Borealis Docker images, removes stale Borealis service tags, and clears Docker builder cache while keeping timestamped per-service Buildx cache exports for 7 days under `Engine/Deploy/cache/buildkit/<service>/`. Each retained export is a complete Buildx cache snapshot from that service build, so source-only rebuilds can reuse dependency layers without letting cache directories grow forever.

    Borealis service images are handled carefully because K3s pods may need current images after Docker build cleanup. Borealis keeps current `io.borealis.service` images available for K3s import and removes stale service tags only when no Docker container still references them.

    !!! warning "Shared Docker Hosts"
        Engine hosts should be dedicated to Borealis. Docker cleanup removes unused images and build cache from the host, which may affect unrelated Docker workloads if you co-host them. Set `BOREALIS_SKIP_DOCKER_PRUNE=1` before deploy only when you intentionally need to preserve unused Docker images or build cache.
