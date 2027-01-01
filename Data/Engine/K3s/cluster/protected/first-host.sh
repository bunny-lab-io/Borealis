#!/usr/bin/env bash
# Called only by initialize-first-host under the provisioning owner's lock.
# Never source the retired conversion script or start a standalone database.
set -euo pipefail
umask 077
journal=/etc/borealis/initial-bootstrap
[[ $EUID == 0 && $# == 1 && "$PWD" == /opt/Borealis &&
   /proc/self/fd/3 -ef /etc/borealis/first-host.json &&
   -f "$journal/initial-02.json" && ! -e "$journal/initial-15.json" &&
   $BOREALIS_FIRST_HOST_ALLOCATION =~ ^[0-9a-f]{64}$ ]] || exit 64
flock -xn 3
printf '%s  /etc/borealis/first-host.json\n' "$BOREALIS_FIRST_HOST_ALLOCATION" | sha256sum --status --strict -c -
[[ "$(stat -c %u:%g:%a "$BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES")" == 0:64646:750 ]]
export BOREALIS_ENGINE_LIBRARY_MODE=1
source /opt/Borealis/Engine.sh
assets=$K3S_CLUSTER_ASSET_DIR
media=$BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES/$BOREALIS_CLUSTER_SNAPSHOT_CANDIDATE
manager=$CONTAINER_SOURCE_DIR/api-backend/dist/borealis-node-manager

# Publish complete data without replacing an existing destination. Only the
# just-created temporary file is scratch. Never leave a linked executable.
publish() (
  local target=$1 mode=$2 temp
  temp=$(mktemp -- "${target}.first-XXXXXXXX")
  trap 'rm -f -- "$temp"' EXIT
  cat >"$temp"
  chmod "$mode" "$temp"
  sync "$temp"
  if [[ ! -e $target && ! -L $target ]]; then
    mv -nT -- "$temp" "$target"
    [[ ! -e "$temp" ]]
    sync -f "$(dirname "$target")"
  else
    [[ -f $target && ! -L $target ]]
    cmp -s "$temp" "$target"
  fi
  [[ -f $target && ! -L $target && "$(stat -c %u:%a:%h "$target")" == "0:$mode:1" ]]
)

registration_matches() {
  [[ ! -L "$BOREALIS_NODE_MANAGER_BINARY" && ! -L "$BOREALIS_NODE_MANAGER_REVISION_FILE" &&
     -s "$BOREALIS_NODE_MANAGER_TOKEN_FILE" && ! -L "$BOREALIS_NODE_MANAGER_TOKEN_FILE" &&
     "$(stat -c %u:%g:%a "$BOREALIS_NODE_MANAGER_TOKEN_FILE")" == 0:64646:640 &&
     "$(cat "$BOREALIS_NODE_MANAGER_REVISION_FILE")" == "$BOREALIS_ENGINE_SOURCE_SHA" ]]
  cmp -s "$manager" "$BOREALIS_NODE_MANAGER_BINARY"
  cmp -s "$assets/node-manager.service" /etc/systemd/system/borealis-node-manager.service
  cmp -s /etc/borealis/development-catalog.env <(printf 'BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES=%s\n' "$BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES")
}

start_server() {
  [[ ! -e "$journal/initial-03.json" ]]
  validate_k3s_baseline_settings
  ensure_systemctl_for_k3s
  mkdir -p "$K3S_CONFIG_DIR" "$DEPLOY_DIR"
  for tool in curl python3 iptables; do command_exists "$tool" || exit 65; done
  render_k3s_borealis_config | publish "$K3S_BOREALIS_CONFIG" 644
  render_k3s_registries_config | publish "$K3S_REGISTRIES_CONFIG" 600
  # The very first native voter sample already requires every eligibility
  # label. Supply them at registration on this one new node only.
  publish "$K3S_CONFIG_DIR/30-borealis-cluster.yaml" 600 <<'FIRST_NODE'
cluster-init: true
node-label+:
  - "borealis.io/application-state=active"
  - "borealis.io/control-plane-eligible=true"
  - "borealis.io/edge-eligible=true"
  - "borealis.io/scheduler-eligible=true"
  - "borealis.io/postgres-primary-eligible=true"
FIRST_NODE
  publish /usr/local/bin/k3s 755 <"$media/k3s/borealis-node-k3s-linux-amd64"
  # Unit and exact empty environment are create-only native publications.
  # No first API exposure before the normal Borealis firewall is effective.
  ensure_k3s_api_firewall
  systemctl daemon-reload
  [[ "$(systemctl show --value -p FragmentPath k3s.service)" == /etc/systemd/system/k3s.service &&
     -z "$(systemctl show --value -p DropInPaths k3s.service)" ]]
  systemctl is-enabled --quiet k3s.service || systemctl enable k3s.service
  systemctl is-active --quiet k3s.service || systemctl start k3s.service
  verify_k3s_kubeconfig
  wait_for_k3s_nodes_ready
  verify_k3s_container_runtime
  python3 -I "$SCRIPT_DIR/Data/Engine/K3s/apparmor/ensure_profiles.py" "$SCRIPT_DIR" /usr/local/bin/k3s
  verify_k3s_packaged_ingress_disabled
  ensure_k3s_namespace
}

