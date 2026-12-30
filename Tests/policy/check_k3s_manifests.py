#!/usr/bin/env python3
"""Render production Engine.sh YAML and enforce Borealis K3s security contract."""

from __future__ import annotations

import argparse
from pathlib import Path
import subprocess
import sys
import tempfile

try:
    import yaml
except ImportError:
    print("K3S POLICY FAIL: PyYAML missing; install Tests/requirements-policy.txt", file=sys.stderr)
    raise SystemExit(127)


ROOT = Path(__file__).resolve().parents[2]
NAMESPACE = "borealis"
HOST_NETWORK_ALLOWLIST = {"traefik-edge", "wireguard-tunnel"}
CAPABILITY_ALLOWLIST = {
    ("traefik-edge", "traefik-edge"): {"DAC_OVERRIDE", "NET_BIND_SERVICE"},
    ("wireguard-tunnel", "wireguard-tunnel"): {"NET_ADMIN", "NET_RAW"},
    ("postgres-db", "postgres-data-permissions"): {"CHOWN", "DAC_OVERRIDE", "FOWNER"},
}
TRANSIENT_DRAIN_COMMAND = (
    "trap 'rm -f /tmp/borealis-draining' EXIT; "
    "touch /tmp/borealis-draining; sleep 10"
)
TRANSIENT_DRAIN_WORKLOADS = {
    ("api-backend", "api-backend"),
    ("borealis-operator", "borealis-operator"),
    ("job-scheduler", "job-scheduler"),
    ("remote-desktop-guacd", "remote-desktop-guacd"),
    ("traefik-edge", "traefik-edge"),
    ("webui-frontend", "webui-frontend"),
}


def validate_startup_liveness_guard(container: dict, workload: str) -> None:
    startup = container.get("startupProbe") or {}
    liveness = container.get("livenessProbe") or {}
    if not startup or not liveness:
        return
    startup_budget = (
        int(startup.get("initialDelaySeconds") or 0)
        + int(startup.get("periodSeconds") or 10) * int(startup.get("failureThreshold") or 3)
        + int(startup.get("timeoutSeconds") or 1)
    )
    liveness_delay = int(liveness.get("initialDelaySeconds") or 0)
    if liveness_delay <= startup_budget:
        fail(
            f"{workload} liveness initial delay {liveness_delay}s must exceed "
            f"startup failure budget {startup_budget}s for Kubernetes issue 141155"
        )


def validate_transient_drain_hook(container: dict, workload: str, required: bool) -> None:
    lifecycle = container.get("lifecycle") or {}
    pre_stop = lifecycle.get("preStop") or {}
    command = ((pre_stop.get("exec") or {}).get("command") or [])
    uses_drain_marker = any("/tmp/borealis-draining" in str(item) for item in command)
    if not required and not uses_drain_marker:
        return
    if (
        len(command) != 3
        or command[0] not in {"sh", "/bin/sh"}
        or command[1] != "-c"
        or command[2] != TRANSIENT_DRAIN_COMMAND
    ):
        fail(
            f"{workload} preStop must create and remove transient drain marker "
            "within bounded hook"
        )


def validate_probe_conformance_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/run-probe-conformance.sh"
    try:
        source = path.read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read K3s probe conformance script: {exc}")
    required = {
        "/state/fail-liveness": "controlled liveness failure",
        ".status.containerStatuses[0].containerID": "replacement container identity check",
        "replacement startup-probe:failure": "replacement startup execution proof",
        "replacement liveness-probe:": "premature replacement liveness rejection",
        "Kubernetes issue 141155": "upstream regression context",
        "nodeName: __BOREALIS_CONFORMANCE_NODE__": "local K3s node pin",
        'node_name="$(hostname -s': "local K3s node identity",
        "/etc/rancher/k3s/borealis-probe-conformance.json": "sandbox-writable conformance result path",
        "trial_count=10": "ten consecutive restart trials",
        '"trials":%s': "consecutive-trial result evidence",
        "initialDelaySeconds: 8": "liveness delay mitigation",
        "pod-restart-policy-liveness-delay-guard-v1": "guarded multi-trial conformance contract",
    }
    for marker, description in required.items():
        if marker not in source:
            fail(f"probe conformance lost {description}")
    if "kill -KILL 1" in source or "kill -TERM 1" in source:
        fail("probe conformance must trigger restart through liveness failure, not direct PID 1 signal")
    service_path = ROOT / "Data/Engine/K3s/cluster/node-manager.service"
    try:
        service_source = service_path.read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read node-manager service: {exc}")
    if "ReadWritePaths=" not in service_source or "/etc/rancher/k3s" not in service_source:
        fail("node-manager sandbox must allow fixed conformance result directory")
    if "/var/lib/rancher/k3s/server" in service_source:
        fail("node-manager sandbox must not receive broad K3s server-state write access")
    for relative in (
        "Engine.sh",
        "Data/Engine/K3s/cluster/cluster-node-workflow.sh",
        "Data/Engine/Containers/api-backend/cmd/borealis-node-manager/main.go",
    ):
        consumer = ROOT / relative
        try:
            consumer_source = consumer.read_text(encoding="utf-8")
        except OSError as exc:
            fail(f"cannot read conformance record consumer {relative}: {exc}")
        if "/etc/rancher/k3s/borealis-probe-conformance.json" not in consumer_source:
            fail(f"conformance record consumer {relative} lost fixed sandbox-writable path")
        if "/var/lib/rancher/k3s/server/borealis-probe-conformance.json" in consumer_source:
            fail(f"conformance record consumer {relative} retained read-only server-state path")
        if "pod-restart-policy-liveness-delay-guard-v1" not in consumer_source:
            fail(f"conformance record consumer {relative} does not require guarded multi-trial contract")


def validate_cluster_scratch(pod: dict, container: dict) -> None:
    path = "/var/tmp/borealis-cluster"
    volumes = [v for v in pod.get("volumes", []) if v.get("name") == "cluster-scratch"]
    mounts = [m for m in container.get("volumeMounts", []) if m.get("name") == "cluster-scratch" or m.get("mountPath") == path]
    settings = [e for e in container.get("env", []) if e.get("name") == "BOREALIS_CLUSTER_SCRATCH_DIR"]
    if volumes != [{"name": "cluster-scratch", "emptyDir": {}}]:
        fail("cluster artifacts require a Pod-local disk emptyDir")
    if mounts != [{"name": "cluster-scratch", "mountPath": path}]:
        fail("cluster artifacts require a writable dedicated scratch mount")
    if settings != [{"name": "BOREALIS_CLUSTER_SCRATCH_DIR", "value": path}]:
        fail("cluster scratch setting must point to the disk volume")


