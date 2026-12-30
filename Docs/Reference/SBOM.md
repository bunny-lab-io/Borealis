# Software Bill of Materials

This software bill of materials inventories direct, repo-declared, bundled, container base image, or script-installed third-party software used by Borealis. Engine dependencies are grouped by service so reviewers can trace licensing impact to the runtime that uses each dependency.

Repeated entries are intentional when multiple Engine containers install the same requirement file or use the same runtime package. Python requirement files pin Borealis direct dependencies; transitive Python packages still resolve through pip unless promoted to direct requirements. Explicitly pinned script, Go, Node, Python, and container versions are called out below.

**Primary Sources**:

- `Data/Agent/go.mod`
- `Data/Agent/build-agent.sh`
- `Engine.sh`
- `Data/Engine/Containers/build-manifest.json`
- `Data/Engine/K3s/cluster/dependencies.lock`
- `Data/Engine/Containers/api-backend/internal/clusterbootstrap/k3s_inputs.lock.json`
- `Data/Engine/Containers/compose.yaml`
- `Data/Engine/Containers/*/Dockerfile`
- `Data/Engine/Containers/api-backend/go.mod`
- `Tests/tools/admissionpolicy/go.mod`
- `Data/Engine/Containers/api-backend/build-api-backend.sh`
- `Data/Engine/Containers/site-worker/data/engine-requirements.txt`
- `Data/Engine/Containers/site-worker/data/engine-worker-requirements.txt`
- `Data/Engine/Containers/site-worker/data/Ansible/collections.yml`
- `Data/Engine/Containers/webui-frontend/data/web-interface/package.json`
- `Data/Engine/Containers/webui-frontend/data/web-interface/package-lock.json`
- `Data/Engine/Containers/webui-frontend/data/web-interface/src/vendor/guacamole/guacamole-common-js.js`
- `Tests/requirements-policy.txt`
- `Tests/requirements-docs.txt`
- `.github/workflows/pr-validation.yml`

## Borealis Agent Dependencies

