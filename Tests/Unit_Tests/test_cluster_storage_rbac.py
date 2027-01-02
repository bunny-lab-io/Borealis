import contextlib
import copy
import importlib.util
import io
from pathlib import Path
import unittest
from unittest import mock

import yaml


ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("k3s_policy", ROOT / "Tests/policy/check_k3s_manifests.py")
policy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(policy)


class ClusterStorageRBACTests(unittest.TestCase):
    def setUp(self):
        self.objects = list(yaml.safe_load_all(
            (ROOT / "Data/Engine/K3s/cluster/controller.yaml").read_text(encoding="utf-8")
        ))
        self.objects.extend(yaml.safe_load_all(
            (ROOT / "Data/Engine/K3s/cluster/removed-replica.yaml").read_text(encoding="utf-8")
        ))

    def validate(self, objects):
        grants = [item for item in objects if item["metadata"]["name"].startswith(("borealis-retain-removed-replica", "borealis-retired-replica-"))]
        controller = [item for item in objects if item not in grants]
        with mock.patch.object(policy.yaml, "safe_load_all", side_effect=[controller, grants]):
            policy.validate_cluster_controller_contract()

    def test_replica_release_reads_reject_scope_drift(self):
        for name, index in (("borealis-retain-removed-replica", 2),
                            ("borealis-retired-replica-attachments", 0),
                            ("borealis-retired-replica-attachments", 1),
                            ("borealis-retired-replica-tickets", 0)):
            for change in ("write", "wildcard", "secret", "namespace", "subject", "missing"):
                with self.subTest(name=name, change=change):
                    objects = copy.deepcopy(self.objects)
                    role, binding = [obj for obj in objects if obj["metadata"]["name"] == name]
                    rule = role["rules"][index]
                    if change == "write":
                        rule["verbs"].append("patch")
                    elif change == "wildcard":
                        rule["verbs"] = ["*"]
                    elif change == "secret":
                        rule["resources"].append("secrets")
                    elif change == "namespace":
                        role["metadata"]["namespace"] = "default"
                    elif change == "subject":
                        binding["subjects"][0]["name"] = "other"
                    else:
                        objects.remove(role)
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        self.validate(objects)

    def test_replica_retirement_rejects_broader_grants(self):
        for change in ("namespace", "deletecollection", "all claims", "other claim", "other resource", "all pods", "other account", "extra name"):
            with self.subTest(change=change):
                objects = copy.deepcopy(self.objects)
                role, binding = [obj for obj in objects if obj.get("metadata", {}).get("name") == "borealis-retain-removed-replica"]
                if change == "namespace":
                    role["metadata"]["namespace"] = "default"
                elif change == "deletecollection":
                    role["rules"][0]["verbs"].append("deletecollection")
                elif change == "all claims":
                    del role["rules"][0]["resourceNames"]
                elif change == "other claim":
                    role["rules"][0]["resourceNames"].append("borealis-agent-artifacts")
                elif change == "other resource":
                    role["rules"][0]["resources"].append("persistentvolumes")
                elif change == "all pods":
                    del role["rules"][1]["resourceNames"]
                elif change == "other account":
                    binding["subjects"][0]["name"] = "default"
                else:
                    role["rules"][1]["resourceNames"].append("other")
                with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                    self.validate(objects)

    def test_committed_controller_passes(self):
        self.validate(self.objects)

    def test_controller_cluster_objects_reject_unrelated_grants(self):
        extra_role = {
            "apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
            "metadata": {"name": "unrelated-application-read"},
            "rules": [{"apiGroups": [""], "resources": ["services"], "verbs": ["get"]}],
        }
        extra_binding = {
            "apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
            "metadata": {"name": "unrelated-application-read"},
            "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "unrelated-application-read"},
            "subjects": [{"kind": "ServiceAccount", "name": "borealis-cluster-controller", "namespace": "borealis"}],
        }
        for additions in ([extra_role], [extra_binding], [extra_role, extra_binding]):
            with self.subTest(kinds=[item["kind"] for item in additions]):
                objects = copy.deepcopy(self.objects + additions)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_controller_cluster_binding_rejects_scope_drift(self):
        mutations = {
            "wrong name": lambda item: item["metadata"].update(name="other"),
            "namespaced metadata": lambda item: item["metadata"].update(namespace="borealis"),
            "other role": lambda item: item["roleRef"].update(name="cluster-admin"),
            "other role kind": lambda item: item["roleRef"].update(kind="Role"),
            "other role API group": lambda item: item["roleRef"].update(apiGroup="other"),
            "other subject": lambda item: item["subjects"][0].update(name="other"),
            "other subject namespace": lambda item: item["subjects"][0].update(namespace="default"),
            "group subject": lambda item: item.update(subjects=[{"kind": "Group", "name": "system:authenticated"}]),
            "extra subject": lambda item: item["subjects"].append({"kind": "ServiceAccount", "name": "other", "namespace": "borealis"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "ClusterRoleBinding" and item["metadata"]["name"] == "borealis-cluster-controller")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)
        for mode in ("missing", "duplicate"):
            with self.subTest(mode=mode):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "ClusterRoleBinding" and item["metadata"]["name"] == "borealis-cluster-controller")
                if mode == "missing":
                    objects.remove(binding)
                else:
                    objects.append(copy.deepcopy(binding))
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_controller_cluster_roles_reject_aggregated_permissions(self):
        for role_name in ("borealis-cluster-controller", "borealis-cluster-instance-manager-policy"):
            with self.subTest(role=role_name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "ClusterRole" and item["metadata"]["name"] == role_name)
                role["aggregationRule"] = {"clusterRoleSelectors": [{}]}
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_application_namespace_reads_reject_permission_drift(self):
        mutations = {
            "missing kube-system": lambda rule: rule["resourceNames"].remove("kube-system"),
            "missing borealis": lambda rule: rule["resourceNames"].remove("borealis"),
            "extra namespace": lambda rule: rule["resourceNames"].append("default"),
            "unrestricted names": lambda rule: rule.pop("resourceNames"),
            "Secret": lambda rule: rule["resources"].append("secrets"),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "deletecollection", "*"):
            mutations[verb] = lambda rule, v=verb: rule["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[field] = lambda rule, f=field: rule.update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "ClusterRole" and item["metadata"]["name"] == "borealis-cluster-controller")
                rule = next(rule for rule in role["rules"] if rule.get("resources") == ["namespaces"])
                mutate(rule)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_application_health_role_rejects_permission_drift(self):
        mutations = {
            "wrong namespace": lambda role: role["metadata"].update(namespace="default"),
            "cluster role": lambda role: role.update(kind="ClusterRole"),
            "extra Service": lambda role: role["rules"][0]["resourceNames"].append("other"),
            "all Services": lambda role: role["rules"][0].pop("resourceNames"),
            "fixed owner cannot cover revisions": lambda role: role["rules"][1].update(resourceNames=["api-backend"]),
            "wildcard owner": lambda role: role["rules"][1].update(resourceNames=["api-backend-*"]),
            "owner subresource": lambda role: role["rules"][1].update(resources=["replicasets/status"]),
            "extra Secret rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
        }
        for index in (0, 1):
            mutations[f"missing rule {index}"] = lambda role, i=index: role["rules"].pop(i)
            mutations[f"duplicate rule {index}"] = lambda role, i=index: role["rules"].append(copy.deepcopy(role["rules"][i]))
            mutations[f"extra Secret resource {index}"] = lambda role, i=index: role["rules"][i]["resources"].append("secrets")
            for verb in ("list", "watch", "create", "update", "patch", "delete", "deletecollection", "*"):
                mutations[f"rule {index} verb {verb}"] = lambda role, i=index, v=verb: role["rules"][i]["verbs"].append(v)
            for field in ("apiGroups", "resources", "resourceNames"):
                mutations[f"rule {index} wildcard {field}"] = lambda role, i=index, f=field: role["rules"][i].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-application-health")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_application_health_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="default"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other"),
            "wrong role API group": lambda binding: binding["roleRef"].update(apiGroup="other"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-application-health")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_application_health_objects_must_exist_once(self):
        for kind in ("Role", "RoleBinding"):
            for mode in ("missing", "duplicate"):
                with self.subTest(kind=kind, mode=mode):
                    objects = copy.deepcopy(self.objects)
                    item = next(item for item in objects if item.get("kind") == kind and item["metadata"]["name"] == "borealis-cluster-application-health")
                    if mode == "missing":
                        objects.remove(item)
                    else:
                        objects.append(copy.deepcopy(item))
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        self.validate(objects)

    def test_application_health_reads_cannot_move_to_cluster_role(self):
        for rule in (
            {"apiGroups": [""], "resources": ["services"], "resourceNames": ["api-backend"], "verbs": ["get"]},
            {"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]},
        ):
            with self.subTest(rule=rule):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "ClusterRole" and item["metadata"]["name"] == "borealis-cluster-controller")
                role["rules"].append(rule)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_source_settings_role_rejects_permission_drift(self):
        mutations = {
            "missing scheduler": lambda role: role["rules"][0]["resourceNames"].remove("borealis-job-scheduler-runtime-env"),
            "extra secret": lambda role: role["rules"][0]["resourceNames"].append("other"),
            "wrong namespace": lambda role: role["metadata"].update(namespace="default"),
            "unrestricted names": lambda role: role["rules"][0].pop("resourceNames"),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
            mutations[verb] = lambda role, v=verb: role["rules"][0]["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[field] = lambda role, f=field: role["rules"][0].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-source-settings")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_storage_role_rejects_permission_drift(self):
        mutations = {
            "extra setting": lambda role: role["rules"][0]["resourceNames"].append("unreviewed-setting"),
            "extra daemonset": lambda role: role["rules"][1]["resourceNames"].append("other-manager"),
            "wrong namespace": lambda role: role["metadata"].update(namespace="borealis"),
            "extra rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
            "missing plugin read": lambda role: role["rules"][1]["resourceNames"].remove("longhorn-csi-plugin"),
            "missing manager rule": lambda role: role["rules"].pop(1),
        }
        for index in (0, 1):
            for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
                mutations[f"rule {index} verb {verb}"] = lambda role, i=index, v=verb: role["rules"][i]["verbs"].append(v)
            for field in ("apiGroups", "resources", "resourceNames"):
                mutations[f"rule {index} wildcard {field}"] = lambda role, i=index, f=field: role["rules"][i].update({f: ["*"]})
            mutations[f"rule {index} unrestricted names"] = lambda role, i=index: role["rules"][i].pop("resourceNames")
        for setting in ("default-engine-image", "support-bundle-manager-image", "guaranteed-instance-manager-cpu"):
            mutations[f"missing {setting}"] = lambda role, s=setting: role["rules"][0]["resourceNames"].remove(s)
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-storage-policy")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_instance_manager_reads_reject_permission_drift(self):
        for kind, name, index in (
            ("Role", "borealis-cluster-storage-policy", 3),
            ("ClusterRole", "borealis-cluster-instance-manager-policy", 0),
        ):
            mutations = {
                "missing read": lambda role: role["rules"].pop(index),
                "duplicate rule": lambda role: role["rules"].append(copy.deepcopy(role["rules"][index])),
                "wrong group": lambda role: role["rules"][index].update(apiGroups=[""]),
                "extra resource": lambda role: role["rules"][index]["resources"].append("secrets"),
            }
            for verb in ("list", "watch", "create", "patch", "update", "delete", "*"):
                mutations[verb] = lambda role, v=verb: role["rules"][index]["verbs"].append(v)
            if kind == "ClusterRole":
                mutations["unrestricted names"] = lambda role: role["rules"][index].pop("resourceNames")
                mutations["other name"] = lambda role: role["rules"][index]["resourceNames"].append("other")
            else:
                mutations["wrong namespace"] = lambda role: role["metadata"].update(namespace="default")
                mutations["cluster-wide"] = lambda role: role.update(kind="ClusterRole")
            for label, mutate in mutations.items():
                with self.subTest(kind=kind, label=label):
                    objects = copy.deepcopy(self.objects)
                    role = next(item for item in objects if item.get("kind") == kind and item["metadata"]["name"] == name)
                    mutate(role)
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        self.validate(objects)

    def test_instance_policy_binding_rejects_scope_drift(self):
        for mutate in (
            lambda item: item["subjects"][0].update(name="other"),
            lambda item: item["subjects"][0].update(namespace="default"),
            lambda item: item["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
            lambda item: item["roleRef"].update(name="other"),
            lambda item: item["roleRef"].update(kind="Role"),
            lambda item: item.update(kind="RoleBinding"),
        ):
            objects = copy.deepcopy(self.objects)
            binding = next(item for item in objects if item.get("kind") == "ClusterRoleBinding" and item["metadata"]["name"] == "borealis-cluster-instance-manager-policy")
            mutate(binding)
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                self.validate(objects)

    def test_ui_replicaset_role_rejects_permission_drift(self):
        mutations = {
            "missing read": lambda role: role["rules"].pop(2),
            "no verbs": lambda role: role["rules"][2].update(verbs=[]),
            "wrong group": lambda role: role["rules"][2].update(apiGroups=[""]),
            "extra resource": lambda role: role["rules"][2]["resources"].append("deployments"),
            "subresource": lambda role: role["rules"][2].update(resources=["replicasets/status"]),
            "fixed name cannot cover dynamic owners": lambda role: role["rules"][2].update(resourceNames=["longhorn-ui"]),
            "wildcard names do not match revisions": lambda role: role["rules"][2].update(resourceNames=["longhorn-ui-*"]),
            "duplicate rule": lambda role: role["rules"].append(copy.deepcopy(role["rules"][2])),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "deletecollection", "*"):
            mutations[f"verb {verb}"] = lambda role, v=verb: role["rules"][2]["verbs"].append(v)
        for field in ("apiGroups", "resources"):
            mutations[f"wildcard {field}"] = lambda role, f=field: role["rules"][2].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-storage-policy")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_ui_replicaset_read_cannot_move_to_cluster_role(self):
        objects = copy.deepcopy(self.objects)
        role = next(item for item in objects if item.get("kind") == "ClusterRole")
        role["rules"].append({"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]})
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.validate(objects)

    def test_storage_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="borealis"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other-role"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other-controller"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-storage-policy")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_upgrade_role_rejects_permission_drift(self):
        mutations = {
            "wrong namespace": lambda role: role["metadata"].update(namespace="borealis"),
            "cluster role": lambda role: role.update(kind="ClusterRole"),
            "extra name": lambda role: role["rules"][0]["resourceNames"].append("other"),
            "all names": lambda role: role["rules"][0].pop("resourceNames"),
            "missing read": lambda role: role.update(rules=[]),
            "missing owner read": lambda role: role["rules"].pop(1),
            "owner names cannot cover dynamic revisions": lambda role: role["rules"][1].update(resourceNames=["system-upgrade-controller"]),
            "owner subresource": lambda role: role["rules"][1].update(resources=["replicasets/status"]),
            "Secret": lambda role: role["rules"][0].update(resources=["secrets"]),
            "extra rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
            mutations[f"verb {verb}"] = lambda role, v=verb: role["rules"][0]["verbs"].append(v)
            mutations[f"owner verb {verb}"] = lambda role, v=verb: role["rules"][1]["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[f"wildcard {field}"] = lambda role, f=field: role["rules"][0].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-upgrade-settings")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_upgrade_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="borealis"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other-role"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other-controller"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-upgrade-settings")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_cnpg_role_rejects_permission_drift(self):
        mutations = {
            "wrong namespace": lambda role: role["metadata"].update(namespace="borealis"),
            "cluster role": lambda role: role.update(kind="ClusterRole"),
            "extra name": lambda role: role["rules"][0]["resourceNames"].append("other"),
            "all names": lambda role: role["rules"][0].pop("resourceNames"),
            "missing read": lambda role: role.update(rules=[]),
            "missing owner read": lambda role: role["rules"].pop(1),
            "owner subresource": lambda role: role["rules"][1].update(resources=["replicasets/status"]),
            "owner wildcard": lambda role: role["rules"][1].update(resources=["*"]),
            "missing ConfigMap read": lambda role: role["rules"][0].update(resources=["secrets"]),
            "missing Secret read": lambda role: role["rules"][0].update(resources=["configmaps"]),
            "extra resource": lambda role: role["rules"][0]["resources"].append("services"),
            "extra API group": lambda role: role["rules"][0]["apiGroups"].append("apps"),
            "extra rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
            mutations[f"verb {verb}"] = lambda role, v=verb: role["rules"][0]["verbs"].append(v)
            mutations[f"owner verb {verb}"] = lambda role, v=verb: role["rules"][1]["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[f"wildcard {field}"] = lambda role, f=field: role["rules"][0].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-cnpg-settings")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_cnpg_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="borealis"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other-role"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other-controller"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-cnpg-settings")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_kube_vip_role_rejects_permission_drift(self):
        mutations = {
            "wrong namespace": lambda role: role["metadata"].update(namespace="borealis"),
            "cluster role": lambda role: role.update(kind="ClusterRole"),
            "extra name": lambda role: role["rules"][0]["resourceNames"].append("other"),
            "all names": lambda role: role["rules"][0].pop("resourceNames"),
            "missing read": lambda role: role.update(rules=[]),
            "wrong resource": lambda role: role["rules"][0].update(resources=["deployments"]),
            "extra resource": lambda role: role["rules"][0]["resources"].append("secrets"),
            "extra API group": lambda role: role["rules"][0]["apiGroups"].append(""),
            "extra rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
            mutations[f"verb {verb}"] = lambda role, v=verb: role["rules"][0]["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[f"wildcard {field}"] = lambda role, f=field: role["rules"][0].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-kube-vip-source")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_kube_vip_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="borealis"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other-role"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other-controller"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "wrong role API group": lambda binding: binding["roleRef"].update(apiGroup="other"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-kube-vip-source")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_kube_vip_objects_must_exist_once(self):
        for kind in ("Role", "RoleBinding"):
            for mode in ("missing", "duplicate"):
                with self.subTest(kind=kind, mode=mode):
                    objects = copy.deepcopy(self.objects)
                    item = next(item for item in objects if item.get("kind") == kind and item["metadata"]["name"] == "borealis-cluster-kube-vip-source")
                    if mode == "missing":
                        objects.remove(item)
                    else:
                        objects.append(copy.deepcopy(item))
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        self.validate(objects)

    def test_kube_vip_read_cannot_move_to_cluster_role(self):
        objects = copy.deepcopy(self.objects)
        role = next(item for item in objects if item.get("kind") == "ClusterRole")
        role["rules"].append({"apiGroups": ["apps"], "resources": ["daemonsets"], "resourceNames": ["kube-vip-borealis-cluster"], "verbs": ["get"]})
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.validate(objects)

    def test_snapshot_role_rejects_permission_drift(self):
        mutations = {
            "wrong namespace": lambda role: role["metadata"].update(namespace="borealis"),
            "cluster role": lambda role: role.update(kind="ClusterRole"),
            "fixed owner name": lambda role: role["rules"][0].update(resourceNames=["snapshot-controller"]),
            "owner wildcard": lambda role: role["rules"][0].update(resourceNames=["snapshot-controller-*"]),
            "missing read": lambda role: role.update(rules=[]),
            "wrong resource": lambda role: role["rules"][0].update(resources=["deployments"]),
            "extra resource": lambda role: role["rules"][0]["resources"].append("secrets"),
            "extra API group": lambda role: role["rules"][0]["apiGroups"].append(""),
            "extra rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
            mutations[f"verb {verb}"] = lambda role, v=verb: role["rules"][0]["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[f"wildcard {field}"] = lambda role, f=field: role["rules"][0].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-snapshot-source")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_snapshot_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="borealis"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other-role"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other-controller"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "wrong role API group": lambda binding: binding["roleRef"].update(apiGroup="other"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-snapshot-source")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_snapshot_objects_must_exist_once(self):
        for kind in ("Role", "RoleBinding"):
            for mode in ("missing", "duplicate"):
                with self.subTest(kind=kind, mode=mode):
                    objects = copy.deepcopy(self.objects)
                    item = next(item for item in objects if item.get("kind") == kind and item["metadata"]["name"] == "borealis-cluster-snapshot-source")
                    if mode == "missing":
                        objects.remove(item)
                    else:
                        objects.append(copy.deepcopy(item))
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        self.validate(objects)

    def test_snapshot_read_cannot_move_to_cluster_role(self):
        objects = copy.deepcopy(self.objects)
        role = next(item for item in objects if item.get("kind") == "ClusterRole")
        role["rules"].append({"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]})
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.validate(objects)

    def test_cert_manager_role_rejects_permission_drift(self):
        mutations = {
            "wrong namespace": lambda role: role["metadata"].update(namespace="borealis"),
            "cluster role": lambda role: role.update(kind="ClusterRole"),
            "fixed owner name": lambda role: role["rules"][0].update(resourceNames=["cert_manager-controller"]),
            "owner wildcard": lambda role: role["rules"][0].update(resourceNames=["cert_manager-controller-*"]),
            "missing read": lambda role: role.update(rules=[]),
            "wrong resource": lambda role: role["rules"][0].update(resources=["deployments"]),
            "extra resource": lambda role: role["rules"][0]["resources"].append("secrets"),
            "extra API group": lambda role: role["rules"][0]["apiGroups"].append(""),
            "extra rule": lambda role: role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}),
        }
        for verb in ("list", "watch", "create", "update", "patch", "delete", "*"):
            mutations[f"verb {verb}"] = lambda role, v=verb: role["rules"][0]["verbs"].append(v)
        for field in ("apiGroups", "resources", "resourceNames"):
            mutations[f"wildcard {field}"] = lambda role, f=field: role["rules"][0].update({f: ["*"]})
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                role = next(item for item in objects if item.get("kind") == "Role" and item["metadata"]["name"] == "borealis-cluster-cert-manager-source")
                mutate(role)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_cert_manager_binding_rejects_scope_drift(self):
        mutations = {
            "wrong namespace": lambda binding: binding["metadata"].update(namespace="borealis"),
            "cluster binding": lambda binding: binding.update(kind="ClusterRoleBinding"),
            "cluster role": lambda binding: binding["roleRef"].update(kind="ClusterRole"),
            "wrong role": lambda binding: binding["roleRef"].update(name="other-role"),
            "wrong subject": lambda binding: binding["subjects"][0].update(name="other-controller"),
            "wrong subject namespace": lambda binding: binding["subjects"][0].update(namespace="default"),
            "wrong role API group": lambda binding: binding["roleRef"].update(apiGroup="other"),
            "extra subject": lambda binding: binding["subjects"].append({"kind": "Group", "name": "system:authenticated"}),
        }
        for name, mutate in mutations.items():
            with self.subTest(name=name):
                objects = copy.deepcopy(self.objects)
                binding = next(item for item in objects if item.get("kind") == "RoleBinding" and item["metadata"]["name"] == "borealis-cluster-cert-manager-source")
                mutate(binding)
                with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    self.validate(objects)

    def test_cert_manager_objects_must_exist_once(self):
        for kind in ("Role", "RoleBinding"):
            for mode in ("missing", "duplicate"):
                with self.subTest(kind=kind, mode=mode):
                    objects = copy.deepcopy(self.objects)
                    item = next(item for item in objects if item.get("kind") == kind and item["metadata"]["name"] == "borealis-cluster-cert-manager-source")
                    if mode == "missing":
                        objects.remove(item)
                    else:
                        objects.append(copy.deepcopy(item))
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        self.validate(objects)

    def test_cert_manager_read_cannot_move_to_cluster_role(self):
        objects = copy.deepcopy(self.objects)
        role = next(item for item in objects if item.get("kind") == "ClusterRole")
        role["rules"].append({"apiGroups": ["apps"], "resources": ["replicasets"], "verbs": ["get"]})
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.validate(objects)

    def test_configmap_read_cannot_move_to_cluster_role(self):
        objects = copy.deepcopy(self.objects)
        role = next(item for item in objects if item.get("kind") == "ClusterRole")
        role["rules"].append({"apiGroups": [""], "resources": ["configmaps"], "resourceNames": ["default-controller-env"], "verbs": ["get"]})
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.validate(objects)

    def test_cnpg_secret_read_cannot_move_to_cluster_role(self):
        objects = copy.deepcopy(self.objects)
        role = next(item for item in objects if item.get("kind") == "ClusterRole")
        role["rules"].append({"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["cnpg-controller-manager-config"], "verbs": ["get"]})
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.validate(objects)


if __name__ == "__main__":
    unittest.main()