def validate_worker_identity_review() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/worker-identity-review.yaml"
    role, binding, observer, assignment = yaml.safe_load_all(path.read_text(encoding="utf-8"))
    name = "borealis-worker-identity-review"
    rule = {"apiGroups": ["authentication.k8s.io"], "resources": ["tokenreviews"], "verbs": ["create"]}
    subject = {"kind": "ServiceAccount", "name": "borealis-operator", "namespace": "borealis"}
    role_ref = {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": name}
    if (role["kind"] != "ClusterRole" or role["metadata"] != {"name": name} or role.get("rules") != [rule]
            or role.get("aggregationRule") is not None or binding["kind"] != "ClusterRoleBinding"
            or binding["metadata"] != {"name": name} or binding.get("roleRef") != role_ref
            or binding.get("subjects") != [subject]):
        fail("worker identity review must grant only TokenReview creation to the Borealis Operator")
    observer_name = "borealis-worker-placement-observer"
    if (observer != {**role, "metadata": {"name": observer_name},
                     "rules": [{"apiGroups": ["", "metrics.k8s.io"], "resources": ["nodes"], "verbs": ["list"]}]}
            or assignment != {**binding, "metadata": {"name": observer_name}, "roleRef": {**role_ref, "name": observer_name}}):
        fail("only the Operator may list Nodes and NodeMetrics for placement")



def validate_replica_retirement_access(objects: list) -> None:
    # This standalone manifest is also installed on upgrades. Verify it
    # independently so bootstrap permissions cannot mask a missing grant.
    replicas = ["borealis-postgres-1", "borealis-postgres-2", "borealis-postgres-3"]
    grants = [
        ("borealis-retain-removed-replica", "borealis", [
            {"apiGroups": [""], "resources": ["persistentvolumeclaims"], "resourceNames": replicas, "verbs": ["patch", "delete"]},
            {"apiGroups": [""], "resources": ["pods"], "resourceNames": replicas, "verbs": ["delete"]},
            {"apiGroups": ["snapshot.storage.k8s.io"], "resources": ["volumesnapshots"], "verbs": ["get", "list"]},
        ]),
        ("borealis-retired-replica-attachments", None, [
            {"apiGroups": ["storage.k8s.io"], "resources": ["volumeattachments"], "verbs": ["list"]},
            {"apiGroups": ["snapshot.storage.k8s.io"], "resources": ["volumesnapshotcontents"], "verbs": ["get"]},
        ]),
        ("borealis-retired-replica-tickets", "longhorn-system", [
            {"apiGroups": ["longhorn.io"], "resources": ["volumeattachments", "snapshots", "engines"], "verbs": ["get"]},
        ]),
    ]
    subject = {"kind": "ServiceAccount", "name": "borealis-cluster-controller", "namespace": "borealis"}
    if len(objects) != 2 * len(grants):
        fail("replica retirement requires exactly three scoped roles and bindings")
    for name, namespace, rules in grants:
        kind = "Role" if namespace else "ClusterRole"
        metadata = {"name": name}
        if namespace:
            metadata["namespace"] = namespace
        base = {"apiVersion": "rbac.authorization.k8s.io/v1", "metadata": metadata}
        ref = {"apiGroup": "rbac.authorization.k8s.io", "kind": kind, "name": name}
        if {**base, "kind": kind, "rules": rules} not in objects:
            fail(f"unexpected replica retirement permissions for {name}")
        if {**base, "kind": kind + "Binding", "roleRef": ref, "subjects": [subject]} not in objects:
            fail(f"{name} must bind only the Borealis cluster controller")


def validate_cluster_controller_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/controller.yaml"
    try:
        objects = [item for item in yaml.safe_load_all(path.read_text(encoding="utf-8")) if item]
        retirement_objects = list(yaml.safe_load_all(path.with_name("removed-replica.yaml").read_text(encoding="utf-8")))
        validate_replica_retirement_access(retirement_objects)
    except (OSError, yaml.YAMLError) as exc:
        fail(f"cannot parse cluster controller manifest: {exc}")
    # This grant belongs only to the private preparation overlay. Ensure
    # that ordinary controller roles do not already confer it via another rule.
    for item in objects + retirement_objects:
        for rule in (item or {}).get("rules", []):
            if (set(rule.get("apiGroups", [])) & {"postgresql.cnpg.io", "*"}
                    and set(rule.get("resources", [])) & {"failoverquorums", "*"}):
                fail("ordinary controller manifests may not grant protected quorum access")
    deployments = [
        item
        for item in objects
        if item.get("kind") == "Deployment"
        and (item.get("metadata") or {}).get("name") == "borealis-cluster-controller"
    ]
    if len(deployments) != 1:
        fail("cluster controller manifest must contain one controller Deployment")
    pod = (((deployments[0].get("spec") or {}).get("template") or {}).get("spec") or {})
    if pod.get("serviceAccountName") != "borealis-cluster-controller" or pod.get("automountServiceAccountToken") is not True:
        fail("cluster controller must explicitly mount its dedicated ServiceAccount token")
    if (((pod.get("securityContext") or {}).get("seccompProfile") or {}).get("type")) != "RuntimeDefault":
        fail("cluster controller lacks RuntimeDefault seccomp")
    containers = pod.get("containers") or []
    if len(containers) != 1:
        fail("cluster controller must contain one controller container")
    validate_cluster_scratch(pod, containers[0])
    security = containers[0].get("securityContext") or {}
    expected_security = {
        "allowPrivilegeEscalation": False,
        "readOnlyRootFilesystem": True,
        "runAsNonRoot": True,
        "runAsUser": 64646,
        "runAsGroup": 64646,
    }
    for field, expected in expected_security.items():
        if security.get(field) != expected:
            fail(f"cluster controller securityContext {field} must be {expected!r}")
    if set(((security.get("capabilities") or {}).get("drop") or [])) != {"ALL"}:
        fail("cluster controller must drop ALL capabilities")
    resources = containers[0].get("resources") or {}
    if not resources.get("requests") or not resources.get("limits"):
        fail("cluster controller must declare resource requests and limits")
    probes = {
        "startupProbe": "/startup",
        "readinessProbe": "/ready",
        "livenessProbe": "/live",
    }
    for probe_name, expected_path in probes.items():
        probe = containers[0].get(probe_name) or {}
        actual_path = ((probe.get("httpGet") or {}).get("path"))
        if actual_path != expected_path:
            fail(f"cluster controller {probe_name} must use distinct {expected_path} contract")
    validate_startup_liveness_guard(containers[0], "borealis-cluster-controller/controller")
    roles = [
        item
        for item in objects
        if item.get("kind") == "ClusterRole"
        and (item.get("metadata") or {}).get("name") == "borealis-cluster-controller"
    ]
    if len(roles) != 1 or roles[0].get("metadata") != {"name": "borealis-cluster-controller"}:
        fail("cluster controller manifest must contain one dedicated ClusterRole")
    cluster_roles = [item for item in objects if item.get("kind") == "ClusterRole"]
    if len(cluster_roles) != 2 or any("aggregationRule" in role for role in cluster_roles):
        fail("controller must retain only two explicit ClusterRoles without aggregated permissions")
    rules = (roles[0].get("rules") or [])
    namespace_rules = [rule for rule in rules if "namespaces" in (rule.get("resources") or [])]
    if namespace_rules != [{"apiGroups": [""], "resources": ["namespaces"], "resourceNames": ["kube-system", "borealis"], "verbs": ["get"]}]:
        fail("cluster controller namespace reads must stay limited to kube-system and borealis identity")
    if any(set(rule.get("resources") or []) & {"secrets", "configmaps", "pods/log", "services", "daemonsets", "replicasets", "instancemanagers", "mutatingadmissionpolicies", "mutatingadmissionpolicybindings", "*"} or (any(api_group == "longhorn.io" for api_group in rule.get("apiGroups", []) if isinstance(api_group, str)) and "nodes" in rule.get("resources", [])) for rule in rules):
        fail("cluster controller must not gain broad private configuration, owner or admission policy access")
    source_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-source-settings"]
    expected_source_rule = {"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["borealis-api-backend-runtime-env", "borealis-job-scheduler-runtime-env"], "verbs": ["get"]}
    if len(source_roles) != 1 or source_roles[0].get("metadata") != {"name": "borealis-cluster-source-settings", "namespace": "borealis"} or source_roles[0].get("rules") != [expected_source_rule]:
        fail("cluster source settings Role must permit only named runtime Secret get in borealis")
    source_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-source-settings"]
    if len(source_bindings) != 1:
        fail("cluster source settings requires one namespaced RoleBinding")
    binding = source_bindings[0]
    if binding.get("metadata") != {"name": "borealis-cluster-source-settings", "namespace": "borealis"} or binding.get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-source-settings"} or binding.get("subjects") != [{"kind": "ServiceAccount", "name": "borealis-cluster-controller", "namespace": "borealis"}]:
        fail("cluster source settings must bind only existing controller ServiceAccount")
    cluster_bindings = [item for item in objects if item.get("kind") == "ClusterRoleBinding"]
    controller_bindings = [item for item in cluster_bindings if (item.get("metadata") or {}).get("name") == "borealis-cluster-controller"]
    if len(cluster_bindings) != 2 or len(controller_bindings) != 1 or controller_bindings[0].get("metadata") != {"name": "borealis-cluster-controller"} or controller_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "borealis-cluster-controller"} or controller_bindings[0].get("subjects") != binding.get("subjects"):
        fail("controller must retain only its two fixed ClusterRoleBindings to the existing ServiceAccount")
    storage_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-storage-policy"]
    storage_settings = [
        "current-longhorn-version", "default-data-path", "create-default-disk-labeled-nodes",
        "storage-reserved-percentage-for-default-disk", "storage-minimal-available-percentage", "storage-over-provisioning-percentage",
        "default-replica-count", "replica-soft-anti-affinity", "replica-zone-soft-anti-affinity", "replica-disk-soft-anti-affinity",
        "allow-empty-node-selector-volume", "allow-empty-disk-selector-volume", "disable-scheduling-on-cordoned-node", "replica-auto-balance",
        "default-engine-image", "support-bundle-manager-image", "guaranteed-instance-manager-cpu",
    ]
    storage_rule = {"apiGroups": ["longhorn.io"], "resources": ["settings"], "resourceNames": storage_settings, "verbs": ["get"]}
    manager_rule = {"apiGroups": ["apps"], "resources": ["daemonsets"], "resourceNames": ["longhorn-manager", "longhorn-csi-plugin"], "verbs": ["get"]}
    ui_owner_rule = {"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]}
    instance_rule = {"apiGroups": ["longhorn.io"], "resources": ["instancemanagers", "nodes"], "verbs": ["get"]}
    if len(storage_roles) != 1 or storage_roles[0].get("metadata") != {"name": "borealis-cluster-storage-policy", "namespace": "longhorn-system"} or storage_roles[0].get("rules") != [storage_rule, manager_rule, ui_owner_rule, instance_rule]:
        fail("storage policy Role must allow only fixed Longhorn setting/manager/plugin GETs and namespaced ReplicaSet/InstanceManager/Node GETs")
    storage_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-storage-policy"]
    if len(storage_bindings) != 1 or storage_bindings[0].get("metadata") != {"name": "borealis-cluster-storage-policy", "namespace": "longhorn-system"} or storage_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-storage-policy"} or storage_bindings[0].get("subjects") != binding.get("subjects"):
        fail("storage policy RoleBinding must bind only controller ServiceAccount")
    instance_role_name = "borealis-cluster-instance-manager-policy"
    instance_policy_roles = [item for item in objects if item.get("kind") == "ClusterRole" and (item.get("metadata") or {}).get("name") == instance_role_name]
    instance_policy_rule = {"apiGroups": ["admissionregistration.k8s.io"], "resources": ["mutatingadmissionpolicies", "mutatingadmissionpolicybindings"], "resourceNames": ["borealis-longhorn-instance-manager-bounds"], "verbs": ["get"]}
    if len(instance_policy_roles) != 1 or instance_policy_roles[0].get("metadata") != {"name": instance_role_name} or instance_policy_roles[0].get("rules") != [instance_policy_rule]:
        fail("instance-manager protection requires only fixed-name policy/binding GET")
    instance_policy_bindings = [item for item in objects if item.get("kind") == "ClusterRoleBinding" and (item.get("metadata") or {}).get("name") == instance_role_name]
    if len(instance_policy_bindings) != 1 or instance_policy_bindings[0].get("metadata") != {"name": instance_role_name} or instance_policy_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": instance_role_name} or instance_policy_bindings[0].get("subjects") != binding.get("subjects"):
        fail("instance-manager policy reads must bind only existing controller ServiceAccount")
    upgrade_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-upgrade-settings"]
    upgrade_rule = {"apiGroups": [""], "resources": ["configmaps"], "resourceNames": ["default-controller-env"], "verbs": ["get"]}
    if len(upgrade_roles) != 1 or upgrade_roles[0].get("metadata") != {"name": "borealis-cluster-upgrade-settings", "namespace": "system-upgrade"} or upgrade_roles[0].get("rules") != [upgrade_rule, {"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]}]:
        fail("upgrade settings Role must allow only named default-controller-env ConfigMap GET and namespace ReplicaSet GET")
    upgrade_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-upgrade-settings"]
    if len(upgrade_bindings) != 1 or upgrade_bindings[0].get("metadata") != {"name": "borealis-cluster-upgrade-settings", "namespace": "system-upgrade"} or upgrade_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-upgrade-settings"} or upgrade_bindings[0].get("subjects") != binding.get("subjects"):
        fail("upgrade settings RoleBinding must bind only controller ServiceAccount")
    cnpg_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-cnpg-settings"]
    cnpg_rule = {"apiGroups": [""], "resources": ["configmaps", "secrets"], "resourceNames": ["cnpg-controller-manager-config"], "verbs": ["get"]}
    if len(cnpg_roles) != 1 or cnpg_roles[0].get("metadata") != {"name": "borealis-cluster-cnpg-settings", "namespace": "cnpg-system"} or cnpg_roles[0].get("rules") != [cnpg_rule, {"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]}]:
        fail("CNPG settings Role must allow only named controller configuration ConfigMap/Secret GETs and namespace ReplicaSet GET")
    cnpg_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-cnpg-settings"]
    if len(cnpg_bindings) != 1 or cnpg_bindings[0].get("metadata") != {"name": "borealis-cluster-cnpg-settings", "namespace": "cnpg-system"} or cnpg_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-cnpg-settings"} or cnpg_bindings[0].get("subjects") != binding.get("subjects"):
        fail("CNPG settings RoleBinding must bind only controller ServiceAccount")
    vip_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-kube-vip-source"]
    vip_rule = {"apiGroups": ["apps"], "resources": ["daemonsets"], "resourceNames": ["kube-vip-borealis-cluster"], "verbs": ["get"]}
    if len(vip_roles) != 1 or vip_roles[0].get("metadata") != {"name": "borealis-cluster-kube-vip-source", "namespace": "kube-system"} or vip_roles[0].get("rules") != [vip_rule]:
        fail("kube-vip source Role must allow only named kube-vip DaemonSet GET")
    vip_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-kube-vip-source"]
    if len(vip_bindings) != 1 or vip_bindings[0].get("metadata") != {"name": "borealis-cluster-kube-vip-source", "namespace": "kube-system"} or vip_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-kube-vip-source"} or vip_bindings[0].get("subjects") != binding.get("subjects"):
        fail("kube-vip source RoleBinding must bind only controller ServiceAccount")
    snapshot_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-snapshot-source"]
    if len(snapshot_roles) != 1 or snapshot_roles[0].get("metadata") != {"name": "borealis-cluster-snapshot-source", "namespace": "kube-system"} or snapshot_roles[0].get("rules") != [{"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]}]:
        fail("snapshot source Role must allow only namespace ReplicaSet GET")
    snapshot_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-snapshot-source"]
    if len(snapshot_bindings) != 1 or snapshot_bindings[0].get("metadata") != {"name": "borealis-cluster-snapshot-source", "namespace": "kube-system"} or snapshot_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-snapshot-source"} or snapshot_bindings[0].get("subjects") != binding.get("subjects"):
        fail("snapshot source RoleBinding must bind only controller ServiceAccount")
    cert_manager_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-cert-manager-source"]
    if len(cert_manager_roles) != 1 or cert_manager_roles[0].get("metadata") != {"name": "borealis-cluster-cert-manager-source", "namespace": "cert-manager"} or cert_manager_roles[0].get("rules") != [{"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]}]:
        fail("cert-manager source Role must allow only namespace ReplicaSet GET")
    cert_manager_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-cert-manager-source"]
    if len(cert_manager_bindings) != 1 or cert_manager_bindings[0].get("metadata") != {"name": "borealis-cluster-cert-manager-source", "namespace": "cert-manager"} or cert_manager_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-cert-manager-source"} or cert_manager_bindings[0].get("subjects") != binding.get("subjects"):
        fail("cert-manager source RoleBinding must bind only controller ServiceAccount")
    application_roles = [item for item in objects if item.get("kind") == "Role" and (item.get("metadata") or {}).get("name") == "borealis-cluster-application-health"]
    application_rules = [
        {"apiGroups": [""], "resources": ["services"], "resourceNames": ["api-backend"], "verbs": ["get"]},
        {"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]},
    ]
    if len(application_roles) != 1 or application_roles[0].get("metadata") != {"name": "borealis-cluster-application-health", "namespace": "borealis"} or application_roles[0].get("rules") != application_rules:
        fail("application health Role must allow only named api-backend Service GET and borealis ReplicaSet GET")
    application_bindings = [item for item in objects if item.get("kind") == "RoleBinding" and (item.get("metadata") or {}).get("name") == "borealis-cluster-application-health"]
    if len(application_bindings) != 1 or application_bindings[0].get("metadata") != {"name": "borealis-cluster-application-health", "namespace": "borealis"} or application_bindings[0].get("roleRef") != {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "borealis-cluster-application-health"} or application_bindings[0].get("subjects") != binding.get("subjects"):
        fail("application health RoleBinding must bind only controller ServiceAccount")
    if sum(item.get("kind") == "Role" for item in objects) != 8 or sum(item.get("kind") == "RoleBinding" for item in objects) != 8:
        fail("controller bootstrap must not gain additional namespaced permissions")
    storage_class_rules = [rule for rule in rules if "storageclasses" in (rule.get("resources") or [])]
    if storage_class_rules != [{"apiGroups": ["storage.k8s.io"], "resources": ["storageclasses"], "verbs": ["get"]}]:
        fail("controller StorageClass access must remain GET-only")
    source_services = [item for item in objects if item.get("kind") == "Service"]
    expected_source_service = {
        "type": "ClusterIP", "clusterIP": "None",
        "selector": {"app.kubernetes.io/name": "borealis-cluster-controller"},
        "ports": [{"name": "source", "port": 8090, "targetPort": "health", "protocol": "TCP"}],
    }
    if len(source_services) != 1 or source_services[0].get("spec") != expected_source_service or (source_services[0].get("metadata") or {}).get("name") != "borealis-cluster-source" or (source_services[0].get("metadata") or {}).get("namespace") != "borealis":
        fail("source broker discovery must remain fixed headless internal controller Service")
    lease_rule = next(
        (
            rule
            for rule in rules
            if set(rule.get("apiGroups") or []) == {"coordination.k8s.io"}
            and "leases" in (rule.get("resources") or [])
        ),
        {},
    )
    if set(lease_rule.get("resourceNames") or []) != {"borealis-cluster-vip"} or set(lease_rule.get("verbs") or []) != {"get"}:
        fail("cluster controller lease RBAC must stay read-only and limited to fixed Borealis Cluster Virtual IP lease")
    deployment_rule = next(
        (
            rule
            for rule in rules
            if set(rule.get("apiGroups") or []) == {"apps"}
            and "deployments" in (rule.get("resources") or [])
        ),
        {},
    )
    if not {"get", "list", "watch", "patch"}.issubset(set(deployment_rule.get("verbs") or [])):
        fail("cluster controller lacks node-workload Deployment reconciliation RBAC")
    storage_rule = next(
        (
            rule
            for rule in rules
            if set(rule.get("apiGroups") or []) == {""}
            and set(rule.get("resources") or []) == {"persistentvolumeclaims", "persistentvolumes"}
        ),
        {},
    )
    if set(storage_rule.get("verbs") or []) != {"get", "list", "watch"}:
        fail("cluster controller shared-storage core RBAC must stay read-only")
    longhorn_volume_rule = next(
        (
            rule
            for rule in rules
            if set(rule.get("apiGroups") or []) == {"longhorn.io"}
            and set(rule.get("resources") or []) == {"volumes"}
        ),
        {},
    )
    if set(longhorn_volume_rule.get("verbs") or []) != {"get", "list", "watch", "patch"}:
        fail("cluster controller Longhorn volume RBAC must allow bounded replica reconciliation only")
    longhorn_replica_rule = next(
        (
            rule
            for rule in rules
            if set(rule.get("apiGroups") or []) == {"longhorn.io"}
            and set(rule.get("resources") or []) == {"replicas"}
        ),
        {},
    )
    if set(longhorn_replica_rule.get("verbs") or []) != {"get", "list", "watch"}:
        fail("cluster controller Longhorn replica RBAC must stay read-only")


def validate_node_manager_service_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/node-manager.service"
    try:
        source = path.read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read node-manager systemd unit: {exc}")
    required = {
        "RuntimeDirectory=borealis": "managed runtime directory",
        "ConfigurationDirectory=borealis": "managed configuration directory",
        "ExecStop=/usr/local/sbin/borealis-node-manager shutdown-handoff": "shutdown-only VIP lease handoff",
        "ProtectSystem=strict": "strict filesystem protection",
        "ReadWritePaths=/opt/Borealis /run/borealis /etc/borealis /etc/rancher/k3s /var/lib/rancher/k3s/agent/images /etc/systemd/system/k3s.service.d": "fixed-operation Borealis, K3s image pre-import, and member-removal fence write paths",
        "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK": "Unix socket, K3s API, release-fetch, and host network-inspection contract",
    }
    for marker, description in required.items():
        if marker not in source:
            fail(f"node-manager systemd unit lost {description}")
    if "Requires=k3s.service" in source:
        fail("node-manager must survive controlled K3s restarts during cluster enrollment and upgrades")
    try:
        engine_source = (ROOT / "Engine.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read Engine node-manager installer: {exc}")
    if 'install -d -m 0750 -o root -g root "$(dirname -- "${BOREALIS_NODE_MANAGER_TOKEN_FILE}")"' not in engine_source:
        fail("Engine node-manager installer must correct configuration-directory ownership and mode")
    if 'install -d -m 0755 -o root -g root "${K3S_IMAGE_IMPORT_DIR}"' not in engine_source:
        fail("Engine node-manager installer must create its K3s image-import sandbox path")
    if 'install -d -m 0755 -o root -g root "${K3S_MEMBER_REMOVAL_DROPIN_DIR}"' not in engine_source:
        fail("Engine node-manager installer must create its member-removal drop-in sandbox path")
    if 'systemctl restart "${BOREALIS_NODE_MANAGER_SERVICE}"' not in engine_source:
        fail("Engine node-manager installer must restart service after replacing binary or unit")
    try:
        manager_source = (
            ROOT / "Data/Engine/Containers/api-backend/cmd/borealis-node-manager/main.go"
        ).read_text(encoding="utf-8")
        removal_source = (
            ROOT / "Data/Engine/Containers/api-backend/cmd/borealis-node-manager/member_removal.go"
        ).read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read node-manager source: {exc}")
    for marker in (
        "http://127.0.0.1:2381/metrics",
        '"borealis.io/etcd-leader="+value',
        "parseEtcdLeadership",
        "os.MkdirAll(k3sImageImportPath, 0o755)",
        '"borealis.io/engine-node=false"',
        '"borealis-cluster-vip"',
        'systemIsStopping([]byte(state))',
    ):
        if marker not in manager_source:
            fail(f"node-manager lost local etcd leadership report marker {marker!r}")
    if manager_source.count("ensureMemberFenceDropInDirectory()") < 3 or "ensureMemberFenceDropInDirectory()" not in removal_source:
        fail("node-manager must prepare its member-removal drop-in path during fencing, activation, and local installation")
    required_engine_cluster_markers = {
        "render_k3s_registries_config": "managed Spegel registry source configuration",
        "K3S_IMAGE_IMPORT_DIR": "K3s-supported image pre-import directory",
        "k3s_containerd_image_distribution_ready": "Spegel distribution-label verification",
        "pinned and Spegel-ready": "pinned distributed image completion contract",
        "prune_stale_k3s_borealis_image_archives": "bounded current-and-rollback image archive retention",
        "retained_previous": "one rollback predecessor image archive per managed service",
        "ensure_cluster_wireguard_routes": "shared full and scoped route DaemonSet reconciliation",
        "rollout status daemonset/borealis-wireguard-routes": "route DaemonSet readiness wait",
        'git -c "safe.directory=${SCRIPT_DIR}"': "command-scoped root Engine Git trust",
        "docker.io:": "Borealis local-image registry mirror",
        "registry.k8s.io:": "Kubernetes dependency registry mirror",
        "generic_k3s_workload_replicas": "zero-replica generic templates in cluster mode",
        "if ! cluster_mode_enabled; then": "cluster role-label ownership guard",
        "BOREALIS_SITE_WORKER_PROBE_CONTRACT=startup-budget-liveness-transient-drain-v2": "site-worker probe and transient-drain recycle trigger",
        "agent_redeploy_active_work_count": "Agent worker drain work-count gate",
        "agent_redeploy_wait_for_worker_registration": "Agent worker registration gate",
        "agent_redeploy_wait_for_pod_health": "bounded Agent candidate health retry",
        "agent_redeploy_scheduler_deployments": "cluster scheduler Deployment discovery",
        "agent_redeploy_pause_schedulers": "cluster scheduler assignment pause",
        "agent_redeploy_restore_schedulers": "exact cluster scheduler replica restoration",
        "kubernetes.io/service-name=borealis-postgres-rw": "CloudNativePG primary discovery for worker drain",
        "ensure_cluster_dependency_probe_guards": "cluster dependency probe-guard reconciliation",
        'cluster.postgresql.cnpg.io/borealis-postgres --type=merge': "CloudNativePG instance guard reconciliation",
    }
    for marker, description in required_engine_cluster_markers.items():
        if marker not in engine_source:
            fail(f"Engine cluster baseline lost {description}")
    if "k3s_ctr images import" in engine_source:
        fail("Engine must use K3s pre-import so Spegel receives distribution-source labels")
    controller_reconcile = engine_source.find("  ensure_cluster_controller_baseline")
    guard_reconcile = engine_source.find("  ensure_cluster_dependency_probe_guards", controller_reconcile)
    edge_reconcile = engine_source.find("  ensure_k3s_traefik_edge", controller_reconcile)
    if min(controller_reconcile, guard_reconcile, edge_reconcile) < 0 or not controller_reconcile < guard_reconcile < edge_reconcile:
        fail("full deploy must reconcile cluster dependency probe guards before edge workload")
    candidate_start = engine_source.find("agent_redeploy_render_candidate()")
    candidate_end = engine_source.find("agent_redeploy_scheduler_desired_image()", candidate_start)
    if min(candidate_start, candidate_end) < 0 or '"initialDelaySeconds": 130' not in engine_source[candidate_start:candidate_end]:
        fail("site-worker update candidate lost startup-budget liveness guard")
    try:
        route_manifest = (ROOT / "Data/Engine/K3s/cluster/wireguard-route-daemonset.yaml").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read WireGuard route DaemonSet: {exc}")
    required_route_markers = {
        'name: BOREALIS_WIREGUARD_INTERFACE, value: "borealis-wg"': "fixed WireGuard interface",
        "name: BOREALIS_CLUSTER_EDGE_VIP": "stable edge-VIP route gateway",
        "key: BOREALIS_WIREGUARD_PEER_NETWORK": "bounded Agent network route source",
        '["/usr/local/bin/borealis-wireguard-route-daemon", "startup"]': "initialization-only startup probe",
        '["/usr/local/bin/borealis-wireguard-route-daemon", "health"]': "route-aware readiness probe",
        '["/usr/local/bin/borealis-wireguard-route-daemon", "live"]': "local-process liveness probe",
        "initialDelaySeconds: 70": "startup-budget liveness guard",
    }
    for marker, description in required_route_markers.items():
        if marker not in route_manifest:
            fail(f"WireGuard route DaemonSet lost {description}")


def validate_longhorn_host_dependency_contract() -> None:
    try:
        engine_source = (ROOT / "Engine.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read Longhorn host dependency contract: {exc}")
    required = {
        "ensure_longhorn_nfs_package": "Longhorn RWX NFS prerequisite function",
        "apt_get_with_lock_wait install -y nfs-common": "Debian NFS client package with bounded package-lock wait",
        "DPkg::Lock::Timeout=300": "bounded Debian package-lock wait",
        "dnf install -y nfs-utils": "RHEL NFS client package",
        "pacman -Sy --noconfirm nfs-utils": "Arch NFS client package",
        "zypper --non-interactive install nfs-client": "SUSE NFS client package",
        'command_exists mount.nfs || die': "post-install NFS mount helper check",
        "ensure_longhorn_csi_probe_guard": "Longhorn CSI startup-budget liveness guard",
        "wait_for_longhorn_workload_creation": "Longhorn controller-created workload creation wait",
        'wait_for_longhorn_workload_creation "daemonset/longhorn-csi-plugin"': "Longhorn CSI DaemonSet creation gate",
        'borealis.io/liveness-startup-guard":"200"': "Longhorn CSI guard annotation",
        "ensure_longhorn_multipath_compatibility": "Longhorn multipath safety function",
        "classify_longhorn_multipath_maps": "Longhorn-owned map classifier",
        "for unit in multipathd.service multipathd.socket": "bounded multipath systemd unit set",
        'dm_uuid}" == mpath-*': "device-mapper multipath-only filter",
        'multipath -f "${map_name}"': "exact Longhorn-owned map cleanup",
        "Configure Longhorn device blacklist per official Longhorn multipath guidance": "genuine multipath fail-closed guidance",
    }
    for marker, description in required.items():
        if marker not in engine_source:
            fail(f"Engine Longhorn baseline lost {description}")
    dependency_function = engine_source.find("ensure_longhorn_node_dependencies()")
    multipath_call = engine_source.find("  ensure_longhorn_multipath_compatibility", dependency_function)
    iscsi_call = engine_source.find("  ensure_longhorn_iscsi_package", dependency_function)
    nfs_call = engine_source.find("  ensure_longhorn_nfs_package", dependency_function)
    module_call = engine_source.find("  ensure_longhorn_iscsi_kernel_module", dependency_function)
    if min(dependency_function, multipath_call, iscsi_call, nfs_call, module_call) < 0 or not multipath_call < iscsi_call < nfs_call < module_call:
        fail("Longhorn baseline must reconcile multipath safety before iSCSI/NFS and kernel/service checks")
    probe_function = engine_source.find("ensure_longhorn_csi_probe_guard()")
    creation_wait = engine_source.find('  wait_for_longhorn_workload_creation "daemonset/longhorn-csi-plugin"', probe_function)
    probe_patch = engine_source.find(" patch daemonset/longhorn-csi-plugin", probe_function)
    probe_end = engine_source.find("\n}", probe_function)
    if min(probe_function, creation_wait, probe_patch, probe_end) < 0 or not creation_wait < probe_patch < probe_end:
        fail("Longhorn CSI probe guard must wait for controller-created DaemonSet before patching")

    baseline_function = engine_source.find("ensure_longhorn_storage_baseline()")
    baseline_end = engine_source.find("\n}", baseline_function)
    initial_rollout = engine_source.find("  wait_for_longhorn_rollouts", baseline_function)
    guard = engine_source.find("  ensure_longhorn_csi_probe_guard", initial_rollout)
    final_rollout = engine_source.find("  wait_for_longhorn_rollouts", guard)
    if min(baseline_function, baseline_end, initial_rollout, guard, final_rollout) < 0 or not initial_rollout < guard < final_rollout < baseline_end:
        fail("fresh Longhorn reconcile must recheck dynamically created workloads after CSI guard")


def validate_pinned_dependency_adoption_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/apply-pinned-dependencies.sh"
    try:
        source = path.read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read pinned dependency installer: {exc}")
    if "longhorn)" not in source or '${kubectl_bin} apply -f "${target}"' not in source:
        fail("cluster bootstrap must preserve standalone Longhorn client-side ownership during adoption")
    for marker in (
        "apply_dependency_probe_guards",
        'borealis.io/liveness-startup-guard":"40"',
        'borealis.io/liveness-startup-guard":"200"',
        '"manager","livenessProbe":{"initialDelaySeconds":40}',
        '"longhorn-csi-plugin","livenessProbe":{"initialDelaySeconds":200}',
    ):
        if marker not in source:
            fail(f"pinned dependency installer lost probe guard marker {marker!r}")

    try:
        dependency_lock = (ROOT / "Data/Engine/K3s/cluster/dependencies.lock").read_text(encoding="utf-8")
        workflow = (ROOT / "Data/Engine/K3s/cluster/cluster-node-workflow.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read snapshot dependency contract: {exc}")
    for dependency in (
        "csi-volume-snapshot-class-crd|v8.5.0|",
        "csi-volume-snapshot-content-crd|v8.5.0|",
        "csi-volume-snapshot-crd|v8.5.0|",
    ):
        if dependency not in dependency_lock:
            fail(f"cluster dependency lock lost {dependency.rstrip('|')}")
    if "rollout restart deployment/cnpg-controller-manager" not in workflow:
        fail("cluster bootstrap must restart CNPG after installing snapshot CRDs")
    if 'k3s crictl inspecti "${api_image}"' not in workflow or "k3s ctr images list -q" in workflow:
        fail("cluster redeploy must resolve normalized image references through CRI")
    guard = (ROOT / "Data/Engine/K3s/cluster/conversion_writers.py").read_text(encoding="utf-8")
    if not (0 <= workflow.find("trap restore_cluster_services EXIT") < workflow.find("writer_guard drain")
            < workflow.find("pg_dump -Fc") < workflow.find("writer_guard switch")):
        fail("cluster conversion must arm recovery and drain before dump and routing switch")
    if not (0 <= guard.find("for name in WRITERS:") < guard.find('stop_workers(state["workers"])')
            and "wait_stopped(NAME +" in guard and 'wait_for(lambda: workers_ready(' in guard):
        fail("cluster conversion must drain writers, then Workers, and verify their restoration")
    if "get endpointslice" not in workflow or "get endpoints borealis-postgres-rw" in workflow:
        fail("cluster database migration must resolve ready PostgreSQL primary through EndpointSlice")
    if 'pg_restore --clean --if-exists --no-owner -h 127.0.0.1' not in workflow:
        fail("cluster database restore must use password-authenticated CloudNativePG loopback connection")
    if 'psql -h 127.0.0.1 -At -U "${postgres_user}"' not in workflow:
        fail("cluster database validation must use password-authenticated CloudNativePG loopback connection")
    try:
        postgres_objects = [
            item
            for item in yaml.safe_load_all((ROOT / "Data/Engine/K3s/cluster/postgres.yaml").read_text(encoding="utf-8"))
            if item
        ]
    except (OSError, yaml.YAMLError) as exc:
        fail(f"cannot read CloudNativePG probe guard: {exc}")
    postgres_manifest = next((item for item in postgres_objects if item.get("kind") == "Cluster"), {})
    postgres_spec = postgres_manifest.get("spec") or {}
    postgres_delay = (((postgres_spec.get("probes") or {}).get("liveness") or {}).get("initialDelaySeconds"))
    if postgres_delay != 330 or postgres_delay <= int(postgres_spec.get("startDelay") or 0):
        fail("CloudNativePG liveness delay must exceed PostgreSQL startup budget")
    managed_roles = ((postgres_spec.get("managed") or {}).get("roles") or [])
    borealis_role = next((role for role in managed_roles if role.get("name") == "borealis"), {})
    if (
        borealis_role.get("ensure") != "present"
        or borealis_role.get("login") is not True
        or borealis_role.get("inherit") is not True
        or borealis_role.get("inRoles") != ["pg_read_all_stats"]
        or any(borealis_role.get(attribute) is True for attribute in ("superuser", "createrole", "createdb", "replication", "bypassrls"))
    ):
        fail("CloudNativePG application role must retain narrow replication-statistics visibility")
    for marker in (
        "borealis-wireguard-server-keys",
        '--from-file=server_private.key="${wireguard_private_key}"',
        '--from-file=server_public.key="${wireguard_public_key}"',
    ):
        if marker not in workflow:
            fail(f"cluster bootstrap lost shared WireGuard key migration marker {marker!r}")
    for marker in (
        "automountServiceAccountToken: false",
        "securityContext: {seccompProfile: {type: RuntimeDefault}}",
        "readOnlyRootFilesystem: true",
        'capabilities: {add: ["CHOWN", "DAC_OVERRIDE", "FOWNER"], drop: ["ALL"]}',
        'if [ ! -f "\\${target}" ] || ! cmp -s "\\${source}" "\\${target}"',
        'cmp "\\${source}" "\\${target}"',
        "pod/borealis-agent-artifact-seed --timeout=25m",
    ):
        if marker not in workflow:
            fail(f"cluster Agent artifact seed lost security marker {marker!r}")


def validate_snapshot_controller_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/snapshot-controller.yaml"
    try:
        objects = [item for item in yaml.safe_load_all(path.read_text(encoding="utf-8")) if item]
    except (OSError, yaml.YAMLError) as exc:
        fail(f"cannot parse snapshot controller manifest: {exc}")
    deployments = [
        item
        for item in objects
        if item.get("kind") == "Deployment"
        and (item.get("metadata") or {}).get("name") == "snapshot-controller"
    ]
    if len(deployments) != 1:
        fail("snapshot controller manifest must contain one Deployment")
    deployment = deployments[0]
    if (deployment.get("spec") or {}).get("replicas") != 2:
        fail("snapshot controller must retain two leader-elected replicas")
    pod = (((deployment.get("spec") or {}).get("template") or {}).get("spec") or {})
    containers = pod.get("containers") or []
    if len(containers) != 1:
        fail("snapshot controller must contain one container")
    container = containers[0]
    if container.get("image") != "registry.k8s.io/sig-storage/snapshot-controller@sha256:74ca61ab13e978f03cf0f336a607281d15f04cda0a38a881306365473b28a3d8":
        fail("snapshot controller image must retain v8.5.0 manifest-list digest")
    if not container.get("startupProbe") or not container.get("readinessProbe") or not container.get("livenessProbe"):
        fail("snapshot controller must retain separate startup, readiness, and liveness probes")
    validate_startup_liveness_guard(container, "snapshot-controller/snapshot-controller")
    security = container.get("securityContext") or {}
    expected_security = {
        "allowPrivilegeEscalation": False,
        "readOnlyRootFilesystem": True,
        "runAsNonRoot": True,
        "runAsUser": 65532,
        "runAsGroup": 65532,
    }
    for field, expected in expected_security.items():
        if security.get(field) != expected:
            fail(f"snapshot controller securityContext {field} must be {expected!r}")
    if set(((security.get("capabilities") or {}).get("drop") or [])) != {"ALL"}:
        fail("snapshot controller must drop ALL capabilities")
    resources = container.get("resources") or {}
    if not resources.get("requests") or not resources.get("limits"):
        fail("snapshot controller must declare resource requests and limits")
    if not pod.get("topologySpreadConstraints"):
        fail("snapshot controller must retain topology spread constraints")
    pdbs = [item for item in objects if item.get("kind") == "PodDisruptionBudget"]
    if len(pdbs) != 1 or ((pdbs[0].get("spec") or {}).get("minAvailable")) != 1:
        fail("snapshot controller must retain minAvailable=1 disruption budget")
    for item in objects:
        labels = (item.get("metadata") or {}).get("labels") or {}
        if labels.get("app.kubernetes.io/part-of") != "borealis":
            fail(f"snapshot controller {item.get('kind')} lost Borealis ownership label")
        if item.get("kind") in {"ClusterRole", "Role"}:
            for rule in item.get("rules") or []:
                if "*" in (rule.get("resources") or []) or "*" in (rule.get("verbs") or []):
                    fail("snapshot controller RBAC contains wildcard")


def validate_kube_vip_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/kube-vip.yaml.in"
    try:
        objects = [item for item in yaml.safe_load_all(path.read_text(encoding="utf-8")) if item]
        workflow = (ROOT / "Data/Engine/K3s/cluster/cluster-node-workflow.sh").read_text(encoding="utf-8")
    except (OSError, yaml.YAMLError) as exc:
        fail(f"cannot read kube-vip contract: {exc}")
    daemonsets = {
        (item.get("metadata") or {}).get("name"): item
        for item in objects
        if item.get("kind") == "DaemonSet"
    }
    expected = {
        "kube-vip-borealis-cluster": {
            "address": "${BOREALIS_CLUSTER_VIP}",
            "port": "6443",
            "prometheus_server": ":2112",
            "probe_port": 2112,
            "readiness_host": "${BOREALIS_CLUSTER_VIP}",
            "readiness_port": 6443,
            "node_selector": {
                "borealis.io/engine-node": "true",
                "borealis.io/control-plane-eligible": "true",
                "borealis.io/edge-eligible": "true",
            },
        },
    }
    if set(daemonsets) != set(expected):
        fail("kube-vip manifest must contain one Cluster Virtual IP DaemonSet")
    for name, contract in expected.items():
        daemonset = daemonsets[name]
        spec = daemonset.get("spec") or {}
        if spec.get("minReadySeconds") != 5:
            fail(f"{name} must retain five-second minimum readiness")
        pod = (((spec.get("template") or {}).get("spec")) or {})
        if pod.get("nodeSelector") != contract["node_selector"]:
            fail(f"{name} must use explicit VIP eligibility node selector")
        if pod.get("serviceAccountName") != "kube-vip-borealis" or pod.get("automountServiceAccountToken") is not True:
            fail(f"{name} must use dedicated kube-vip ServiceAccount")
        containers = pod.get("containers") or []
        if len(containers) != 1:
            fail(f"{name} must contain one kube-vip container")
        container = containers[0]
        env = {entry.get("name"): entry.get("value") for entry in container.get("env") or []}
        if (pod.get("hostNetwork") is not True or env.get("KUBERNETES_SERVICE_HOST") != "127.0.0.1"
                or env.get("KUBERNETES_SERVICE_PORT") != "6443"):
            fail(f"{name} must renew the existing lease through its local K3s API")
        if "vip_address" in env:
            fail(f"{name} uses deprecated vip_address instead of kube-vip v1.1 address")
        if "health_check_port" in env:
            fail(f"{name} must not enable kube-vip health server because it blocks process exit after leadership loss")
        for key in ("address", "port", "prometheus_server"):
            value = contract[key]
            if env.get(key) != value:
                fail(f"{name} {key} must be {value!r}")
        for key, value in {"vip_subnet": "32", "cp_namespace": "kube-system", "vip_leaderelection": "true"}.items():
            if env.get(key) != value:
                fail(f"{name} {key} must be {value!r}")
        node_name = next((entry for entry in container.get("env") or [] if entry.get("name") == "vip_nodename"), {})
        if (((node_name.get("valueFrom") or {}).get("fieldRef") or {}).get("fieldPath")) != "spec.nodeName":
            fail(f"{name} must identify lease holder from spec.nodeName")
        if not container.get("startupProbe") or not container.get("readinessProbe") or not container.get("livenessProbe"):
            fail(f"{name} must retain separate startup, readiness, and liveness probes")
        validate_startup_liveness_guard(container, f"{name}/kube-vip")
        startup_socket = (container.get("startupProbe") or {}).get("tcpSocket") or {}
        liveness_socket = (container.get("livenessProbe") or {}).get("tcpSocket") or {}
        readiness_socket = (container.get("readinessProbe") or {}).get("tcpSocket") or {}
        if startup_socket.get("port") != contract["probe_port"] or liveness_socket.get("port") != contract["probe_port"]:
            fail(f"{name} startup/liveness must use local metrics listener")
        if readiness_socket.get("host") != contract["readiness_host"] or readiness_socket.get("port") != contract["readiness_port"]:
            fail(f"{name} readiness must verify advertised VIP service")
        resources = container.get("resources") or {}
        if not resources.get("requests") or not resources.get("limits"):
            fail(f"{name} must declare resource requests and limits")
    pdb_names = {
        (item.get("metadata") or {}).get("name")
        for item in objects
        if item.get("kind") == "PodDisruptionBudget" and ((item.get("spec") or {}).get("minAvailable")) == 1
    }
    if pdb_names != set(expected):
        fail("Cluster Virtual IP workload must retain minAvailable=1 disruption budget")
    for marker in (
        "rollout status daemonset/kube-vip-borealis-cluster",
        "get lease/borealis-cluster-vip",
        "Cluster Virtual IP %s not advertised",
        'get --raw=/readyz',
    ):
        if marker not in workflow:
            fail(f"cluster workflow lost kube-vip verification marker {marker!r}")


def validate_cluster_workload_handoff_contract() -> None:
    path = ROOT / "Data/Engine/K3s/cluster/reconcile-node-workloads.py"
    try:
        source = path.read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read cluster workload reconciler: {exc}")
    required = {
        "stopped[base] = original": "standalone host-port handoff tracking",
        'guard.scale("deployment/" + base, original, 0)': "standalone host-port withdrawal",
        "for base, original in reversed(stopped.items())": "failed initialization restoration",
        'kubectl("-n", NAMESPACE, "scale", f"deployment/{candidate_name}", "--replicas=0")': "candidate host-port withdrawal before promotion",
        "existing_selector = promotion_selector(base, node, candidate, active)": "first member candidate promotion without prior active workload",
        "if active:": "immutable existing Deployment selector preservation",
        "if revision != expected_revision:": "immutable candidate revision promotion gate",
        'spec["replicas"] = 0 if base in HOST_PORT_DEPLOYMENTS and candidate else 1': "stopped host-port update candidates",
        'if base == "traefik-edge"': "bounded Traefik host-port candidate handoff",
        'kubectl("-n", NAMESPACE, "scale", f"deployment/{candidate_name}", "--replicas=1")': "Traefik candidate activation during handoff",
        'elif base == "wireguard-tunnel"': "standby WireGuard candidate contract",
        'annotations.pop("deployment.kubernetes.io/revision", None)': "idempotent candidate metadata ownership",
        "PROBE_GUARD_DELAYS": "per-node candidate startup-budget probe guards",
        "enforce_startup_liveness_guard(base, template_annotations, containers)": "candidate probe guard enforcement",
        'set_container_environment(containers[0], "BOREALIS_CLUSTER_EDGE_VIP", cluster_vip)': "Cluster Virtual IP ownership environment",
        "WIREGUARD_KEYS_SECRET": "shared WireGuard server identity Secret",
        '"mountPath": "/opt/Borealis/Engine/Services/wireguard-tunnel/secrets"': "shared WireGuard key mount",
        'set_container_environment(containers[0], "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "false" if candidate else "true")': "candidate scheduler leadership fence",
        'set_container_environment(containers[0], "BOREALIS_SCHEDULER_LEADERSHIP_ELIGIBLE", "true")': "promoted scheduler leadership restore",
        'set_container_environment(containers[0], "BOREALIS_CLUSTER_CONTROLLER_ELIGIBLE", "false" if candidate else "true")': "candidate cluster-controller lease fence",
        'set_container_environment(containers[0], "BOREALIS_CLUSTER_ACTION_IMAGE", image)': "controller action Job image pin",
        'set_container_environment(containers[0], "BOREALIS_API_BACKGROUND_LOOPS", "0" if candidate else "1")': "candidate API background-loop fence",
        'template["metadata"]["labels"]["borealis.io/aegis-peer"] = "true"': "promoted Aegis peer registration",
    }
    for marker, description in required.items():
        if marker not in source:
            fail(f"cluster workload reconciler lost {description}")


def validate_wireguard_control_bootstrap_contract() -> None:
    path = (
        ROOT
        / "Data/Engine/Containers/api-backend/internal/wireguardcontrol/server.go"
    )
    try:
        source = path.read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read WireGuard control bootstrap: {exc}")
    required = {
        "reconcileRuntime(ctx, cfg, true)": "owner bootstrap before control readiness",
        "generateServerKeyPair()": "fresh-host server identity generation",
        '[]string{"wg-quick", "up", configPath}': "base interface activation",
        '[]string{"ip", "route", "replace", configuredPeerNetwork(cfg)': "peer route activation",
        "ensureRuntimeFirewall(ctx, cfg)": "listener firewall bootstrap",
        "withdrawalRequested(cfg)": "preStop reactivation fence",
        'logMessage(cfg, "WireGuard runtime bootstrap failed: "+err.Error())': "durable bootstrap failure diagnostics",
    }
    for marker, description in required.items():
        if marker not in source:
            fail(f"WireGuard control service lost {description}")
    for marker, description in {
        'isPathUnder(path, filepath.Dir(path), ".key")': "projected Secret path containment",
        "info, err := os.Stat(path)": "projected Secret regular-file resolution",
        "os.MkdirAll(path, 0o770)": "shared control directory creation",
    }.items():
        if marker not in source:
            fail(f"WireGuard control service lost {description}")
    try:
        api_source = (
            ROOT
            / "Data/Engine/Containers/api-backend/cmd/api-backend/vpn_tunnel.go"
        ).read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read API WireGuard runtime manager: {exc}")
    if api_source.count("os.Chmod(w.configRoot, 0o770)") != 1:
        fail("API WireGuard runtime must preserve group-write access on config directory")
    if "os.Chmod(filepath.Dir(w.privateKeyPath), 0o770)" not in api_source:
        fail("API WireGuard runtime must preserve group-write access on key directory")
    for retired in (
        "os.Chmod(w.configRoot, 0o750)",
        "os.Chmod(filepath.Dir(w.privateKeyPath), 0o750)",
    ):
        if retired in api_source:
            fail(f"API WireGuard runtime restored incompatible permission {retired!r}")
    try:
        engine_source = (ROOT / "Engine.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read WireGuard runtime permission contract: {exc}")
    permission_markers = {
        'chmod 0770 "${RUNTIME_ROOT}/Services/wireguard-tunnel/secrets"': "control-group key creation",
        'chmod 0770 "${RUNTIME_ROOT}/Services/wireguard-tunnel/config"': "control-group config creation",
        '-type f -exec chmod 0640 {} +': "group-readable file boundary",
        '"runtime_permissions=dirs-0770-files-0640"': "permission contract manifest hash",
        '== "ProgressDeadlineExceeded"': "failed rollout detection",
        'rollout restart "deployment/wireguard-tunnel"': "failed rollout reset",
    }
    for marker, description in permission_markers.items():
        if marker not in engine_source:
            fail(f"WireGuard runtime permissions lost {description}")


def validate_api_release_identity_contract() -> None:
    try:
        engine_source = (ROOT / "Engine.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read Engine API manifest renderer: {exc}")
    for marker in (
        '"release_version=${release_version}"',
        '"source_sha=${source_sha}"',
        '"probe_conformance=${probe_conformance}"',
        '"k3s_version=${k3s_version}"',
        '- name: BOREALIS_K3S_PROBE_CONFORMANCE\n              value: "${probe_conformance}"',
        '- name: BOREALIS_K3S_VERSION\n              value: "${k3s_version}"',
        "- name: BOREALIS_ENGINE_NODE_NAME\n              valueFrom:\n                fieldRef:\n                  fieldPath: spec.nodeName",
        "- name: BOREALIS_ENGINE_MANAGEMENT_IP\n              valueFrom:\n                fieldRef:\n                  fieldPath: status.hostIP",
    ):
        if marker not in engine_source:
            fail("API manifest must include immutable release and Kubernetes-derived node identity")


def validate_k3s_peer_allowlist_contract() -> None:
    try:
        engine_source = (ROOT / "Engine.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read Engine K3s peer allowlist contract: {exc}")
    required = {
        'elif [[ -r "${RUNTIME_ENV}" ]]': "existing readable runtime allowlist fallback",
        'BOREALIS_K3S_PEER_CIDRS=${K3S_PEER_CIDRS}': "runtime Secret persistence",
        'K3S_PEER_CIDRS="$(awk -F= \'$1 == "BOREALIS_K3S_PEER_CIDRS"': "cluster node runtime hydration",
        'Cluster runtime environment is missing BOREALIS_K3S_PEER_CIDRS.': "fail-closed cluster node redeploy",
        'networks.append(str(network))': "canonical private CIDR normalization",
        'cluster_prepare_node()': "fixed blank-node preparation entrypoint",
        '  touch "${BUILD_LOG}"\n  ensure_cluster_node_host_dependencies': "dependency bootstrap before Python-backed CIDR validation",
        '  ensure_cluster_node_host_dependencies\n  write_k3s_borealis_config >/dev/null || true\n  write_k3s_registries_config >/dev/null || true\n  ensure_k3s_api_firewall\n  printf \'Cluster node host preparation complete.': "blank-node dependencies, Spegel, and firewall preparation",
        'Engine.sh --cluster-prepare-node': "documented fixed node preparation command",
    }
    for marker, description in required.items():
        if marker not in engine_source:
            fail(f"Engine K3s peer allowlist lost {description}")


def validate_cluster_enable_vip_recovery_contract() -> None:
    try:
        workflow = (ROOT / "Data/Engine/K3s/cluster/cluster-node-workflow.sh").read_text(encoding="utf-8")
    except OSError as exc:
        fail(f"cannot read cluster node workflow: {exc}")
    restart = "k3s kubectl -n kube-system rollout restart daemonset/kube-vip-borealis-cluster"
    rollout = "k3s kubectl -n kube-system rollout status daemonset/kube-vip-borealis-cluster --timeout=3m"
    address = 'grep -Fxq "${cluster_vip}"'
    if restart not in workflow or workflow.find(restart) > workflow.find(rollout) or workflow.find(rollout) > workflow.find(address):
        fail("cluster enable must restart kube-vip after K3s datastore conversion before address verification")
    if "cluster not in management.network" not in workflow:
        fail("cluster enable must reject Cluster Virtual IP outside current management subnet")


def fail(message: str) -> None:
    print(f"K3S POLICY FAIL: {message}", file=sys.stderr)
    raise SystemExit(1)


def render(destination: Path) -> None:
    proc = subprocess.run(
        [str(ROOT / "Tests/render-k3s-manifests.sh"), str(destination)],
        cwd=ROOT,
        check=False,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    if proc.returncode:
        fail(proc.stderr.strip() or "production manifest render failed")


def documents(manifest_root: Path) -> list[tuple[Path, dict]]:
    result: list[tuple[Path, dict]] = []
    for path in sorted(manifest_root.glob("*.yaml")):
        try:
            result.extend((path, item) for item in yaml.safe_load_all(path.read_text(encoding="utf-8")) if item)
        except (OSError, yaml.YAMLError) as exc:
            fail(f"cannot parse {path.name}: {exc}")
    if not result:
        fail("render produced no Kubernetes objects")
    return result


def pod_spec(obj: dict) -> dict | None:
    kind = obj.get("kind")
    if kind in {"Deployment", "StatefulSet", "DaemonSet", "Job"}:
        return obj.get("spec", {}).get("template", {}).get("spec")
    if kind == "Pod":
        return obj.get("spec")
    return None


def validate_labels(obj: dict, source: Path) -> None:
    metadata = obj.get("metadata") or {}
    name = metadata.get("name", "<unnamed>")
    if obj.get("kind") != "StorageClass" and metadata.get("namespace") != NAMESPACE:
        fail(f"{source.name}:{obj.get('kind')}/{name} namespace is not {NAMESPACE}")
    labels = metadata.get("labels") or {}
    if labels.get("app.kubernetes.io/part-of") != "borealis":
        fail(f"{obj.get('kind')}/{name} lacks Borealis ownership label")


def validate_service(obj: dict) -> None:
    name = obj["metadata"]["name"]
    spec = obj.get("spec") or {}
    if name == "postgres-db-headless":
        if spec.get("clusterIP") != "None":
            fail("postgres-db-headless must remain explicit headless Service")
    elif spec.get("type", "ClusterIP") != "ClusterIP":
        fail(f"Service/{name} gained non-ClusterIP exposure")
    selector = spec.get("selector") or {}
    if selector.get("app.kubernetes.io/name") != name and name != "postgres-db-headless":
        fail(f"Service/{name} selector does not match workload name")
    for port in spec.get("ports") or []:
        if not port.get("targetPort"):
            fail(f"Service/{name} port lacks targetPort")


def validate_operator_role(obj: dict) -> None:
    allowed_resources = {"pods", "services", "deployments", "replicasets", "statefulsets"}
    allowed_verbs = {"get", "list", "create", "delete", "patch"}
    for rule in obj.get("rules") or []:
        resources = set(rule.get("resources") or [])
        verbs = set(rule.get("verbs") or [])
        if "*" in resources or "*" in verbs:
            fail("borealis-operator RBAC contains wildcard")
        if resources - allowed_resources:
            fail(f"borealis-operator RBAC gained resources: {sorted(resources - allowed_resources)}")
        if verbs - allowed_verbs:
            fail(f"borealis-operator RBAC gained verbs: {sorted(verbs - allowed_verbs)}")
        if resources & {"secrets", "nodes", "serviceaccounts", "roles", "rolebindings"}:
            fail(f"borealis-operator RBAC crosses credential/cluster boundary: {sorted(resources)}")


def host_path_allowed(workload: str, host_path: str) -> bool:
    if host_path in {"/etc/localtime", "/usr/share/zoneinfo"}:
        return True
    if workload == "wireguard-tunnel" and host_path == "/dev/net/tun":
        return True
    marker = "/Engine/"
    if marker not in host_path:
        return False
    suffix = host_path.split(marker, 1)[1]
    prefixes = {
        "api-backend": (
            "Services/api-backend/cache",
            "Services/api-backend/config",
            "Services/api-backend/logs",
            "Services/api-backend/secrets",
            "Services/traefik-edge/config",
            "Services/traefik-edge/env",
            "Services/traefik-edge/logs",
            "Services/traefik-edge/state",
            "Services/wireguard-tunnel/config",
            "Services/wireguard-tunnel/run",
            "Services/wireguard-tunnel/logs",
            "Services/wireguard-tunnel/secrets",
        ),
        "job-scheduler": (
            "Deploy",
            "Services/api-backend/cache",
            "Services/api-backend/config",
            "Services/api-backend/logs",
            "Services/api-backend/secrets",
            "Services/wireguard-tunnel/run",
            "Services/traefik-edge/config/dynamic",
        ),
        "traefik-edge": ("Services/traefik-edge",),
        "wireguard-tunnel": ("Services/wireguard-tunnel",),
        "webui-frontend": ("Services/webui-frontend/data/web-interface/",),
    }
    return any(
        suffix == prefix.rstrip("/") or suffix.startswith(prefix.rstrip("/") + "/")
        for prefix in prefixes.get(workload, ())
    )


def validate_workload(obj: dict, source: Path) -> None:
    name = obj["metadata"]["name"]
    spec = pod_spec(obj)
    if spec is None:
        return
    if name == "api-backend":
        validate_cluster_scratch(spec, spec["containers"][0])
    operator = name == "borealis-operator"
    expected_automount = True if operator else False
    if spec.get("automountServiceAccountToken") is not expected_automount:
        fail(f"{name} automountServiceAccountToken must be {str(expected_automount).lower()}")
    if operator and spec.get("serviceAccountName") != "borealis-operator":
        fail("borealis-operator lost dedicated ServiceAccount")
    if not operator and spec.get("serviceAccountName"):
        fail(f"{name} unexpectedly selects ServiceAccount {spec['serviceAccountName']}")
    if bool(spec.get("hostNetwork", False)) != (name in HOST_NETWORK_ALLOWLIST):
        fail(f"{name} hostNetwork differs from edge allowlist")
    pod_security = spec.get("securityContext") or {}
    if (pod_security.get("seccompProfile") or {}).get("type") != "RuntimeDefault":
        fail(f"{name} lacks RuntimeDefault seccomp")

    containers = (spec.get("initContainers") or []) + (spec.get("containers") or [])
    if not containers:
        fail(f"{name} has no containers")
    for container in containers:
        container_name = container.get("name", "<unnamed>")
        security = container.get("securityContext") or {}
        if security.get("privileged") is True:
            fail(f"{name}/{container_name} is privileged")
        if security.get("allowPrivilegeEscalation") is not False:
            fail(f"{name}/{container_name} allows privilege escalation")
        if security.get("readOnlyRootFilesystem") is not True:
            fail(f"{name}/{container_name} root filesystem is writable")
        capabilities = security.get("capabilities") or {}
        if set(capabilities.get("drop") or []) != {"ALL"}:
            fail(f"{name}/{container_name} does not drop ALL capabilities")
        additions = set(capabilities.get("add") or [])
        expected = CAPABILITY_ALLOWLIST.get((name, container_name), set())
        if additions != expected:
            fail(f"{name}/{container_name} capability additions {sorted(additions)} != {sorted(expected)}")

    for container in spec.get("containers") or []:
        if not (container.get("resources") or {}).get("limits"):
            fail(f"{name}/{container.get('name')} lacks resource limits")
        if obj.get("kind") != "Job" and (not container.get("livenessProbe") or not container.get("readinessProbe")):
            fail(f"{name}/{container.get('name')} lacks documented probes")
        validate_startup_liveness_guard(container, f"{name}/{container.get('name')}")
        container_name = container.get("name", "<unnamed>")
        validate_transient_drain_hook(
            container,
            f"{name}/{container_name}",
            (name, container_name) in TRANSIENT_DRAIN_WORKLOADS,
        )

    for volume in spec.get("volumes") or []:
        host_path = (volume.get("hostPath") or {}).get("path")
        if not host_path:
            continue
        if "docker.sock" in host_path or "k3s.yaml" in host_path or "kubeconfig" in host_path.lower():
            fail(f"{name} mounts prohibited Kubernetes/Docker credential path {host_path}")
        if not host_path_allowed(name, host_path):
            fail(f"{name} hostPath outside allowlist: {host_path}")

    if name == "webui-frontend" and source.name == "webui-dev.yaml":
        host_names = {volume["name"] for volume in spec.get("volumes") or [] if volume.get("hostPath")}
        for container in spec.get("containers") or []:
            mounts = {mount["name"]: mount for mount in container.get("volumeMounts") or []}
            for host_name in host_names - {"host-localtime", "host-zoneinfo"}:
                if not mounts.get(host_name, {}).get("readOnly"):
                    fail(f"webui dev hostPath {host_name} must remain read-only")


def validate_postgres(objects: list[tuple[Path, dict]]) -> None:
    statefulsets = [obj for _, obj in objects if obj.get("kind") == "StatefulSet" and obj.get("metadata", {}).get("name") == "postgres-db"]
    if len(statefulsets) != 1:
        fail("expected one postgres-db StatefulSet")
    claims = statefulsets[0].get("spec", {}).get("volumeClaimTemplates") or []
    if len(claims) != 1:
        fail("postgres-db must retain one PVC template")
    if claims[0].get("spec", {}).get("storageClassName") != "borealis-longhorn":
        fail("postgres-db PVC lost Borealis Longhorn StorageClass")


def validate_scheduler_credential_key(objects: list[tuple[Path, dict]]) -> None:
    key = "BOREALIS_OPERATOR_SECRET"
    secrets = {obj["metadata"]["name"]: obj.get("data", {}) for _, obj in objects if obj.get("kind") == "Secret"}
    expected = secrets.get("borealis-operator-auth", {}).get(key)
    worker = secrets.get("borealis-site-worker-runtime-env")
    if not expected or worker is None or key in worker:
        fail("scheduler credential proof key must exist on the operator and stay out of the Site Worker runtime Secret")
    for _, obj in objects:
        name = obj["metadata"]["name"]
        if obj.get("kind") != "Deployment" or name not in {"job-scheduler", "api-backend"}:
            continue
        container = next((item for item in pod_spec(obj)["containers"] if item["name"] == name), {})
        sources = [item.get("secretRef", {}).get("name") for item in container.get("envFrom", [])]
        if not any(secrets.get(source, {}).get(key) == expected for source in sources):
            fail(f"{name} must receive the Engine key for scheduler credential lookups")


def validate_cluster_schema_job(objects: list[tuple[Path, dict]]) -> None:
    jobs = [
        obj
        for source, obj in objects
        if source.name == "cluster-schema.yaml" and obj.get("kind") == "Job"
    ]
    if len(jobs) != 1:
        fail("expected one rendered rolling cluster schema Job")
    pod = jobs[0].get("spec", {}).get("template", {}).get("spec", {})
    if pod.get("nodeName") != "engine-1":
        fail("rolling cluster schema Job must stay pinned to selected update node")
    containers = pod.get("containers") or []
    command = containers[0].get("command") if containers else []
    command_text = "\n".join(str(item) for item in command or [])
    if "run_cluster_schema_phase" not in command_text or "/bin/sh" in command_text or "/bin/bash" in command_text:
        fail("rolling cluster schema Job must invoke fixed Python schema contract without shell")
    environment = {item.get("name"): item.get("value") for item in (containers[0].get("env") or [])}
    if environment.get("BOREALIS_CLUSTER_SCHEMA_PHASE") != "expand" or environment.get("BOREALIS_CLUSTER_TARGET_REVISION") != "0123456789abcdef0123456789abcdef01234567":
        fail("rolling cluster schema Job lost immutable phase/revision inputs")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--manifests", type=Path)
    args = parser.parse_args()
    if args.manifests:
        manifest_root = args.manifests
        objects = documents(manifest_root)
    else:
        with tempfile.TemporaryDirectory(prefix="borealis-k3s-policy-") as temp:
            manifest_root = Path(temp)
            render(manifest_root)
            objects = documents(manifest_root)
            validate(objects)
            return 0
    validate(objects)
    return 0


def validate(objects: list[tuple[Path, dict]]) -> None:
    validate_probe_conformance_contract()
    validate_cluster_controller_contract()
    validate_worker_identity_review()
    validate_node_manager_service_contract()
    validate_longhorn_host_dependency_contract()
    validate_pinned_dependency_adoption_contract()
    validate_snapshot_controller_contract()
    validate_kube_vip_contract()
    validate_cluster_workload_handoff_contract()
    validate_wireguard_control_bootstrap_contract()
    validate_api_release_identity_contract()
    validate_k3s_peer_allowlist_contract()
    validate_cluster_enable_vip_recovery_contract()
    seen_workloads: set[tuple[str, str]] = set()
    for source, obj in objects:
        validate_labels(obj, source)
        kind = obj.get("kind")
        if kind == "Service":
            validate_service(obj)
        elif kind == "Role":
            validate_operator_role(obj)
        if pod_spec(obj) is not None:
            validate_workload(obj, source)
            seen_workloads.add((source.name, obj["metadata"]["name"]))
    required = {
        ("api-backend.yaml", "api-backend"),
        ("borealis-operator.yaml", "borealis-operator"),
        ("cluster-schema.yaml", "borealis-schema-expand-0123456789ab"),
        ("job-scheduler.yaml", "job-scheduler"),
        ("postgres-db.yaml", "postgres-db"),
        ("postgres-schema.yaml", "postgres-db-schema-initializer"),
        ("remote-desktop-guacd.yaml", "remote-desktop-guacd"),
        ("traefik-edge.yaml", "traefik-edge"),
        ("webui-dev.yaml", "webui-frontend"),
        ("webui-prod.yaml", "webui-frontend"),
        ("wireguard-tunnel.yaml", "wireguard-tunnel"),
    }
    if seen_workloads != required:
        fail(f"rendered workload set drifted: missing={sorted(required - seen_workloads)}, extra={sorted(seen_workloads - required)}")
    validate_postgres(objects)
    validate_scheduler_credential_key(objects)
    validate_cluster_schema_job(objects)
    print(f"K3S POLICY PASS: {len(objects)} rendered objects satisfy namespace, RBAC, token, privilege, hostPath, network, Service, probe, and storage policies")


if __name__ == "__main__":
    raise SystemExit(main())