| Service | Dependency | License |
| --- | --- | --- |
| agent | Go standard library/runtime (compiled into `Agent.exe`) | [BSD-3-Clause](https://go.dev/LICENSE) |
| agent | github.com/gorilla/websocket v1.5.3 | [BSD-2-Clause](https://github.com/gorilla/websocket/blob/main/LICENSE) |
| agent | golang.org/x/sys v0.28.0 | [BSD-3-Clause](https://cs.opensource.google/go/x/sys/+/master:LICENSE) |
| agent | WireGuard (Windows MSI package 1.1 / client 0.5.3 and Linux `wireguard-tools`) | [GPL-2.0-only](https://spdx.org/licenses/GPL-2.0-only.html) |
| agent | UltraVNC Server 1.8.2.1 | [GPL-2.0-only](https://spdx.org/licenses/GPL-2.0-only.html) |
| agent | Go toolchain 1.22.12 (native Linux build helper installs official Go into `Dependencies/Go` when missing) | [BSD-3-Clause](https://go.dev/LICENSE) |

## Borealis Engine Dependencies

Use `shared-engine` for dependencies that support host deployment, build orchestration, or cross-container service management rather than one container runtime.

| Service | Dependency | License |
| :--- | :--- | :--- |
| api-backend | Alpine Linux container base image (`alpine:3.24`) | [Package-specific Alpine Linux licenses](https://pkgs.alpinelinux.org/packages) |
| api-backend | Bash | [GPL-3.0-or-later](https://www.gnu.org/licenses/gpl-3.0.html) |
| api-backend | ca-certificates | [MPL-2.0](https://spdx.org/licenses/MPL-2.0.html) |
| api-backend | curl | [curl License](https://curl.se/docs/copyright.html) |
| api-backend | Git | [GPL-2.0-only](https://github.com/git/git/blob/master/COPYING) |
| api-backend | tzdata | [Public Domain](https://data.iana.org/time-zones/tzdb/LICENSE) |
| api-backend | Go standard library/runtime (compiled into the Go `api-backend` gateway) | [BSD-3-Clause](https://go.dev/LICENSE) |
| api-backend | github.com/lib/pq v1.10.9 (Go PostgreSQL driver) | [MIT](https://github.com/lib/pq/blob/master/LICENSE.md) |
| api-backend | golang.org/x/crypto v0.52.0 (Go scrypt KDF, Curve25519 tunnel helper, and SSH private-key parsing support) | [BSD-3-Clause](https://cs.opensource.google/go/x/crypto/+/master:LICENSE) |
| api-backend | github.com/go-ldap/ldap/v3 v3.4.8 (Go LDAP/LDAPS directory-provider support) | [MIT](https://github.com/go-ldap/ldap/blob/master/LICENSE) |
| api-backend | github.com/Azure/go-ntlmssp v0.1.1 (Go LDAP NTLM support dependency) | [MIT](https://github.com/Azure/go-ntlmssp/blob/master/LICENSE) |
| api-backend | github.com/go-asn1-ber/asn1-ber v1.5.5 (Go LDAP ASN.1 BER codec dependency) | [MIT](https://github.com/go-asn1-ber/asn1-ber/blob/master/LICENSE) |
| api-backend | github.com/go-webauthn/webauthn v0.10.2 (Go WebAuthn passkey ceremonies) | [BSD-3-Clause](https://github.com/go-webauthn/webauthn/blob/master/LICENSE) |
| api-backend | github.com/fxamacker/cbor/v2 v2.6.0 (Go WebAuthn CBOR codec dependency) | [MIT](https://github.com/fxamacker/cbor/blob/master/LICENSE) |
| api-backend | github.com/go-webauthn/x v0.1.9 (Go WebAuthn support dependency) | [BSD-3-Clause](https://github.com/go-webauthn/x/blob/master/LICENSE) |
| api-backend | github.com/golang-jwt/jwt/v5 v5.2.2 (Go WebAuthn transitive JWT support dependency) | [MIT](https://github.com/golang-jwt/jwt/blob/main/LICENSE) |
| api-backend | github.com/google/go-tpm v0.9.0 (Go WebAuthn TPM attestation support dependency) | [Apache-2.0](https://github.com/google/go-tpm/blob/main/LICENSE) |
| api-backend | github.com/google/uuid v1.6.0 (Go WebAuthn UUID support dependency) | [BSD-3-Clause](https://github.com/google/uuid/blob/master/LICENSE) |
| api-backend | github.com/mitchellh/mapstructure v1.5.0 (Go WebAuthn config decode dependency) | [MIT](https://github.com/mitchellh/mapstructure/blob/main/LICENSE) |
| api-backend | github.com/x448/float16 v0.8.4 (Go CBOR half-float dependency) | [MIT](https://github.com/x448/float16/blob/master/LICENSE) |
| api-backend | golang.org/x/sys v0.45.0 (native source filesystem identity and Go WebAuthn system support) | [BSD-3-Clause](https://cs.opensource.google/go/x/sys/+/master:LICENSE) |
| borealis-operator | Alpine Linux container base image (`alpine:3.24`) | [Package-specific Alpine Linux licenses](https://pkgs.alpinelinux.org/packages) |
| borealis-operator | ca-certificates | [MPL-2.0](https://spdx.org/licenses/MPL-2.0.html) |
| borealis-operator | Go standard library/runtime (compiled into the Go `api-backend` binary in operator mode) | [BSD-3-Clause](https://go.dev/LICENSE) |
| borealis-operator | tzdata | [Public Domain](https://data.iana.org/time-zones/tzdb/LICENSE) |
| job-scheduler | Alpine Linux container base image (`alpine:3.24`) | [Package-specific Alpine Linux licenses](https://pkgs.alpinelinux.org/packages) |
| job-scheduler | Bash | [GPL-3.0-or-later](https://www.gnu.org/licenses/gpl-3.0.html) |
| job-scheduler | ca-certificates | [MPL-2.0](https://spdx.org/licenses/MPL-2.0.html) |
| job-scheduler | Go standard library/runtime (compiled into the Go `api-backend` binary in scheduler mode) | [BSD-3-Clause](https://go.dev/LICENSE) |
| job-scheduler | tzdata | [Public Domain](https://data.iana.org/time-zones/tzdb/LICENSE) |
| postgres-db | PostgreSQL container image (`postgres:17-bookworm`) | [PostgreSQL License plus Debian package licenses](https://www.postgresql.org/about/licence/) |
| Engine validation only | PostgreSQL 17.11 official source build for disposable user-owned development SQL fixtures; not shipped in Engine runtime | [PostgreSQL License](https://www.postgresql.org/about/licence/); [release source and checksums](https://www.postgresql.org/ftp/source/v17.11/) |
| remote-desktop-guacd | Apache Guacamole Server container image (`guacamole/guacd:1.6.0`) | [Apache-2.0](https://github.com/apache/guacamole-server/blob/1.6.0/LICENSE) |
| remote-desktop-guacd | Apache Guacamole Server (`guacd` and VNC plugin) 1.6.0 | [Apache-2.0](https://github.com/apache/guacamole-server/blob/1.6.0/LICENSE) |
| remote-desktop-guacd | LibVNCServer / LibVNCClient | [GPL-2.0-or-later](https://github.com/LibVNC/libvncserver/blob/master/COPYING) |
| site-worker | Python container base image (`python:3.12-slim-bookworm`) | [PSF License plus Debian package licenses](https://github.com/docker-library/python/blob/master/LICENSE) |
| site-worker | Flask 3.1.3 | [BSD-3-Clause](https://spdx.org/licenses/BSD-3-Clause.html) |
| site-worker | Flask-SocketIO 5.6.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| site-worker | eventlet 0.41.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| site-worker | cryptography 50.0.0 | [Apache-2.0 OR BSD-3-Clause](https://github.com/pyca/cryptography/blob/main/LICENSE) |
| site-worker | PyJWT 2.15.1 (`PyJWT[crypto]`) | [MIT](https://spdx.org/licenses/MIT.html) |
| site-worker | requests 2.34.2 | [Apache-2.0](https://spdx.org/licenses/Apache-2.0.html) |
| site-worker | python-socketio 5.16.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| site-worker | websockets 17.0.1 | [BSD-3-Clause](https://spdx.org/licenses/BSD-3-Clause.html) |
| site-worker | SQLAlchemy 2.0.51 | [MIT](https://spdx.org/licenses/MIT.html) |
| site-worker | psycopg 3.3.4 (`psycopg[binary]`) | [LGPL-3.0-only](https://spdx.org/licenses/LGPL-3.0-only.html) |
| site-worker | pytest 9.1.1 | [MIT](https://github.com/pytest-dev/pytest/blob/main/LICENSE) |
| site-worker | ansible-core 2.21.2 | [GPL-3.0-or-later](https://spdx.org/licenses/GPL-3.0-or-later.html) |
| site-worker | ansible-runner 2.4.3 | [Apache-2.0](https://spdx.org/licenses/Apache-2.0.html) |
| site-worker | jmespath 1.1.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| site-worker | pywinrm 0.5.0 (`pywinrm[credssp]`) | [MIT](https://github.com/diyan/pywinrm/blob/master/LICENSE) |
| site-worker | pypsrp 0.9.1 (`pypsrp[credssp]`) | [MIT](https://github.com/jborean93/pypsrp/blob/master/LICENSE) |
| site-worker | Impacket 0.13.1 | [Apache-2.0](https://github.com/fortra/impacket/blob/master/LICENSE) |
| site-worker | ansible.windows collection | [GPL-3.0-or-later](https://github.com/ansible-collections/ansible.windows/blob/main/LICENSE) |
| site-worker | ansible.posix collection | [GPL-3.0-or-later](https://github.com/ansible-collections/ansible.posix/blob/main/LICENSE) |
| site-worker | community.general collection | [GPL-3.0-or-later](https://github.com/ansible-collections/community.general/blob/main/COPYING) |
| site-worker | WireGuard tools | [GPL-2.0-only](https://spdx.org/licenses/GPL-2.0-only.html) |
| traefik-edge | Traefik container image (`traefik:v3.7`; offline AMD64 development builds use 3.7.20, manifest `sha256:cb035e329ea90292290e0199a062aa9bbc78e427356a63a0f8d31e40b058b3bb`) | [MIT](https://github.com/traefik/traefik/blob/master/LICENSE.md) |
| traefik-edge | Traefik (Borealis-managed local HTTPS edge and ACME client) | [MIT](https://github.com/traefik/traefik/blob/master/LICENSE.md) |
| webui-frontend | Node.js container base image (`node:22-alpine`), with Linux AMD64 manifest `sha256:12f54cafa58d0e96554ae05871e29663ff7241836377dc9a7916449b8adb062c` for offline development builds. An empty `scratch` stage supplies the default npm cache mount. The isolated common producer pins Node 22.24.0 with Linux AMD64 manifest `sha256:b68355f52e69a1401b0dfa53f8655f4fe906cf92729e6a5a4b25966de109c975`. | [MIT plus Alpine package licenses](https://github.com/nodejs/node/blob/main/LICENSE) |
| webui-frontend | @emotion/react 11.14.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @emotion/styled 11.14.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @fortawesome/fontawesome-free 7.3.1 | [CC-BY-4.0 AND OFL-1.1 AND MIT](https://github.com/FortAwesome/Font-Awesome/blob/7.x/LICENSE.txt) |
| webui-frontend | @fontsource/ibm-plex-sans 5.3.0 | [OFL-1.1](https://openfontlicense.org/open-font-license-official-text/) |
| webui-frontend | @mui/icons-material 7.3.11 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @mui/material 7.3.11 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @mui/x-date-pickers 8.29.2 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @mui/x-tree-view 8.29.2 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @simplewebauthn/browser ^13.2.2 | [MIT](https://github.com/MasterKale/SimpleWebAuthn/blob/master/LICENSE) |
| webui-frontend | ag-grid-community 34.3.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | ag-grid-react 34.3.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | Apache Guacamole Client (`guacamole-common-js`) 1.6.0 | [Apache-2.0](https://github.com/apache/guacamole-client/blob/1.6.0/LICENSE) |
| webui-frontend | @codemirror/lang-css 6.3.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-html 6.4.12 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-javascript 6.2.5 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-json 6.0.2 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-markdown 6.5.2 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-python 6.2.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-sql 6.10.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-xml 6.1.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lang-yaml 6.1.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/language 6.12.4 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/legacy-modes 6.5.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/lint 6.9.7 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/merge 6.12.2 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/search 6.7.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/state 6.7.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/theme-one-dark 6.1.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @codemirror/view 6.43.8 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @lezer/highlight 1.2.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @uiw/react-codemirror 4.25.11 | [MIT](https://github.com/uiwjs/react-codemirror/blob/master/LICENSE) |
| webui-frontend | codemirror 6.0.2 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | dayjs 1.11.21 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | normalize.css 8.0.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | prismjs 1.30.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-simple-code-editor 0.14.1 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react 19.2.8 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-color 2.19.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-dom 19.2.8 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-router-dom ^7.0.0 (locked to 7.18.3 with react-router 7.18.3) | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-resizable 3.2.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-markdown 8.0.7 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | reactflow 11.11.4 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | react-simple-keyboard 3.8.256 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | socket.io-client 4.8.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @testing-library/jest-dom ^6.0.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @testing-library/react ^16.0.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | @vitejs/plugin-react ^4.7.0 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | jsdom ^26.0.0 | [MIT](https://github.com/jsdom/jsdom/blob/main/LICENSE.txt) |
| webui-frontend | vite ^6.4.3 | [MIT](https://spdx.org/licenses/MIT.html) |
| webui-frontend | vitest ^3.0.0 | [MIT](https://github.com/vitest-dev/vitest/blob/main/LICENSE) |
| wireguard-tunnel | Debian Bookworm base image (`debian:bookworm-slim`) | [Debian Free Software Guidelines / package-specific licenses](https://www.debian.org/legal/licenses/) |
| wireguard-tunnel | Go standard library/runtime (compiled into control server and client binaries) | [BSD-3-Clause](https://go.dev/LICENSE) |
| wireguard-tunnel | WireGuard tools | [GPL-2.0-only](https://spdx.org/licenses/GPL-2.0-only.html) |
| shared-engine | Docker Engine (Linux Engine deployment runtime; Docker Desktop not used; native SSH preparation acquires the [official public Ubuntu archive key](https://download.docker.com/linux/ubuntu/gpg) pinned to SHA256 `1500c1f56fa9e26b9b8f42452a553675796ade0807cdce11975eb98170b3a570`, also retained as public test data) | [Apache-2.0](https://github.com/moby/moby/blob/master/LICENSE) |
| shared-engine | APT `apt-get` (Ubuntu host-provided; bounded native dependency installation with inherited fence descriptors) | [GPL-2.0-or-later and file-specific licenses](https://salsa.debian.org/apt-team/apt/-/blob/main/COPYING) |
| linux-agent | pacman (host-provided, read-only Arch package inventory) | [GPL-2.0-or-later](https://archlinux.org/pacman/) |
| shared-engine | dpkg / `dpkg-query` (Ubuntu host-provided; package installation and read-only complete package/architecture inventory) | [GPL-2.0-or-later and file-specific licenses](https://sources.debian.org/copyright/license/dpkg/1.23.11/) |
| shared-engine | Frozen Ubuntu 24.04 Noble and 26.04 Resolute AMD64 host dependency archives (`internal/clusterbootstrap/host_packages.lock.json` and `host_packages.resolute.lock.json`; base/Docker package closure retained with exact versions and hashes for immutable release packaging; native consumption uses the existing guarded host preparation path; readiness remains separately gated) | Package-specific licenses; [Ubuntu licensing policy](https://ubuntu.com/legal/intellectual-property-policy), each package's `/usr/share/doc/<package>/copyright`, and Docker component licenses listed in this table |
| shared-engine | Docker CLI (`docker-ce-cli`, host deployment and service-management helper) | [Apache-2.0](https://github.com/docker/cli/blob/master/LICENSE) |
| shared-engine | Docker Compose plugin (development/CI retired-manifest validation; development tool 5.6.1) | [Apache-2.0](https://github.com/docker/compose/blob/main/LICENSE) |
| shared-engine | Ubuntu 24.04 container base (disposable Go/Netplan and native-package footprint validation; package fixture pinned to `ubuntu@sha256:2198e4c65076e9cb0b3d695219df667c0e3b0072da64ca3c2648aca17dcecaf5`; no Engine runtime) | Package-specific licenses; [Ubuntu licensing policy](https://ubuntu.com/legal/intellectual-property-policy) and each installed package's `/usr/share/doc/<package>/copyright` |
| development Engine | Moby BuildKit v0.35.1 Linux AMD64 (`buildctl`, rootless `buildkitd`; optional verified local image worker) | [Apache-2.0](https://github.com/moby/buildkit/blob/v0.35.1/LICENSE) |
| development Engine | RootlessKit (Ubuntu/Docker host package, existing AppArmor profile; isolated user and network namespaces) | [Apache-2.0](https://github.com/rootless-containers/rootlesskit/blob/master/LICENSE) |
| development Engine | Ubuntu `uidmap` and `libsubid4` (subordinate mappings for the dedicated non-login build account) | [shadow-utils licenses](https://github.com/shadow-maint/shadow/blob/master/COPYING) |
| shared-engine | Docker Buildx plugin / BuildKit, including buildctl for isolated development image builds (local Engine build acceleration; required isolated production OCI release packaging and public external-image metadata pinning) | [Apache-2.0](https://github.com/docker/buildx/blob/master/LICENSE) |
| shared-engine | Zstandard `zstd` CLI (release-packaging and portable-test decoding of the checksum-pinned embedded K3s runtime; never executes K3s) | [BSD-3-Clause](https://github.com/facebook/zstd/blob/dev/LICENSE) |
| shared-engine | curl (HTTPS transport for verified Engine release bootstrap and pinned dependency downloads) | [curl License](https://curl.se/docs/copyright.html) |
| shared-engine | GNU Coreutils (`sha256sum`, `stat`, and `mktemp` used by verified Engine release bootstrap) | [GPL-3.0-or-later](https://www.gnu.org/licenses/gpl-3.0.html) |
| shared-engine | Charmbracelet Gum `v0.17.0` (downloaded pinned terminal renderer for `Engine.sh` deployment UI) | [MIT](https://github.com/charmbracelet/gum/blob/main/LICENSE) |
| shared-engine | K3s Kubernetes runtime (`v1.36.3+k3s1` binary, embedded server executable, version-matched installer and complete LinuxAMD64 airgap archive are checksum-pinned release-packaging inputs; cluster baseline; standalone install may use stable channel unless `BOREALIS_K3S_VERSION` is set) | [Apache-2.0](https://github.com/k3s-io/k3s/blob/master/LICENSE) |
| shared-engine | Rendered containerd AppArmor default profile from the K3s containerd fork at `7e04eb8fad2b9597d04c8109b67476ab9270bc22`, used to verify the baseline and apply the scoped Ubuntu signal correction | [Apache-2.0](https://github.com/k3s-io/containerd/blob/7e04eb8fad2b9597d04c8109b67476ab9270bc22/LICENSE) |
| shared-engine | K3s bundled klipper-helm `v0.13.3-build20260727` | [Apache-2.0](https://github.com/k3s-io/klipper-helm/blob/master/LICENSE) |
| shared-engine | K3s bundled klipper-lb `v0.4.17` | [Apache-2.0](https://github.com/k3s-io/klipper-lb/blob/master/LICENSE) |
| shared-engine | K3s bundled local-path-provisioner `v0.0.36` | [Apache-2.0](https://github.com/rancher/local-path-provisioner/blob/master/LICENSE) |
| shared-engine | K3s bundled CoreDNS `1.14.6` | [Apache-2.0](https://github.com/coredns/coredns/blob/master/LICENSE) |
| shared-engine | K3s bundled BusyBox `1.37.0` | [GPL-2.0-only](https://git.busybox.net/busybox/tree/LICENSE) |
| shared-engine | K3s bundled Traefik `3.7.8` | [MIT](https://github.com/traefik/traefik/blob/master/LICENSE.md) |
| shared-engine | K3s bundled metrics-server `v0.9.0` | [Apache-2.0](https://github.com/kubernetes-sigs/metrics-server/blob/master/LICENSE) |
| shared-engine | K3s bundled Kubernetes pause `3.10.2` | [Apache-2.0](https://github.com/kubernetes/kubernetes/blob/master/LICENSE) |
| shared-engine | kube-vip `v1.1.0` (Cluster Virtual IP lease; checksum-pinned SBOM artifact) | [Apache-2.0](https://github.com/kube-vip/kube-vip/blob/main/LICENSE) |
| shared-engine | CloudNativePG `v1.30.3` (cluster PostgreSQL operator and synchronous replication) | [Apache-2.0](https://github.com/cloudnative-pg/cloudnative-pg/blob/main/LICENSE) |
| shared-engine | CNPG PostgreSQL runtime (`ghcr.io/cloudnative-pg/postgresql`, acquired only by source-observed SHA256 digest; source-specific version, separate from Borealis postgres-db image). The isolated first-member renderer pins `ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie@sha256:f8aaa109a07c3bc960eaca31cb91155ef99b8b343c985021463f8417dc780e84` and verifies Linux AMD64 manifest `sha256:126f2a58900347fd6f2450503d35a0fb783b56af13363ab2adf3dee32289d2ac`. | [PostgreSQL License plus Debian package licenses](https://www.postgresql.org/about/licence/); image definitions [Apache-2.0](https://github.com/cloudnative-pg/postgres-containers/blob/main/LICENSE) |
| shared-engine | cert-manager `v1.21.1` controller, webhook, cainjector and ACME solver (cluster workload mTLS certificate lifecycle; external OCI release assets) | [Apache-2.0](https://github.com/cert-manager/cert-manager/blob/master/LICENSE) |
| shared-engine | system-upgrade-controller `v0.20.1` (gated one-server-at-time K3s upgrade controller) | [Apache-2.0](https://github.com/rancher/system-upgrade-controller/blob/master/LICENSE) |
| shared-engine | rancher/k3s-upgrade (exact K3s target version, runtime image must be pinned by sha256 digest) | [Apache-2.0](https://github.com/k3s-io/k3s-upgrade/blob/master/LICENSE) |
| shared-engine | Longhorn `v1.12.0` baseline manifest, manager, engine, instance-manager, share-manager, backing-image-manager and UI (external OCI release assets; installed by `Engine.sh` unless `BOREALIS_K3S_LONGHORN_ENABLED=0`) | [Apache-2.0](https://github.com/longhorn/longhorn/blob/master/LICENSE) |
| shared-engine | Kubernetes CSI external-snapshotter `v8.5.0` snapshot CRDs and common snapshot controller, plus Longhorn CSI snapshotter `v8.5.0-20260514` external OCI asset (required for CloudNativePG Longhorn snapshots; controller image pinned by manifest-list digest) | [Apache-2.0](https://github.com/kubernetes-csi/external-snapshotter/blob/master/LICENSE) |
| shared-engine | Rancher support-bundle-kit `v0.0.86` (Longhorn diagnostics external OCI asset) | [Apache-2.0](https://github.com/rancher/support-bundle-kit/blob/master/LICENSE) |
| shared-engine | Kubernetes CSI external-attacher `v4.12.0` (Longhorn external OCI asset) | [Apache-2.0](https://github.com/kubernetes-csi/external-attacher/blob/master/LICENSE) |
| shared-engine | Kubernetes CSI node-driver-registrar `v2.17.0` (Longhorn external OCI asset) | [Apache-2.0](https://github.com/kubernetes-csi/node-driver-registrar/blob/master/LICENSE) |
| shared-engine | Kubernetes CSI external-provisioner `v5.3.0-20260514` (Longhorn external OCI asset) | [Apache-2.0](https://github.com/kubernetes-csi/external-provisioner/blob/master/LICENSE) |
| shared-engine | Kubernetes CSI external-resizer `v2.1.0-20260514` (Longhorn external OCI asset) | [Apache-2.0](https://github.com/kubernetes-csi/external-resizer/blob/master/LICENSE) |
| shared-engine | Kubernetes CSI livenessprobe `v2.19.0` (Longhorn external OCI asset) | [Apache-2.0](https://github.com/kubernetes-csi/livenessprobe/blob/master/LICENSE) |
| shared-engine | Rancher kubectl `v1.30.3` (system-upgrade-controller external OCI asset) | [Apache-2.0](https://github.com/kubernetes/kubectl/blob/master/LICENSE) |
| shared-engine | Kubernetes e2e BusyBox `1.36.1-1` (`registry.k8s.io/e2e-test-images/busybox`, digest-pinned probe conformance helper) | [GPL-2.0-only](https://spdx.org/licenses/GPL-2.0-only.html) |
| shared-engine | Open-iSCSI / `iscsi-initiator-utils` host dependency for Longhorn volumes (installed by `Engine.sh` when missing) | [GPL-2.0-only](https://github.com/open-iscsi/open-iscsi/blob/master/COPYING) |
| shared-engine | NFS client utilities (`nfs-common`, `nfs-utils`, or `nfs-client`) host dependency for Longhorn RWX volumes (installed by `Engine.sh` when missing) | [GPL-2.0-or-later with BSD components](https://github.com/linux-nfs/nfs-utils/blob/master/COPYING) |
| shared-engine | iptables (host K3s API firewall rule management) | [GPL-2.0-only](https://git.netfilter.org/iptables/tree/COPYING) |
| shared-engine | Python (system Python on Linux, used by `Engine.sh` deployment helpers) | [PSF License](https://docs.python.org/3/license.html) |
| shared-engine | Go toolchain 1.25.12 (native Linux `api-backend` build helper installs official Go into `Dependencies/Go` when missing; release workflow builds exact-source node-manager archive verifier and production Go application binaries) | [BSD-3-Clause](https://go.dev/LICENSE) |
| shared-engine validation only | Go toolchain 1.26.8 (isolated admission-policy tests; not Engine runtime toolchain) | [BSD-3-Clause](https://go.dev/LICENSE) |
| shared-engine | Go standard library/runtime (compiled into `borealis-node-manager` in central SSH bootstrap release assets) | [BSD-3-Clause](https://go.dev/LICENSE) |
| shared-engine | Host systemd manager, `systemd-run`, `systemctl` and `busctl` (Ubuntu-provided; systemd255 baseline for central SSH supervision/watchdogs, read-only networkd ownership and persistent startup-wiring queries) | [LGPL-2.1-or-later](https://github.com/systemd/systemd/blob/v255/LICENSE.LGPL2.1) |
| shared-engine | shadow-utils `useradd` / `groupadd` (Ubuntu host-provided; fixed journaled fresh runtime-account establishment) | [BSD-3-Clause and file-specific licenses](https://github.com/shadow-maint/shadow/blob/master/COPYING) |
| shared-engine | GNU C Library `getent` (Ubuntu host-provided; bounded read-only runtime-account custody observation) | [LGPL-2.1-or-later](https://github.com/bminor/glibc/blob/master/nss/getent.c) |
| shared-engine | iproute2 `ip` (Ubuntu host-provided; read-only SSH and node-manager IPv4 address/link/route/rule observations) | [GPL-2.0-or-later](https://github.com/iproute2/iproute2/blob/main/COPYING) |
| shared-engine | Netplan / libnetplan / python3-netplan / netplan.io (Ubuntu host-provided parser and native generator; SSH declarations and private-root render correspondence, isolated CI fixtures; native generator tested at 1.1.2) | [GPL-3.0-only](https://github.com/canonical/netplan/blob/1.1.2/COPYING) |
| shared-engine | PyYAML / python3-yaml (Ubuntu host-provided parser for Netplan's rendered in-memory state; SSH observer and CI fixtures) | [MIT](https://github.com/yaml/pyyaml/blob/main/LICENSE) |
| shared-engine | PyYAML 6.0.3 (repository validation and external release-input manifest parser) | [MIT](https://github.com/yaml/pyyaml/blob/main/LICENSE) |
| shared-engine | Zensical 0.0.55 (documentation validation and Pages build) | [MIT](https://github.com/zensical/zensical/blob/main/LICENSE) |
| shared-engine | actionlint v1.7.7 (GitHub Actions workflow validation) | [MIT](https://github.com/rhysd/actionlint/blob/main/LICENSE.txt) |
| shared-engine validation only | Node.js 22.23.4 and bundled npm 10.9.9 (user-local development tools; runtime container remains Node.js22 Alpine) | [Node.js MIT](https://github.com/nodejs/node/blob/v22.23.4/LICENSE), [npm Artistic-2.0](https://github.com/npm/cli/blob/v10.9.9/LICENSE) |
| shared-engine | GitHub CLI (GitHub-hosted runner release tooling; user-local development version2.103.2) | [MIT](https://github.com/cli/cli/blob/trunk/LICENSE) |
| shared-engine | ShellCheck (Ubuntu runner shell validation; user-local development version0.11.0) | [GPL-3.0-only](https://github.com/koalaman/shellcheck/blob/master/LICENSE) |
| shared-engine | PowerShell (GitHub runner `.ps1` parser; user-local development version7.6.9) | [MIT](https://github.com/PowerShell/PowerShell/blob/master/LICENSE.txt) |

## Engine Admission-policy Test Dependencies

Isolated `Tests/tools/admissionpolicy` module uses Kubernetes1.36.3's compiler, matchers and JSON patcher. These libraries run only in portable validation; Engine application modules and runtime images do not include them. Inventory includes every direct and indirect module requirement; `go.sum` locks downloaded content.

| Service / Runtime Area | Software | License |
| --- | --- | --- |
| Engine validation only | k8s.io/api v0.36.3 | [Apache-2.0](https://pkg.go.dev/k8s.io/api@v0.36.3?tab=licenses) |
| Engine validation only | k8s.io/apimachinery v0.36.3 | [Apache-2.0](https://pkg.go.dev/k8s.io/apimachinery@v0.36.3?tab=licenses) |
| Engine validation only | k8s.io/apiserver v0.36.3 | [Apache-2.0](https://pkg.go.dev/k8s.io/apiserver@v0.36.3?tab=licenses) |
| Engine validation only | k8s.io/client-go v0.36.3 | [Apache-2.0](https://pkg.go.dev/k8s.io/client-go@v0.36.3?tab=licenses) |
| Engine validation only | cel.dev/expr v0.25.1 | [Apache-2.0](https://pkg.go.dev/cel.dev/expr@v0.25.1?tab=licenses) |
| Engine validation only | github.com/antlr4-go/antlr/v4 v4.13.0 | [BSD-3-Clause](https://pkg.go.dev/github.com/antlr4-go/antlr/v4@v4.13.0?tab=licenses) |
| Engine validation only | github.com/beorn7/perks v1.0.1 | [MIT](https://pkg.go.dev/github.com/beorn7/perks@v1.0.1?tab=licenses) |
| Engine validation only | github.com/blang/semver/v4 v4.0.0 | [MIT](https://pkg.go.dev/github.com/blang/semver/v4@v4.0.0?tab=licenses) |
| Engine validation only | github.com/cenkalti/backoff/v5 v5.0.3 | [MIT](https://pkg.go.dev/github.com/cenkalti/backoff/v5@v5.0.3?tab=licenses) |
| Engine validation only | github.com/cespare/xxhash/v2 v2.3.0 | [MIT](https://pkg.go.dev/github.com/cespare/xxhash/v2@v2.3.0?tab=licenses) |
| Engine validation only | github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc | [ISC](https://pkg.go.dev/github.com/davecgh/go-spew@v1.1.2-0.20180830191138-d8f796af33cc?tab=licenses) |
| Engine validation only | github.com/emicklei/go-restful/v3 v3.13.0 | [MIT](https://pkg.go.dev/github.com/emicklei/go-restful/v3@v3.13.0?tab=licenses) |
| Engine validation only | github.com/felixge/httpsnoop v1.0.4 | [MIT](https://pkg.go.dev/github.com/felixge/httpsnoop@v1.0.4?tab=licenses) |
| Engine validation only | github.com/fsnotify/fsnotify v1.9.0 | [BSD-3-Clause](https://pkg.go.dev/github.com/fsnotify/fsnotify@v1.9.0?tab=licenses) |
| Engine validation only | github.com/fxamacker/cbor/v2 v2.9.0 | [MIT](https://pkg.go.dev/github.com/fxamacker/cbor/v2@v2.9.0?tab=licenses) |
| Engine validation only | github.com/go-logr/logr v1.4.3 | [Apache-2.0](https://pkg.go.dev/github.com/go-logr/logr@v1.4.3?tab=licenses) |
| Engine validation only | github.com/go-logr/stdr v1.2.2 | [Apache-2.0](https://pkg.go.dev/github.com/go-logr/stdr@v1.2.2?tab=licenses) |
| Engine validation only | github.com/go-openapi/jsonpointer v0.21.0 | [Apache-2.0](https://pkg.go.dev/github.com/go-openapi/jsonpointer@v0.21.0?tab=licenses) |
| Engine validation only | github.com/go-openapi/jsonreference v0.20.2 | [Apache-2.0](https://pkg.go.dev/github.com/go-openapi/jsonreference@v0.20.2?tab=licenses) |
| Engine validation only | github.com/go-openapi/swag v0.23.0 | [Apache-2.0](https://pkg.go.dev/github.com/go-openapi/swag@v0.23.0?tab=licenses) |
| Engine validation only | github.com/google/cel-go v0.26.0 | [Apache-2.0](https://pkg.go.dev/github.com/google/cel-go@v0.26.0?tab=licenses) |
| Engine validation only | github.com/google/gnostic-models v0.7.0 | [Apache-2.0](https://pkg.go.dev/github.com/google/gnostic-models@v0.7.0?tab=licenses) |
| Engine validation only | github.com/google/uuid v1.6.0 | [BSD-3-Clause](https://pkg.go.dev/github.com/google/uuid@v1.6.0?tab=licenses) |
| Engine validation only | github.com/grpc-ecosystem/grpc-gateway/v2 v2.27.7 | [BSD-3-Clause](https://pkg.go.dev/github.com/grpc-ecosystem/grpc-gateway/v2@v2.27.7?tab=licenses) |
| Engine validation only | github.com/inconshreveable/mousetrap v1.1.0 | [Apache-2.0](https://pkg.go.dev/github.com/inconshreveable/mousetrap@v1.1.0?tab=licenses) |
| Engine validation only | github.com/josharian/intern v1.0.0 | [MIT](https://pkg.go.dev/github.com/josharian/intern@v1.0.0?tab=licenses) |
| Engine validation only | github.com/json-iterator/go v1.1.12 | [MIT](https://pkg.go.dev/github.com/json-iterator/go@v1.1.12?tab=licenses) |
| Engine validation only | github.com/mailru/easyjson v0.7.7 | [MIT](https://pkg.go.dev/github.com/mailru/easyjson@v0.7.7?tab=licenses) |
| Engine validation only | github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd | [Apache-2.0](https://pkg.go.dev/github.com/modern-go/concurrent@v0.0.0-20180306012644-bacd9c7ef1dd?tab=licenses) |
| Engine validation only | github.com/modern-go/reflect2 v1.0.3-0.20250322232337-35a7c28c31ee | [Apache-2.0](https://pkg.go.dev/github.com/modern-go/reflect2@v1.0.3-0.20250322232337-35a7c28c31ee?tab=licenses) |
| Engine validation only | github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 | [BSD-3-Clause](https://pkg.go.dev/github.com/munnerz/goautoneg@v0.0.0-20191010083416-a7dc8b61c822?tab=licenses) |
| Engine validation only | github.com/pmezard/go-difflib v1.0.1-0.20181226105442-5d4384ee4fb2 | [BSD-2-Clause](https://pkg.go.dev/github.com/pmezard/go-difflib@v1.0.1-0.20181226105442-5d4384ee4fb2?tab=licenses) |
| Engine validation only | github.com/prometheus/client_golang v1.23.2 | [Apache-2.0](https://pkg.go.dev/github.com/prometheus/client_golang@v1.23.2?tab=licenses) |
| Engine validation only | github.com/prometheus/client_model v0.6.2 | [Apache-2.0](https://pkg.go.dev/github.com/prometheus/client_model@v0.6.2?tab=licenses) |
| Engine validation only | github.com/prometheus/common v0.67.5 | [Apache-2.0](https://pkg.go.dev/github.com/prometheus/common@v0.67.5?tab=licenses) |
| Engine validation only | github.com/prometheus/procfs v0.19.2 | [Apache-2.0](https://pkg.go.dev/github.com/prometheus/procfs@v0.19.2?tab=licenses) |
| Engine validation only | github.com/spf13/cobra v1.10.2 | [Apache-2.0](https://pkg.go.dev/github.com/spf13/cobra@v1.10.2?tab=licenses) |
| Engine validation only | github.com/spf13/pflag v1.0.9 | [BSD-3-Clause](https://pkg.go.dev/github.com/spf13/pflag@v1.0.9?tab=licenses) |
| Engine validation only | github.com/stoewer/go-strcase v1.3.0 | [MIT](https://pkg.go.dev/github.com/stoewer/go-strcase@v1.3.0?tab=licenses) |
| Engine validation only | github.com/x448/float16 v0.8.4 | [MIT](https://pkg.go.dev/github.com/x448/float16@v0.8.4?tab=licenses) |
| Engine validation only | go.opentelemetry.io/auto/sdk v1.2.1 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/auto/sdk@v1.2.1?tab=licenses) |
| Engine validation only | go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.65.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp@v0.65.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/otel v1.41.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/otel@v1.41.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.40.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/otel/exporters/otlp/otlptrace@v1.40.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.40.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc@v1.40.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/otel/metric v1.41.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/otel/metric@v1.41.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/otel/sdk v1.40.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/otel/sdk@v1.40.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/otel/trace v1.41.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/otel/trace@v1.41.0?tab=licenses) |
| Engine validation only | go.opentelemetry.io/proto/otlp v1.9.0 | [Apache-2.0](https://pkg.go.dev/go.opentelemetry.io/proto/otlp@v1.9.0?tab=licenses) |
| Engine validation only | go.yaml.in/yaml/v2 v2.4.3 | [Apache-2.0 AND MIT](https://pkg.go.dev/go.yaml.in/yaml/v2@v2.4.3?tab=licenses) |
| Engine validation only | go.yaml.in/yaml/v3 v3.0.4 | [Apache-2.0 AND MIT](https://pkg.go.dev/go.yaml.in/yaml/v3@v3.0.4?tab=licenses) |
| Engine validation only | golang.org/x/exp v0.0.0-20251219203646-944ab1f22d93 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/exp@v0.0.0-20251219203646-944ab1f22d93?tab=licenses) |
| Engine validation only | golang.org/x/net v0.49.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/net@v0.49.0?tab=licenses) |
| Engine validation only | golang.org/x/oauth2 v0.34.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/oauth2@v0.34.0?tab=licenses) |
| Engine validation only | golang.org/x/sync v0.19.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/sync@v0.19.0?tab=licenses) |
| Engine validation only | golang.org/x/sys v0.40.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/sys@v0.40.0?tab=licenses) |
| Engine validation only | golang.org/x/term v0.39.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/term@v0.39.0?tab=licenses) |
| Engine validation only | golang.org/x/text v0.33.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/text@v0.33.0?tab=licenses) |
| Engine validation only | golang.org/x/time v0.14.0 | [BSD-3-Clause](https://pkg.go.dev/golang.org/x/time@v0.14.0?tab=licenses) |
| Engine validation only | google.golang.org/genproto/googleapis/api v0.0.0-20260128011058-8636f8732409 | [Apache-2.0](https://pkg.go.dev/google.golang.org/genproto/googleapis/api@v0.0.0-20260128011058-8636f8732409?tab=licenses) |
| Engine validation only | google.golang.org/genproto/googleapis/rpc v0.0.0-20260128011058-8636f8732409 | [Apache-2.0](https://pkg.go.dev/google.golang.org/genproto/googleapis/rpc@v0.0.0-20260128011058-8636f8732409?tab=licenses) |
| Engine validation only | google.golang.org/grpc v1.79.3 | [Apache-2.0](https://pkg.go.dev/google.golang.org/grpc@v1.79.3?tab=licenses) |
| Engine validation only | google.golang.org/protobuf v1.36.12-0.20260120151049-f2248ac996af | [BSD-3-Clause](https://pkg.go.dev/google.golang.org/protobuf@v1.36.12-0.20260120151049-f2248ac996af?tab=licenses) |
| Engine validation only | gopkg.in/evanphx/json-patch.v4 v4.13.0 | [BSD-3-Clause](https://pkg.go.dev/gopkg.in/evanphx/json-patch.v4@v4.13.0?tab=licenses) |
| Engine validation only | gopkg.in/inf.v0 v0.9.1 | [BSD-3-Clause](https://pkg.go.dev/gopkg.in/inf.v0@v0.9.1?tab=licenses) |
| Engine validation only | gopkg.in/yaml.v3 v3.0.1 | [Apache-2.0 AND MIT](https://pkg.go.dev/gopkg.in/yaml.v3@v3.0.1?tab=licenses) |
| Engine validation only | k8s.io/component-base v0.36.3 | [Apache-2.0](https://pkg.go.dev/k8s.io/component-base@v0.36.3?tab=licenses) |
| Engine validation only | k8s.io/klog/v2 v2.140.0 | [Apache-2.0](https://pkg.go.dev/k8s.io/klog/v2@v2.140.0?tab=licenses) |
| Engine validation only | k8s.io/kube-openapi v0.0.0-20260317180543-43fb72c5454a | [Apache-2.0](https://pkg.go.dev/k8s.io/kube-openapi@v0.0.0-20260317180543-43fb72c5454a?tab=licenses) |
| Engine validation only | k8s.io/utils v0.0.0-20260210185600-b8788abfbbc2 | [Apache-2.0](https://pkg.go.dev/k8s.io/utils@v0.0.0-20260210185600-b8788abfbbc2?tab=licenses) |
| Engine validation only | sigs.k8s.io/apiserver-network-proxy/konnectivity-client v0.34.0 | [Apache-2.0](https://pkg.go.dev/sigs.k8s.io/apiserver-network-proxy/konnectivity-client@v0.34.0?tab=licenses) |
| Engine validation only | sigs.k8s.io/json v0.0.0-20250730193827-2d320260d730 | [Apache-2.0](https://pkg.go.dev/sigs.k8s.io/json@v0.0.0-20250730193827-2d320260d730?tab=licenses) |
| Engine validation only | sigs.k8s.io/randfill v1.0.0 | [Apache-2.0](https://pkg.go.dev/sigs.k8s.io/randfill@v1.0.0?tab=licenses) |
| Engine validation only | sigs.k8s.io/structured-merge-diff/v6 v6.3.3 | [Apache-2.0](https://pkg.go.dev/sigs.k8s.io/structured-merge-diff/v6@v6.3.3?tab=licenses) |
| Engine validation only | sigs.k8s.io/yaml v1.6.0 | [Apache-2.0 AND MIT](https://pkg.go.dev/sigs.k8s.io/yaml@v1.6.0?tab=licenses) |

## Maintenance Notes

- Update this file whenever a dependency is added, removed, upgraded to a materially different licensed product, bundled into `Dependencies/`, or downloaded by bootstrap/runtime scripts.
- Keep Agent and Engine inventories separate so deployment reviewers can quickly assess licensing impact by runtime.
- Keep Engine dependency entries under the service that installs or vendors them. Use `shared-engine` for deployment or cross-container orchestration dependencies.
- WebUI lockfile records resolved transitive dependencies; SBOM policy validates direct manifest/lock alignment, while this human inventory remains focused on direct and bundled runtime dependencies.
- Dependabot security updates stay enabled across monitored ecosystems, but routine version updates are rate-limited and grouped by runtime blast radius. Treat Agent Go, Engine Go, Python, WebUI, GitHub Actions, and Docker base-image updates as separate review lanes.
- Python package majors, WebUI package majors, and Docker base-image major/runtime-line changes need planned upgrade work before merging. PostgreSQL major, Node major, and Python base-image minor/major jumps are intentionally suppressed from routine Dependabot version-update PRs.