# Publish a complete render before exposing any file. The retained digests
# distinguish a rename that committed from an unrelated pre-existing file.
first_environment() (
  local host=$1 bundle="$DEPLOY_DIR/.first-host-environment" stage file dest
  [[ ! -L "$bundle" ]]
  if [[ ! -e "$bundle" ]]; then
    for dest in "$RUNTIME_ENV" "$COMPOSE_ENV" "$WEBUI_ENV"; do
      [[ ! -e $dest && ! -L $dest ]]
    done
    stage=$(mktemp -d -- "$DEPLOY_DIR/.render-XXXXXXXX")
    (
      local RUNTIME_ENV="$stage/runtime.env" COMPOSE_ENV="$stage/compose.env" WEBUI_ENV="$stage/webui-frontend.env"
      write_compose_env prod "$host" "" "" internal-only "$host" first-host-projection
      cd "$stage"
      sha256sum runtime.env compose.env webui-frontend.env >SHA256SUMS
      sync -f .
    )
    mv -nT -- "$stage" "$bundle"
    [[ ! -e "$stage" ]]
    sync -f "$DEPLOY_DIR"
  fi
  [[ -d "$bundle" && "$(stat -c %u:%a "$bundle")" == 0:700 && -f "$bundle/SHA256SUMS" && ! -L "$bundle/SHA256SUMS" ]]
  for dest in "$RUNTIME_ENV" "$COMPOSE_ENV" "$WEBUI_ENV"; do
    file=$(basename "$dest")
    if [[ -e "$bundle/$file" ]]; then
      [[ ! -L "$bundle/$file" && ! -e $dest && ! -L $dest ]]
      mv -nT -- "$bundle/$file" "$dest"
      sync -f "$DEPLOY_DIR"
    fi
    [[ ! -e "$bundle/$file" && -f $dest && ! -L $dest && "$(stat -c %u:%h "$dest")" == 0:1 ]]
    if [[ "$dest" == "$WEBUI_ENV" ]]; then
      [[ "$(stat -c %a "$dest")" == 600 ]]
    else
      [[ "$(stat -c %g:%a "$dest")" == 64646:640 ]]
    fi
  done
  cd "$DEPLOY_DIR"
  sha256sum runtime.env compose.env webui-frontend.env | cmp -s - "$bundle/SHA256SUMS"
)

prepare_runtime_inputs() {
  ensure_engine_runtime_identity
  ensure_service_tree
  local host=$BOREALIS_PUBLIC_HOSTNAME
  validate_engine_fqdn "$host" 'Engine FQDN' >/dev/null
  ensure_local_ca_material internal-only "$host" "$host"
  first_environment "$host"
  [[ -s "$RUNTIME_ENV" && -s "$COMPOSE_ENV" ]]
  [[ "$(read_env_value BOREALIS_PUBLIC_HOSTNAME)" == "$host" &&
     "$(read_env_value BOREALIS_DB_SSLMODE)" == require &&
     "$(read_env_value BOREALIS_DEPLOYMENT_PROFILE_RANK)" == 2 ]]
  ! grep -Eq '^(BOREALIS_DATABASE_URL|POSTGRES_PASSWORD)=' "$RUNTIME_ENV" "$COMPOSE_ENV" || exit 65
  install -d -m 0700 -o root -g root "$RUNTIME_ROOT/Services/wireguard-tunnel/secrets"
  local secret=borealis-api-backend-runtime-env observed
  observed="$(k3s_kubectl -n borealis get secret "$secret" --ignore-not-found -o name)" || return 1
  if [[ -z "$observed" ]]; then
    k3s_kubectl -n borealis create secret generic "$secret" --from-env-file="$RUNTIME_ENV"
  fi
  # Compare exactly the projection, without logging or retaining Secret data.
  k3s_kubectl -n borealis get secret "$secret" -o json | python3 -I -c '
import base64,json,pathlib,sys
obj=json.load(sys.stdin)
expected={}
for line in pathlib.Path(sys.argv[1]).read_text().splitlines():
    if line and not line.startswith("#"):
        key,sep,value=line.partition("=")
        if not sep or key in expected: raise SystemExit(1)
        expected[key]=base64.b64encode(value.encode()).decode()
if not expected or obj.get("data")!=expected or obj.get("type")!="Opaque": raise SystemExit(1)
' "$RUNTIME_ENV"
}

