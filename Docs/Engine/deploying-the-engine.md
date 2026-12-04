# Deploying the Engine
You can follow the instructions on this page to install the Borealis Engine onto a Linux host which acts as the heart of the automation platform.

!!! info "System Requirements"

    **Engine Host**:

    - Use a Linux server for the Engine. Ubuntu Server 24.04 LTS or newer is the preferred baseline.
    - Stable release bootstrap supports Linux AMD64 and ARM64 and requires `curl`, Python 3, and GNU Coreutils. Multi-node clusters remain AMD64-only.
    - For clustered hosting, provision at least **240 GB of system disk per Engine**. Follow the [cluster storage requirements](managing-engine-clusters.md#requirements) when sizing and restoring virtual machines.
    - While you can use something else like Fedora/Rocky Linux, it has not been tested as extensively yet.
    - Run `Install-Engine.sh` and later `Engine.sh` with `sudo` unless shell user can access `/var/run/docker.sock`.

    **DNS Records & Certificate Considerations**:

    - Choose an Engine FQDN before deployment. Agents and browsers must use this FQDN, not a raw IP address.
    - Choose one Engine network mode before deployment and keep using that network mode on redeploys.
    - Public network mode needs public DNS and an email address for Let's Encrypt certificate registration (e.g. `infrastructure@bunny-lab.io`).
    - Public TCP `443` must reach Borealis Traefik end-to-end with TLS and ALPN unchanged. If you already use a reverse proxy, configure TCP/TLS passthrough for the Engine hostname so Borealis terminates TLS. Standalone Public installations use Let's Encrypt TLS-ALPN-01. When enabling a Public cluster, also make TCP `80` reachable for cert-manager HTTP-01 renewal. Follow [cluster public ingress requirements](managing-engine-clusters.md#validate-the-outer-proxy).
    - Local network mode should use private DNS when possible. Agent install commands also carry an Engine IP fallback so agents without private DNS can still connect while validating the Engine FQDN. Every deployment mode records the Engine host IP for authenticated Linux WireGuard session recovery when a public endpoint cannot hairpin back to the same host.

    **Firewall Preparation**:

    - Keep WireGuard `UDP/30000` reachable to the Linux host for remote agent operations.

## Engine Deployment Profiles
Standalone deployments detect host CPU and RAM, score them separately, and select the lower sizing profile. Cluster preparation retains the source Engine's profile and memory tuning so stronger joining hosts do not silently choose another profile. Each host still reports its own CPU and RAM. Preparation fails when a target falls below the inherited profile or cannot fit either its calculated PostgreSQL memory cap or its effective override. A smaller override does not bypass the calculated cap. Storage and aggregate workload capacity need separate qualification.

Borealis writes profile tuning into `Engine/Deploy/compose.env` and applies database plus site-worker scheduled task-slot settings through K3s workload manifests. This sizing profile is separate from the network mode selected during install.

Homelab and Small Business can use one non-clustered Engine or three clustered Engines. MSP / Production and Enterprise are clustered deployment profiles: plan three Engines. Install the first Engine before adding its two peers through the cluster workflow. Profile selection alone does not create a cluster; existing single-Engine installations retain their tuning until an approved topology change.

The CPU and RAM bands below describe current automatic profile selection **per Engine**. They are not validated minimum or recommended hardware for SSH cluster onboarding. Homelab's open lower band does not establish a safe minimum. Endpoint figures are planning estimates: Homelab about 30-40 devices, Small Business about 100-200 devices, and MSP/Enterprise hundreds of devices per managed site. They are not enforced device limits or measured capacity. Operator counts describe the whole environment; do not multiply them by node count. Storage figures are per-Engine planning ranges; actual data, replicas, installation, scratch, free-space and inode requirements still need measurement.

=== "Homelab"
    | Topology | Typical use | Endpoints | Active operators | vCPU per Engine | RAM per Engine | Scheduled slots per site worker | NVMe per Engine |
    | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
    | Non-clustered (1 Engine) or clustered (3 Engines) | Personal labs, testing, feature development, very small sites | About 30-40 | 1-3 | < 8 | < 16 GiB | 5 | Standalone 80-150 GiB / clustered 240 GB minimum |

=== "Small Business"
    | Topology | Typical use | Endpoints | Active operators | vCPU per Engine | RAM per Engine | Scheduled slots per site worker | NVMe per Engine |
    | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
    | Non-clustered (1 Engine) or clustered (3 Engines) | Smaller production environments | About 100-200 | 2-4 | 8-15 | 16-31 GiB | 8 | Standalone 150-250 GiB / clustered 240 GB minimum |

    During standalone setup or redeployment, this profile fills in missing cluster infrastructure resource files under `Engine/Deploy`. Existing files retain the operator’s values. With Longhorn enabled, deployment also fills missing entries in its shared [CSI resource setting](managing-engine-clusters.md#set-storage-service-bounds). Existing component overrides are preserved and joining Engines use the effective cluster setting. Review the [controller and storage-process defaults](managing-engine-clusters.md#set-controller-resource-bounds) before enabling clustering.

A fresh Longhorn installation on any Borealis profile waits 30 seconds for an outstanding V1 replica request and up to 60 seconds for the last active replica. Slow replicas can therefore hold up I/O longer when another healthy copy is available. Existing installations and explicit Longhorn settings keep their values. To tune an existing system, use Longhorn’s **Engine Replica Timeout** setting. A newly started engine picks up the value. [Longhorn setting reference](https://longhorn.io/docs/1.12.0/references/settings/#engine-replica-timeout)


=== "MSP / Production (Clustered)"
    | Topology | Typical use | Endpoints | Active operators | vCPU per Engine | RAM per Engine | Scheduled slots per site worker | NVMe per Engine |
    | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
    | Clustered (3 Engines) | SMB and managed-service production environments | Hundreds per managed site | 4-8 | 16-23 | 32-63 GiB | 12 | 500 GiB |

    This profile starts with the same ten controller and storage-process resource files and seven CSI component settings as Small Business. Deployment fills missing values and preserves operator overrides. Application limits and PostgreSQL tuning follow the MSP / Production profile. [Cluster infrastructure defaults](managing-engine-clusters.md#set-controller-resource-bounds)

=== "Enterprise (Clustered)"
    | Topology | Typical use | Endpoints | Active operators | vCPU per Engine | RAM per Engine | Scheduled slots per site worker | NVMe per Engine |
    | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
    | Clustered (3 Engines) | Larger production environments | Hundreds per managed site | 10-20 | 24+ | 64 GiB+ | 16 | 500 GiB-1 TiB |

!!! info "Scheduled task slots"

    Site-worker scheduled task slots limit active scheduled-lane work items per site worker. They are not a hard count of remote devices. A shared Ansible playbook batch uses one slot for its site batch and may target multiple devices inside that Ansible process. Individual Ansible mode uses one slot per target while active.

### Resident workers and active work

Keep one resident worker per site. An idle worker keeps its site sessions available; it must not be removed merely to free an active-work slot. New primary worker launches reserve one Pod and Service per immutable site identity, including concurrent requests during a site rename. Existing workers keep their names. Temporary old/replacement overlap is reserved for recovery or rebuild while Agents transition. Passive workers still need memory, connections and other resources. Mixed old/new operator versions and live replacement behavior remain unqualified.

The active-work policy targets **4, 8, 12 and 16 concurrently busy site workers per Engine** for Homelab, Small Business, MSP / Production and Enterprise respectively. These counts double the original 2/4/6/8 proposal and are separate from scheduled task slots within each worker. Additional sites wait for an active-work slot; finishing actual work returns the slot without tearing down the resident worker. Repository admission now charges supported scheduled and direct work to its original Engine and worker incarnation. Missing placement, incompatible Agents or uncertain completion blocks new work or retains its charge. This implementation still needs integrated runtime qualification; these counts do not establish measured capacity.

!!! warning "Active-work rollout limits"

    Tracked SYSTEM/root scripts, Engine-side Ansible, service controls, software/patch inventory refresh, synchronous file/process/registry operations and bound remote shells have completion tracking. Asynchronous uploads and downloads also track completion when both Engine and Agent support the transfer contract; older Agents remain blocked before transfer work. Upload staging and browser download streaming keep their own active-work references until request closure. Transfer progress or a cancellation acknowledgement cannot free capacity or make a download ready before its exact terminal receipt commits.

    Shell restart tracks the original listener and every accepted session until their owned work closes, then verifies a replacement listener. Each old shell keeps its own completion receipt and capacity charge. A blocked or uncertain child exit prevents restart completion; an Agent process crash cannot authorize replay. Older Agents reject unsupported tracked restart before effects.

    Windows current-user PowerShell and Batch jobs also retain their active-work reference until the original SYSTEM-launched process exits and owned cleanup finishes. A termination request alone cannot release it. Older Agents reject unsupported tracked current-user work before effects; Linux current-user execution remains unsupported.

    Patch installation/reboot, Agent maintenance/update, new remote desktop sessions and VNC service or credential controls remain blocked before dispatch until their lifetime adapters are complete. Patch policy registry commands have tracked completion, but automatic policy-enforcement dispatch remains incomplete. RDP readiness commands now retain capacity through original command and probe cleanup; they do not authorize a browser desktop session. Existing passive connections and health reporting remain available. Preserve unresolved activity and Agent journal files; restart, disconnection or elapsed time does not prove work stopped. Repository completion tests do not qualify live transfer or shell recovery behavior, current-user cross-session execution, registry policy application, Windows power-loss durability or resident-worker RAM placement.

For paired SSH expansion, each joining host also needs a 240 GB system disk. Qualification checks the inherited profile against measured CPU and memory. Compare actual free space with installation, replica, rebuild and reserve demand on that host before approving the pair. [Cluster onboarding](managing-engine-clusters.md#inspect-and-approve-both-joining-hosts)

Before counting worker capacity, reserve **7.5 GB per Engine** for the host: Ubuntu Server's 1.5-GB ISO minimum, K3s server's 2-GB minimum, and the operator-selected 4-GB allowance. GB here means decimal bytes. Borealis application and infrastructure envelopes, every resident worker, and replacement overlap are charged separately. The SSH workload-fit check now subtracts this reserve from measured host RAM. Published installation minima plus this policy allowance are not measured runtime demand or proof of readiness. [Ubuntu Server requirements](https://ubuntu.com/server/docs/reference/installation/system-requirements/) and [K3s requirements](https://docs.k3s.io/installation/requirements) provide the baseline figures.

### Cluster onboarding profile checks

The four sizing profiles remain Homelab, Small Business, MSP / Production and Enterprise. “Clustered” describes topology, not a fifth tuning rank. Joining hosts inherit the source profile and reference memory; larger hosts keep that tuning. Clustered and non-clustered variants use the same per-service tuning at a given rank/reference; cluster infrastructure and replicas require additional capacity.

Scheduled task slots must match the inherited profile: **5, 8, 12 or 16**, respectively. Explicit database pool, overflow and PostgreSQL profile settings must also match the values deployment derives from that profile and its inherited reference memory. Use the renderer's canonical spellings, including PostgreSQL `15min` checkpoint timeout. Conflicting values block the inherited hardware check because deployment would replace them. Reconcile source configuration through an approved maintenance procedure, then inspect the targets again. Omitted optional settings continue to derive from the inherited profile. Existing service-limit checks and explicitly preserved timeout and Ansible concurrency overrides remain in force; this compatibility check does not bound the total number of workers.

The SSH preview's application-budget check covers **all four profiles with their inherited source reference memory, default scheduled slots and explicit default application CPU/memory caps**. Source configuration and observed workloads must agree. PostgreSQL keeps its calculated source-profile cap; larger joining hosts do not change it. Missing limits, unsupported overrides or changed workloads block this check. Review source deployment settings and reconcile unsupported tuning through approved maintenance before inspecting again.

Validated onboarding hardware minimums, workload recommendations, complete allowed tuning and full release/profile capacity budgets remain pending for every profile. Meeting a selection band or passing the application check does not authorize preparation or admission. See [Managing Engine Clusters](managing-engine-clusters.md) for current readiness gates.

Agent redeployment keeps old workers running until all replacement workers are ready. The SSH preview includes this overlap for observed and currently demanded workers. It does not cap future worker creation or establish complete host capacity.

## Profile-Managed Container Limits
`Engine.sh` writes least-privilege runtime settings during every deploy. Normal Engine services and K3s pods run as the `borealis-engine` system user/group where supported, with read-only root filesystems, dropped Linux capabilities, `no-new-privileges`, profile-scaled CPU/memory caps, and fixed read-only host timezone data. PostgreSQL runs in K3s as the official non-root PostgreSQL UID on a Longhorn-backed PVC so imported database state keeps compatible ownership. Limits are caps, not reservations. K3s `remote-desktop-guacd` stays ClusterIP-only and does not mount the Docker socket.

Site-worker memory is per resident Pod, including idle workers and temporary replacements. Do not count idle workers as zero memory or subtract their caps merely because an active-work slot was released. New workers created by the updated operator use the effective deployment CPU and memory limits below. Existing Pods retain their observed limits until approved replacement. These caps do not reserve node memory or prove that workers fit.

Scheduled task slots control claimed work items. Ansible controller concurrency has separate `BOREALIS_SITE_WORKER_ANSIBLE_CONCURRENCY` limit and defaults to `2` per site worker so individual playbooks cannot consume worker memory for every claimed slot at once.

The profile values below supply CPU and memory caps to new worker main and startup containers. The separate `small`, `standard` and `large` worker choices retain their existing requests; the scheduler defaults to `standard`. Missing, malformed or below-request limits block launch. SSH preparation checks require explicit supported overrides to agree with inherited source configuration. The PID setting is retained for configuration checks; it is not enforced as a Kubernetes Pod PID cap.

During a mixed-version rollout, source settings alone do not prove which limits the running operator uses. Prospective sizing therefore keeps the larger of the declared limits and the existing legacy worker envelope. For example, a Small Business declaration of 384 MiB still carries at least the legacy standard-worker 512-MiB prospective allowance. Existing workers and replacement copies retain their actual bounds. Complete producer, node-memory and placement qualification remains required.

=== "Homelab"
    | Setting | Default |
    | --- | ---: |
    | Site-worker memory cap | `256m` |
    | Site-worker CPU cap | `1.00` |
    | Site-worker PID setting | `128` |

=== "Small Business"
    | Setting | Default |
    | --- | ---: |
    | Site-worker memory cap | `384m` |
    | Site-worker CPU cap | `1.00` |
    | Site-worker PID setting | `128` |

    These application caps illustrate **16 GiB source reference memory**. They apply per Engine in either topology. Other inherited reference memory changes the calculated PostgreSQL cap; the SSH preview checks that calculated value against source configuration and observed workloads.

    | Application | Memory cap | CPU cap (cores) |
    | --- | ---: | ---: |
    | API backend | 1 GiB | 2 |
    | Job scheduler | 512 MiB | 1.5 |
    | Production WebUI | 512 MiB | 1 |
    | Traefik edge | 512 MiB | 1.5 |
    | PostgreSQL instance | 6 GiB | 2 |
    | Remote desktop guacd | 512 MiB | 1 |
    | WireGuard tunnel | 256 MiB | 1 |

    These application caps exclude infrastructure, workers and host reserves. They are not minimum RAM or CPU requirements for the host.

=== "MSP / Production (Clustered)"
    | Setting | Default |
    | --- | ---: |
    | Site-worker memory cap | `512m` |
    | Site-worker CPU cap | `1.50` |
    | Site-worker PID setting | `128` |

=== "Enterprise (Clustered)"
    | Setting | Default |
    | --- | ---: |
    | Site-worker memory cap | `512m` |
    | Site-worker CPU cap | `2.00` |
    | Site-worker PID setting | `128` |

PostgreSQL memory caps derive from the selected PostgreSQL profile so `shared_buffers`, cache sizing, and container caps move together. WebUI gets separate production and dev-mode defaults so Vite dev mode has more headroom than static production serving.

Existing deployments accept explicit service-limit overrides before redeploy, for example below. An override does not establish a supported cluster-onboarding budget; the application check requires the selected profile's default application CPU/memory caps. Site-worker limits and total worker capacity need separate qualification.
```sh
BOREALIS_SITE_WORKER_MEMORY_LIMIT=768m \
BOREALIS_API_BACKEND_MEMORY_LIMIT=2g \
bash Engine.sh --network-mode public deploy prod
```

## Configure the Timezone
Borealis reads the Linux host timezone during every `Engine.sh --network-mode public|local deploy` or redeploy and passes that value into Borealis K3s pods as `TZ` and `BOREALIS_ENGINE_HOST_TIMEZONE`. Engine-managed pods also receive read-only host timezone data mounts so minimal images resolve the same local timezone as the host. Server Info uses that propagated timezone for Engine-local clock displays.

Set the timezone before deploying the Engine:

```sh
sudo timedatectl set-timezone America/Denver
```

If the host timezone changes after deployment, redeploy the Engine with the same network mode (explained further below) so containers receive the updated timezone value:

=== "Public"

    ```sh
    sudo timedatectl set-timezone America/Denver
    sudo bash Engine.sh --network-mode public deploy prod
    ```

=== "Local"

    ```sh
    sudo timedatectl set-timezone America/Denver
    sudo bash Engine.sh --network-mode local deploy prod
    ```

If the time itself is somehow off despite having the correct timezone, correct it with the following command:

```sh
date -s "1 JAN 2025 03:30:00"
```

## Deploy the Engine
When deploying Borealis, choose an exact stable release and Engine network mode first. Download `Install-Engine.sh` from that release, inspect it, then run it from disk. Installer verifies published release, GitHub asset digests, Borealis manifest, release tag, and source commit before deployment. Public and Local deployments use different TLS and network assumptions, so every deployment command must include `--network-mode`.

!!! warning "Network Mode Required"

    `Engine.sh` does not assume Public or Local mode. If `--network-mode` or `BOREALIS_ENGINE_NETWORK_MODE` is missing, deployment stops with a warning before repo sync, dependency setup, or container changes.

=== "Public"

    Use this when Borealis serves multiple sites, operators, or managed environments through public DNS. Public mode is the MSP-friendly architecture: agents and operators reach the Engine through a public FQDN, Traefik requests public Let's Encrypt certificates, and clients trust the Engine through normal public CA validation.

    ```sh
    BOREALIS_RELEASE="YYYY.MM.REVISION"
    curl --fail --location --proto '=https' --tlsv1.2 \
      --output Install-Engine.sh \
      "https://github.com/bunny-lab-io/Borealis/releases/download/${BOREALIS_RELEASE}/Install-Engine.sh"

    # Inspect downloaded bootstrap before granting root access.
    less Install-Engine.sh
    sudo bash Install-Engine.sh --release "${BOREALIS_RELEASE}" --network-mode public
    ```

    Borealis includes its own Traefik reverse proxy. If clients connect directly to Borealis, leave the installer’s **Outer reverse proxy IP/CIDR** prompt blank. If you already run Traefik in front of your services, see [Using Borealis behind an existing Traefik proxy](#using-borealis-behind-an-existing-traefik-proxy).

=== "Local"

    Use this when Borealis stays inside one local environment, such as a homelab, one company / small business, or VPN-only deployment. Local mode does not request public certificates. Traefik serves a Borealis-managed local CA leaf certificate for the Engine FQDN.

    ```sh
    BOREALIS_RELEASE="YYYY.MM.REVISION"
    curl --fail --location --proto '=https' --tlsv1.2 \
      --output Install-Engine.sh \
      "https://github.com/bunny-lab-io/Borealis/releases/download/${BOREALIS_RELEASE}/Install-Engine.sh"

    # Inspect downloaded bootstrap before granting root access.
    less Install-Engine.sh
    sudo bash Install-Engine.sh --release "${BOREALIS_RELEASE}" --network-mode local
    ```

    Agent install commands include the local CA bundle automatically (this makes the command larger). Automatically-generated agent install commands also include the Engine IP fallback from deployment metadata. The Agent first tries the FQDN normally, then uses that IP only as a connection route hint while keeping FQDN TLS validation. Linux WireGuard tunnel setup also falls back to that IP when `wg-quick` cannot resolve the Engine FQDN. Browsers need the Borealis local CA imported into the operator's device or managed trust store before they show the Engine as trusted. Local deployments do not ask for an outer reverse proxy during interactive deployment and assume that there is none.

Replace example value with exact stable release tag shown on GitHub, using `YYYY.MM.REVISION` or `YYYY.MM.REVISION.HOTFIX`. Installer does not accept `latest`, branches, release candidates, GitHub prereleases, drafts, or mutable releases.

During deployment, Borealis starts with verified release bootstrap, installs pinned Gum terminal renderer when missing, reconciles single-node K3s baseline, prepares runtime configuration, builds Engine-hosted Agent installer cache from `Data/Agent`, builds changed service container images, applies K3s-owned workloads, and keeps retired Docker Compose manifest empty.

Public deployment does not report WebUI accessible until Traefik serves hostname certificate trusted by host CA store. Certificate failure leaves Traefik diagnostics in `Engine/Deploy/build.log`; fix DNS, TCP `443`, or outer TLS pass-through and rerun same release deployment.

!!! info "Fresh host package activity"
    Ubuntu may still be running its automatic package updater when first deployment starts. Borealis waits up to five minutes for the package-manager lock instead of failing immediately or stopping that updater.

The standalone installer recalculates sizing from the resources visible to Linux on redeployment. It publishes the effective rank and memory reference in the runtime configuration so joining Engines can inherit the same tuning. A joining Engine retains the source reference even when it has more RAM.

On the affected Ubuntu 26.04.1 AppArmor package, a standard installation verifies the enforcing host policies before starting Engine workloads. It installs scoped rules for the affected K3s runtime and WireGuard. On a standalone Engine, the listener can reread its existing key after restart. In a cluster, it reads the same named key from Kubernetes’ numeric Secret generations. Both rules grant read access only. If an existing local policy conflicts, deployment stops and identifies its path. Original policy evidence and exact diffs are kept under `/var/lib/borealis/apparmor`. Review the removal criteria before upgrading a host carrying these corrections. [PostgreSQL signaling](https://github.com/bunny-lab-io/Borealis/issues/543) · [WireGuard startup](https://github.com/bunny-lab-io/Borealis/issues/544)

### Using Borealis behind an existing Traefik proxy

This optional setup is for Public deployments where your existing Traefik receives traffic for the Engine hostname. The example uses `borealis.bunny-lab.io`, an outer proxy at `192.168.3.17` and a standalone Engine at `192.168.3.18`. Substitute your own hostname and addresses.

1. **On your existing Traefik**, forward traffic to the Engine. The example uses the static entrypoints `web` (TCP 80), `websecure` (TCP 443) and `borealis-wireguard` (UDP 30000). Match the names to your entrypoints and place the YAML below in a file watched by your Traefik file provider.
2. **On Borealis**, enter the outer proxy’s source address as seen by the Engine at the installer’s **Outer reverse proxy IP/CIDR** prompt. The equivalent setting in this example is `BOREALIS_TRAEFIK_TRUSTED_PROXY_IPS=192.168.3.17`. This lets the built-in Traefik trust client addresses reported by that proxy. Clients still verify the Engine hostname against the certificate served by Borealis.

??? note "Example dynamic configuration for your existing Traefik"

    ```yaml
    http:
      routers:
        borealis-web:
          entryPoints:
            - web
          rule: "Host(`borealis.bunny-lab.io`)"
          service: borealis-web
          priority: 100

      services:
        borealis-web:
          loadBalancer:
            servers:
              - url: "http://192.168.3.18:80"
            passHostHeader: true

    tcp:
      routers:
        borealis-websecure:
          entryPoints:
            - websecure
          rule: "HostSNI(`borealis.bunny-lab.io`)"
          service: borealis-websecure
          tls:
            passthrough: true

      services:
        borealis-websecure:
          loadBalancer:
            proxyProtocol:
              version: 2
            servers:
              - address: "192.168.3.18:443"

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
              - address: "192.168.3.18:30000"
    ```

HTTPS passes through to Borealis with SNI and ALPN intact for standalone TLS-ALPN-01 issuance. PROXY protocol v2 carries client connection details. The HTTP route preserves the Host header; ordinary HTTP requests redirect to HTTPS. Clustered Public renewal also requires public TCP 80 so cert-manager’s HTTP-01 challenge can reach the solver.

After cluster conversion advertises the VIP, replace the standalone IP in **all three** backend destinations with the VIP (`192.168.3.10` in the lab), keeping the respective ports. Verify the public route after cutover. [Cluster proxy cutover and validation](managing-engine-clusters.md#cut-over-the-outer-reverse-proxy)

### Local Redeploy Commands
After first install, rerun checked-out release without changing version. Keep same network mode. Use [Updating the Engine](updating-the-engine.md) when moving to another stable release.

Verified installation keeps `/opt/Borealis` Git metadata and source writable by operator account that invoked `sudo`. Engine restores that ownership after successful deployment because root-run Git identity checks can refresh index metadata. Root-owned Engine and Agent runtime state stays excluded from ownership change, so development `git checkout` and `git pull` commands need no `sudo`.

=== "Public"

    ```sh
    cd /opt/Borealis

    sudo bash Engine.sh --network-mode public deploy prod
    ```

=== "Local"

    ```sh
    cd /opt/Borealis

    sudo bash Engine.sh --network-mode local deploy prod
    ```

!!! warning

    Do not enroll agents with raw IP `--server-url` values. Use the Engine FQDN as the URL. Local-mode agents will automatically attempt to use the generated `--server-ip-fallback` route hint when DNS is unavailable.

### K3s Cluster
Every full Engine deploy now creates or repairs a single-node K3s cluster baseline before retired Docker Compose reconciliation. K3s owns PostgreSQL, API backend, job-scheduler, WireGuard tunnel, Traefik edge, WebUI, remote-desktop-guacd, site-worker pods, and per-worker ClusterIP Services.

Multi-node mode is separate, gated conversion. Current release supports one or three homogeneous AMD64 Ubuntu nodes, per-node application workloads, one Cluster Virtual IP, CloudNativePG, paired quorum admission, existing HMR isolation recovery, and one-node-at-time release updates. API and WebUI fence odd-numbered expansion or shrinking beyond three nodes; that work remains future roadmap scope. Read [Managing Engine Clusters](managing-engine-clusters.md) before attempting conversion. If Engine FQDN uses outer or nested reverse proxy, include [Cluster Virtual IP upstream cutover](managing-engine-clusters.md#cut-over-the-outer-reverse-proxy) in conversion plan. Production conversion requires explicit operator checkpoint after stable-K3s conformance and disposable three-node qualification.

`Engine.sh` installs K3s only when the K3s binary and `k3s.service` are missing. Later deploys reconcile the Borealis-owned K3s config, API firewall, service health, kubeconfig permissions, node readiness, node labels, and `borealis` namespace without tearing down cluster. Multi-node firewall rules permit only explicitly configured private peer CIDRs for K3s API, etcd, kubelet, Spegel, flannel, and WireGuard ports. Borealis replaces its own chain atomically in each of the IPv4 mangle and filter tables. The earlier mangle hook drops traffic from unapproved sources even when K3s prepends filter rules. Allowed peers continue through the remaining mangle rules.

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

### Configure the Engine
You will be asked as series of questions during initial setup for a new engine.  The questions will be generally straight-forward and not too complicated.

## Development Considerations

!!! warning "Local Changes (Developer-Focused)"

    Production release checkouts should remain unmodified. `Engine.sh` reports development identity instead of stable release identity when tracked or untracked source changes exist.

??? note "Optional: Development and Branch Installs"
    Use these commands only when testing changes or validating a specific release channel.  *Do not use in Production.*

    ```sh
    # Deploy the development stack with WebUI Vite HMR behind Traefik for Local validation.
    ./Engine.sh --network-mode local deploy dev

    # Download bootstrap from exact development commit, then inspect it.
    BOREALIS_DEV_REF="40-character-commit-sha"
    curl --fail --location --proto '=https' --tlsv1.2 \
      --output Engine.sh \
      "https://raw.githubusercontent.com/bunny-lab-io/Borealis/${BOREALIS_DEV_REF}/Engine.sh"
    less Engine.sh

    # Non-release source sync requires explicit unstable channel.
    sudo bash Engine.sh --network-mode local --release-channel unstable \
      --repo-branch "${BOREALIS_DEV_REF}" deploy dev
    ```

    For a development lab that will use paired onboarding, provision the verified local catalog and its root-owned opt-in before the first `deploy prod`. Install the exact source commit used as the development package’s `--base-sha`. Keep the full descendant candidate available for the managed update after conversion. The initial untagged checkout retains its short development identity until promotion. See [Package a local development revision](publishing-engine-releases.md#package-a-local-development-revision).

## First Run Checklist
After deployment finishes:

1. Navigate to: `https://<your-engine-fqdn>`.
2. Confirm the Borealis Aegis Cipher page loads and configure a passphrase to encrypt all Engine secrets like machine credentials, passkeys, Github tokens, etc.

!!! warning "Do not Lose Aegis Cipher"
    If you lose the Aegis Cipher, you can forcefully reset it from the WebUI, but you will lose all stored credentials in the Engine, requiring you to manually re-enter all of them.

    Thankfully all affected credentials are clearly indicated and all scheduled jobs requiring the lost credentials are suspended until the credentials are re-entered.

??? example "Detailed Codex Breakdown"

    ### API endpoints

    - `GET /health` (No Authentication) - Engine liveness probe.
    - `GET /api/server/time` (Operator Session) - quick sanity check after login.

    ### Related documentation

    - [Architecture Overview](../Reference/architecture-overview.md)
    - [Engine Runtime](../Reference/Core%20Runtimes/engine-runtime.md)
    - [Docker Stack Breakdown](../Reference/Core%20Runtimes/Stack_Breakdown.md)
    - [WebUI HMR Development](webui-hmr-development.md)
    - [Agent Runtime](../Reference/Core%20Runtimes/agent-runtime.md)
    - [Security Whitepaper](../Reference/security-whitepaper.md)
    - [Engine Log Access](../Using%20the%20Platform/engine-log-management.md)

    ### Bootstrap and runtime separation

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

    ### Launch mechanics

    - `Engine.sh` is Linux Engine first-run and redeploy path after verified release bootstrap. It starts by printing `Starting Borealis Engine Bootstrap`, then ensures pinned Gum binary is available under `Dependencies/Gum/bin/gum` before deployment dashboard starts. Gum dashboard renders stable task rows with `Resource`, `Status`, `Task`, and `Sub-Task` columns. `Resource` names are Borealis blue, `Status` shows coarse row state, `Task` shows task progress bar plus `[completed/total] Task`, and `Sub-Task` shows current muted detail. Intermediate checkpoint completions tick task counter forward, so K3s bootstrap, storage, workloads, site workers, and Docker cleanup expose staged progress without jumping around table or permanently expanding every checkpoint row.
    - Every sudo-origin launch validates `SUDO_USER`, `SUDO_UID`, and `SUDO_GID` against local account records after optional Git checkout. It transfers ownership of checkout root, `.git`, and non-runtime source to that operator before command dispatch, then restores ownership after successful dispatch in case root-run Git inspection refreshed index metadata. `Engine`, `Engine.old`, and `Agent` remain pruned; root automation without validated sudo-origin identity does not change ownership.
    - Debian-family package commands use a 300-second `DPkg::Lock::Timeout`, allowing normal unattended package activity to finish without killing package-manager processes or requiring a manual retry.
    - `Engine.sh --network-mode public|local deploy` installs missing Engine OS dependencies, builds Windows/Linux Agent binaries from `Data/Agent/build-agent.sh` into `Engine/Services/api-backend/cache/AgentUpdates`, reconciles a single-node K3s baseline plus the restricted `borealis-operator` bridge, applies PostgreSQL/API/scheduler/WireGuard/Traefik/WebUI/guacd K3s workloads, defaults to production, and keeps Docker Compose retired under project name `borealis-engine`.
    - `Engine.sh --network-mode public|local deploy dev` runs the same service set but sets the WebUI frontend to Vite HMR behind Traefik and refreshes the runtime HMR source from staged WebUI source. Switching between prod and dev should only recreate WebUI after the stack is already current.
    - `Engine.sh` owns runtime identity setup for Linux Engine containers. It creates/repairs `borealis-engine`, chowns writable service paths under `Engine/Services/`, and writes resource cap env vars into `Engine/Deploy/compose.env`.
    - Stage 1 K3s baseline writes Borealis-owned config to `/etc/rancher/k3s/config.yaml.d/10-borealis.yaml`, records the config hash in `Engine/Deploy/k3s-baseline.sha256`, installs K3s only when missing, restarts K3s only when the Borealis config changes, and never calls K3s teardown or uninstall helpers.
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

    ### Cluster sizing inheritance

    - Deployment profile tables label ranks2/3 as clustered and ranks0/1 as either topology. This is the operator-approved support direction, not automatic topology enforcement in `load_profile_tuning`. Preserve first-Engine installation and existing standalone tuning; only the original controller changes membership. Keep topology labels, per-Engine selection bands and per-worker slots synchronized when supported configurations change. The former separate Enterprise Clustered roadmap row is consolidated into rank3; no additional profile or capacity claim is introduced.

    - `load_deployment_profile_tuning` reads controller-hydrated or retained private environment fields `BOREALIS_CLUSTER_SIZING_RANK` and `BOREALIS_CLUSTER_SIZING_MEMORY_MIB`. Ambient process variables cannot override these fields. Rank is exactly0through3; reference memory is a canonical positive integer with at most9digits. Missing halves or invalid values fail before environment rendering.
    - An enabled legacy cluster without explicit sizing fields derives them once from its hydrated `BOREALIS_DEPLOYMENT_PROFILE_RANK` and `BOREALIS_DEPLOYMENT_HOST_MEMORY_MIB`; missing source fields fail closed. Fresh standalone deployment with no inherited contract keeps automatic sizing. A fresh joining workflow must deliver the verified source contract before calling preparation, even before K3s exists locally; no target-local profile selection is permitted.
    - `load_profile_tuning` keeps actual host observations separate from the reference memory used for PostgreSQL buffers/cache and profile defaults. Target CPU/memory ranks must support inherited rank, reference memory must support that rank, and inherited PostgreSQL memory cap must fit actual target RAM. A CPU-limited source can have more RAM than necessary; a smaller target may retain exact capped tuning when these checks pass.
    - Both sizing fields persist through generated runtime/compose environments and existing runtime Secret mirroring. Local host telemetry cannot replace the retained memory reference during subsequent redeploys. Existing explicit service-limit settings keep their documented precedence; full aggregate capacity/storage checks remain separate prerequisites. This runtime consumer does not publish a release, deliver SSH configuration, authorize preparation or qualify enrollment by itself.
    - The central SSH capacity gate uses fresh CPU/RAM from every original target and requires the source's explicit effective PostgreSQL cap, preserving service-limit precedence without inventing release defaults. It rechecks the entire source configuration around observation and consumption. It mirrors `load_profile_tuning`'s pre-override computed-profile guard and checks the explicit effective cap; both must fit. Aggregate workload/storage qualification and preparation authorization remain separate. [Cluster guidance](managing-engine-clusters.md) owns this gate's lifecycle and supported quantity contract.
    - `PreparationConfiguration.Sizing` validates all 23 unconditional profile-derived settings against `Engine.sh`: database pool/overflow, scheduled slots and 20 PostgreSQL tuning fields. `preparation_sizing_tuning.go` mirrors inherited rank/reference calculations, including shared-buffer and cache clamps and canonical memory spelling. Explicit mismatches reject; omitted optional fields retain derivation. Generic configuration import accepts bounded PostgreSQL integer-minute durations, including the actual `15min` default, while retaining existing duration forms. This compatibility check supplies no worker allowance or new hardware minimum. Isolated production Bash parity covers all ranks, integer truncation, clamps and every field; native scope tests reject drift before and after consumption.
    - `Tests/Unit_Tests/test_engine_cluster_recovery.py` exercises actual Bash library functions for all profiles, larger targets, capped memory, unchanged standalone detection, missing/malformed/insufficient contracts, inherited prejoin configuration and subsequent host telemetry changes. Go sizing tests independently compare profile boundaries, inherited shared-buffer clamps plus extra memory, pre-override rejection and effective quantity conversion with isolated pure functions extracted from `Engine.sh`; they do not execute its startup or deployment path. No lab runtime is modified.

    ### Configuration precedence

    Site-worker config is assembled by `Data/Engine/Containers/site-worker/data/config.py` in this order:

    1. Explicit overrides passed to the app factory.
    2. Environment variables prefixed with `BOREALIS_`.
    3. Defaults baked into `config.py`.

    Key defaults:

    - Database: `BOREALIS_DATABASE_URL` (required PostgreSQL connection URL)
    - Managed official assemblies: `Engine/Services/api-backend/cache/Aurora/` (generated Aurora checkout)
    - Aurora checkout: `Engine/Services/api-backend/cache/Aurora/`
    - Logs: `Engine/Services/api-backend/logs/engine.log`, `Engine/Services/api-backend/logs/error.log`, `Engine/Services/api-backend/logs/api.log`
    - WireGuard: UDP 30000, engine virtual IP `10.255.0.1/32`, peer network `10.255.0.0/16`, shell port 47002

    WireGuard overlay overrides must stay private IPv4. The Engine virtual IP must be a `/32`, and the peer network must be `/16` through `/30` with the Engine address inside it.

    ### Public edge and trust

    - Borealis embedded Traefik manages the HTTPS identity and dynamic route state under `Engine/Services/traefik-edge/state/` and `Engine/Services/traefik-edge/config/`.
    - `Engine.sh --network-mode public|local` or `BOREALIS_ENGINE_NETWORK_MODE=public|local` selects the network mode. Engine deploy fails before sync/runtime work when no network mode is explicitly provided.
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