prepare_dependencies() {
  [[ -f "$journal/initial-04.json" && ! -e "$journal/initial-05.json" ]]
  if [[ ! -e /etc/borealis/voter ]]; then
    install -d -m 0750 -o root -g 64646 /etc/borealis/voter
  fi
  [[ -d /etc/borealis/voter && ! -L /etc/borealis/voter && "$(stat -c %u:%g:%a /etc/borealis/voter)" == 0:64646:750 ]]
  prepare_runtime_inputs
  ensure_longhorn_node_dependencies
  bash "$assets/apply-pinned-dependencies.sh"
  local object
  source "$assets/protected/first-trust.sh"
  first_host_wait 80 -n cert-manager rollout status deployment/cert-manager-webhook
  for object in crds snapshot-controller worker-identity-review worker-shell aegis-mtls; do
    k3s_kubectl apply --server-side --field-manager=borealis-cluster-bootstrap -f "$assets/$object.yaml"
  done
  prepare_first_trust
  # Initial admission must never create the legacy generic controller.
  python3 -I - "$assets/controller.yaml" <<'PY' | k3s_kubectl apply --server-side --field-manager=borealis-engine -f -
import pathlib,re,sys
docs=pathlib.Path(sys.argv[1]).read_text().split("\n---\n")
out=[]
for doc in docs:
    kind=re.findall(r"^kind: (\S+)$",doc,re.M)
    if len(kind)!=1: raise SystemExit(1)
    if kind[0] in {"Deployment","Service"}: continue
    if kind[0] not in {"Namespace","ServiceAccount","ClusterRole","ClusterRoleBinding","Role","RoleBinding","PodDisruptionBudget"}: raise SystemExit(1)
    out.append(doc)
print("\n---\n".join(out))
PY
  k3s_kubectl apply --server-side --field-manager=borealis-engine -f "$assets/protected/quorum.json"
  printf 'BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES=%s\n' "$BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES" | publish /etc/borealis/development-catalog.env 600
  if [[ ! -e "$BOREALIS_NODE_MANAGER_REVISION_FILE" ]]; then
    if [[ -e "$BOREALIS_NODE_MANAGER_BINARY" ]]; then cmp -s "$manager" "$BOREALIS_NODE_MANAGER_BINARY"; fi
    install_borealis_node_manager_files
    printf '%s\n' "$BOREALIS_ENGINE_SOURCE_SHA" | publish "$BOREALIS_NODE_MANAGER_REVISION_FILE" 600
  fi
  registration_matches
}

readback() {
  registration_matches
  source "$assets/protected/first-trust.sh"
  prepare_first_trust verify
  first_host_wait 83 -n cnpg-system rollout status deployment/cnpg-controller-manager
  first_host_wait 84 -n longhorn-system rollout status daemonset/longhorn-manager
  first_host_wait 85 -n kube-system rollout status deployment/snapshot-controller
  k3s_kubectl -n borealis auth can-i get failoverquorums.postgresql.cnpg.io/borealis-postgres --as=system:serviceaccount:borealis:borealis-cluster-controller --quiet
}

# A package tool or curl failure must never look like a pending watch.
# Reserve the private status range for first_host_wait in this shell.
trap 'rc=$?; if ((rc >= 80 && rc <= 85 && rc != ${first_watch_hold:-0})); then exit 1; fi' EXIT
case "$1" in
  server) start_server ;;
  dependencies) prepare_dependencies ;;
  readback) readback ;;
  *) exit 64 ;;
esac
