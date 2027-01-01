import copy
import hashlib
import importlib.util
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

import yaml

ROOT = pathlib.Path(__file__).resolve().parents[2]
CLUSTER = ROOT / "Data/Engine/K3s/cluster"
SPEC = importlib.util.spec_from_file_location("render_system_upgrade", CLUSTER / "render-system-upgrade.py")
RENDERER = importlib.util.module_from_spec(SPEC)
sys.dont_write_bytecode = True
SPEC.loader.exec_module(RENDERER)

# Synthetic bounds, never production defaults or sizing recommendations.
BOUNDS = {"requests": {"cpu": "100m", "memory": "64Mi"}, "limits": {"cpu": "0.2", "memory": "128Mi"}}
CERT_BOUNDS = {"requests": {"cpu": "50m", "memory": "32Mi"}, "limits": {"cpu": "0.1", "memory": "64Mi"}}
WEBHOOK_BOUNDS = {"requests": {"cpu": "20m", "memory": "16Mi"}, "limits": {"cpu": "0.075", "memory": "48Mi"}}
CAINJECTOR_BOUNDS = {"requests": {"cpu": "30m", "memory": "24Mi"}, "limits": {"cpu": "0.15", "memory": "72Mi"}}
MANAGER_BOUNDS = {"requests": {"cpu": "150m", "memory": "96Mi"}, "limits": {"cpu": "0.4", "memory": "192Mi"}}
PREPULL_BOUNDS = {"requests": {"cpu": "5m", "memory": "8Mi"}, "limits": {"cpu": "0.025", "memory": "24Mi"}}
UI_BOUNDS = {"requests": {"cpu": "15m", "memory": "20Mi"}, "limits": {"cpu": "0.08", "memory": "40Mi"}}
DRIVER_BOUNDS = {"requests": {"cpu": "25m", "memory": "28Mi"}, "limits": {"cpu": "0.09", "memory": "56Mi"}}
INSTANCE_BOUNDS = {"requests": {"memory": "40Mi"}, "limits": {"cpu": "0.5", "memory": "80Mi"}}
WAIT_BOUNDS = {"requests": {"cpu": "10m", "memory": "12Mi"}, "limits": {"cpu": "0.04", "memory": "36Mi"}}
MANIFEST = """apiVersion: v1
kind: Namespace
metadata:
  name: system-upgrade
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: system-upgrade-controller
  namespace: system-upgrade
spec:
  strategy:
    type: Recreate
  template:
    spec:
      containers:
      - image: rancher/system-upgrade-controller:v0.20.1
        name: system-upgrade-controller
      serviceAccountName: system-upgrade
"""


CERT_MANIFEST = """apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager
  namespace: cert-manager
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: cert-manager-controller
          image: quay.io/jetstack/cert-manager-controller:v1.21.1
      nodeSelector:
        kubernetes.io/os: linux
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager-webhook
  namespace: cert-manager
spec:
  template:
    spec:
      containers:
        - name: cert-manager-webhook
          image: quay.io/jetstack/cert-manager-webhook:v1.21.1
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager-cainjector
  namespace: cert-manager
spec:
  template:
    spec:
      containers:
        - name: cert-manager-cainjector
          image: quay.io/jetstack/cert-manager-cainjector:v1.21.1
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: unrelated
data:
  resources: unchanged
"""


LONGHORN_MANIFEST = """apiVersion: apps/v1
kind: DaemonSet
metadata:
  labels:
    app: longhorn-manager
  name: longhorn-manager
  namespace: longhorn-system
spec:
  template:
    spec:
      containers:
      - name: longhorn-manager
        image: docker.io/longhornio/longhorn-manager:v1.12.0
        securityContext:
          privileged: true
      - name: pre-pull-share-manager-image
        image: docker.io/longhornio/longhorn-share-manager:v1.12.0
        command: ["sh", "-c", "echo share-manager image pulled && sleep infinity"]
      priorityClassName: longhorn-critical
      serviceAccountName: longhorn-service-account
  updateStrategy:
    rollingUpdate:
      maxUnavailable: 100%
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: unrelated
data:
  resources: unchanged
"""


LONGHORN_MANIFEST += """---
apiVersion: apps/v1
kind: Deployment
metadata:
  labels:
    app: longhorn-ui
  name: longhorn-ui
  namespace: longhorn-system
spec:
  replicas: 2
  template:
    spec:
      serviceAccountName: longhorn-ui-service-account
      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - podAffinityTerm:
              labelSelector:
                matchExpressions:
                - key: app
                  operator: In
                  values: [longhorn-ui]
              topologyKey: kubernetes.io/hostname
            weight: 1
      containers:
      - name: longhorn-ui
        image: docker.io/longhornio/longhorn-ui:v1.12.0
        env:
        - name: LONGHORN_MANAGER_IP
          value: http://longhorn-backend:9500
        - name: LONGHORN_UI_PORT
          value: "8000"
        volumeMounts:
        - name: nginx-cache
          mountPath: /var/cache/nginx/
      volumes:
      - name: nginx-cache
        emptyDir: {}
      priorityClassName: longhorn-critical
"""


LONGHORN_MANIFEST += """---
# Source: longhorn/templates/deployment-driver.yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: longhorn-driver-deployer
  namespace: longhorn-system
  labels:
    app.kubernetes.io/name: longhorn
    app.kubernetes.io/instance: longhorn
    app.kubernetes.io/version: v1.12.0
spec:
  replicas: 1
  selector:
    matchLabels:
      app: longhorn-driver-deployer
  template:
    metadata:
      labels:
        app.kubernetes.io/name: longhorn
        app.kubernetes.io/instance: longhorn
        app.kubernetes.io/version: v1.12.0
        app: longhorn-driver-deployer
    spec:
      initContainers:
        - name: wait-longhorn-manager
          image: docker.io/longhornio/longhorn-manager:v1.12.0
          command: ['sh', '-c', 'while [ $(curl -m 1 -s -o /dev/null -w "%{http_code}" http://longhorn-backend:9500/v1) != "200" ]; do echo waiting; sleep 2; done']
      containers:
        - name: longhorn-driver-deployer
          image: docker.io/longhornio/longhorn-manager:v1.12.0
          imagePullPolicy: IfNotPresent
          command:
          - longhorn-manager
          - -d
          - deploy-driver
          - --manager-image
          - "docker.io/longhornio/longhorn-manager:v1.12.0"
          - --manager-url
          - http://longhorn-backend:9500/v1
          env:
          - name: POD_NAMESPACE
            valueFrom:
              fieldRef:
                fieldPath: metadata.namespace
          - name: NODE_NAME
            valueFrom:
              fieldRef:
                fieldPath: spec.nodeName
          - name: SERVICE_ACCOUNT
            valueFrom:
              fieldRef:
                fieldPath: spec.serviceAccountName
          - name: CSI_ATTACHER_IMAGE
            value: "docker.io/longhornio/csi-attacher:v4.12.0"
          - name: CSI_PROVISIONER_IMAGE
            value: "docker.io/longhornio/csi-provisioner:v5.3.0-20260514"
          - name: CSI_NODE_DRIVER_REGISTRAR_IMAGE
            value: "docker.io/longhornio/csi-node-driver-registrar:v2.17.0"
          - name: CSI_RESIZER_IMAGE
            value: "docker.io/longhornio/csi-resizer:v2.1.0-20260514"
          - name: CSI_SNAPSHOTTER_IMAGE
            value: "docker.io/longhornio/csi-snapshotter:v8.5.0-20260514"
          - name: CSI_LIVENESS_PROBE_IMAGE
            value: "docker.io/longhornio/livenessprobe:v2.19.0"

      priorityClassName: "longhorn-critical"
      serviceAccountName: longhorn-service-account
      securityContext:
        runAsUser: 0
"""


class SystemUpgradeResourceTests(unittest.TestCase):
    def test_initial_longhorn_timeout_preserves_native_overrides(self):
        setting = {
            "metadata": {
                "name": "engine-replica-timeout", "generation": 1, "resourceVersion": "17",
                "managedFields": [{"manager": "longhorn-manager", "fieldsV1": {"f:value": {}}}],
            },
            "value": '{"v1":"8","v2":"22"}',
        }
        patch = json.loads(RENDERER.initial_replica_timeout(setting))
        self.assertEqual(patch[0], {"op": "test", "path": "/metadata/resourceVersion", "value": "17"})
        self.assertEqual(json.loads(patch[1]["value"]), {"v1": "30", "v2": "22"})
        for value in ("12", "30"):
            self.assertEqual(RENDERER.initial_replica_timeout(dict(setting, value=json.dumps({"v1": value}))), "")
        for key, value in (("generation", 3), ("managedFields", []),
                           ("managedFields", [{"manager": "operator", "fieldsV1": {"f:value": {}}}])):
            with self.subTest(key=key, value=value):
                changed = dict(setting, metadata=dict(setting["metadata"], **{key: value}))
                self.assertEqual(RENDERER.initial_replica_timeout(changed), "")
        with self.assertRaises(ValueError):
            RENDERER.initial_replica_timeout(dict(setting, value="[]"))

    def test_first_standalone_manager_waits_for_effective_resource_policy(self):
        for mode in ("bounded", "unbounded", "bounds changed", "bad digest"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                work = pathlib.Path(tmp)
                scripts = ROOT / "Data/Engine/K3s/cluster"
                for name in ("render-longhorn-instance-manager.py", "render-system-upgrade.py"):
                    (work / name).symlink_to(scripts / name)
                manifest = work / "fixture.yaml"
                manifest.write_text("standalone Longhorn fixture")
                sha = hashlib.sha256(manifest.read_bytes()).hexdigest()
                url = "https://example.invalid/pinned"
                digest = "0" * 64 if mode == "bad digest" else sha
                (work / "dependencies.lock").write_text(f"longhorn|v1.12.0|{url}|{digest}\n")
                script = r'''source "$1/Engine.sh"
K3S_CLUSTER_ASSET_DIR=$2
DEPLOY_DIR=$2
K3S_LONGHORN_MANIFEST_URL=$3
mode=$4
load_deployment_profile_tuning() { load_profile_tuning 16 35047; }
sleep() { :; }
curl() { cp "$DEPLOY_DIR/fixture.yaml" "${!#}"; }
k3s_kubectl() {
    echo "$*" >> "$DEPLOY_DIR/calls"
    case "$*" in
        *--server-side*) cat >/dev/null ;;
        *--dry-run=server*)
            if [[ "$mode" == "bounds changed" ]]; then
                sed -i 's/256Mi/384Mi/' "$DEPLOY_DIR/longhorn-instance-manager-resources.json"
            fi
            python3 -c 'import json,sys
p=json.load(sys.stdin)
if sys.argv[1]!="unbounded":
    p["spec"]["containers"][0]["resources"]={"requests":{"cpu":"1m","memory":"256Mi"},"limits":{"cpu":"4","memory":"1Gi"}}
print(json.dumps(p))' "$mode" ;;
    esac
}
apply_initial_longhorn_manifest
'''
                proc = subprocess.run(["bash", "-c", script, "bash", str(ROOT), tmp, url, mode],
                                      env={**os.environ, "BOREALIS_ENGINE_LIBRARY_MODE": "1"},
                                      capture_output=True, text=True)
                calls_file = work / "calls"
                calls = calls_file.read_text().splitlines() if calls_file.exists() else []
                if mode == "bad digest":
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertEqual(calls, [])
                    continue
                self.assertIn("app!=longhorn-manager", calls[0])
                self.assertIn("--server-side", calls[1])
                self.assertIn("--dry-run=server", calls[2])
                self.assertEqual(proc.returncode == 0, mode == "bounded", proc.stderr)
                self.assertEqual(any("app=longhorn-manager" in c for c in calls), mode == "bounded")

    def test_profile_seeds_missing_source_bounds_and_preserves_overrides(self):
        def deploy(directory, *profile):
            subprocess.run(
                ["bash", "-c",
                 'source "$1/Engine.sh"; DEPLOY_DIR=$2; shift 2; '
                 'load_profile_tuning "$@"; ensure_profile_infrastructure_resources',
                 "bash", str(ROOT), str(directory), *profile],
                env={**os.environ, "BOREALIS_ENGINE_LIBRARY_MODE": "1"}, check=True,
            )

        with tempfile.TemporaryDirectory() as tmp:
            directory = pathlib.Path(tmp)
            for profile in (("4", "8192"), ("32", "98304", "3", "98304"), ("32", "98304", "2", "35400"),
                            ("32", "98304", "1", "32071")):
                deploy(directory, *profile)
                self.assertEqual(list(directory.iterdir()), [])
            deploy(directory, "16", "32071")
            expected = {
                "system-upgrade": ("50m", "64Mi", "500m", "256Mi"),
                "cert-manager-controller": ("50m", "64Mi", "500m", "256Mi"),
                "cert-manager-webhook": ("50m", "64Mi", "500m", "256Mi"),
                "cert-manager-cainjector": ("50m", "64Mi", "500m", "256Mi"),
                "longhorn-manager": ("100m", "192Mi", "1", "512Mi"),
                "longhorn-ui": ("25m", "32Mi", "250m", "128Mi"),
                "longhorn-pre-pull": ("25m", "32Mi", "250m", "128Mi"),
                "longhorn-driver-deployer": ("25m", "32Mi", "250m", "128Mi"),
                "longhorn-driver-wait": ("25m", "32Mi", "250m", "128Mi"),
                "longhorn-instance-manager": (None, "256Mi", "4", "1Gi"),
            }
            self.assertEqual({p.name for p in directory.iterdir()},
                             {f"{name}-resources.json" for name in expected})
            for name, (cpu, memory, cap, memcap) in expected.items():
                path = directory / f"{name}-resources.json"
                renderer = "render-system-upgrade.py" if cpu else "render-longhorn-instance-manager.py"
                actual = json.loads(subprocess.check_output([sys.executable, CLUSTER / renderer, "config", path]))
                requests = {"memory": memory}
                if cpu:
                    requests["cpu"] = cpu
                self.assertEqual(actual, {"requests": requests, "limits": {"cpu": cap, "memory": memcap}})
            with tempfile.TemporaryDirectory() as msp_tmp:
                msp = pathlib.Path(msp_tmp)
                deploy(msp, "16", "35400")
                self.assertEqual({p.name: p.read_bytes() for p in msp.iterdir()},
                                 {p.name: p.read_bytes() for p in directory.iterdir()})
            override = directory / "system-upgrade-resources.json"
            custom = json.dumps(BOUNDS, indent=4)
            override.write_text(custom)
            missing = directory / "longhorn-manager-resources.json"
            missing.unlink()
            deploy(directory, "16", "32071")
            self.assertEqual(override.read_text(), custom)
            self.assertTrue(missing.is_file())
            _, workload = yaml.safe_load_all(RENDERER.render(MANIFEST, RENDERER.read_resources(override)))
            self.assertEqual(workload["spec"]["template"]["spec"]["containers"][0]["resources"], BOUNDS)
            override.write_text("{}")
            deploy(directory, "16", "32071")
            with self.assertRaises(ValueError):
                RENDERER.read_resources(override)

    def test_csi_defaults_and_optimistic_patch_preserve_existing_entries(self):
        original = {"metadata": {"resourceVersion": "27"}, "value": ""}
        patch = json.loads(RENDERER.infrastructure_csi_patch(original))
        self.assertEqual(patch[0], {"op": "test", "path": "/metadata/resourceVersion", "value": "27"})
        self.assertEqual(patch[1]["path"], "/value")
        effective = json.loads(patch[1]["value"])
        expected = {}
        for name in ("csi-attacher", "csi-provisioner", "csi-resizer", "csi-snapshotter"):
            expected[name] = ("25m", "64Mi", "250m", "128Mi")
        expected["longhorn-csi-plugin"] = ("50m", "64Mi", "500m", "256Mi")
        for name in ("node-driver-registrar", "longhorn-liveness-probe"):
            expected[name] = ("10m", "32Mi", "100m", "64Mi")
        self.assertEqual(set(effective), set(expected))
        for name, (cpu, mem, cap, memcap) in expected.items():
            self.assertEqual(effective[name], {"requests": {"cpu": cpu, "memory": mem},
                                               "limits": {"cpu": cap, "memory": memcap}})
        override = {"csi-attacher": BOUNDS, "future-component": {"extra": True}}
        original["value"] = json.dumps(override)
        merged = json.loads(json.loads(RENDERER.infrastructure_csi_patch(original))[1]["value"])
        self.assertEqual(merged, {**effective, **override})
        original["value"] = json.dumps(merged)
        self.assertEqual(RENDERER.infrastructure_csi_patch(original), "")
        for invalid in ('[]', '{"a":{},"a":{}}', 'not-json'):
            with self.assertRaises(ValueError):
                RENDERER.infrastructure_csi_patch({**original, "value": invalid})

    def test_replica_timeout_seed_is_limited_to_a_new_longhorn_installation(self):
        script = r"""
source "$1/Engine.sh"
cd "$2"
K3S_LONGHORN_CONFIG_HASH_FILE="$PWD/stage"
BUILD_LOG="$PWD/build.log"
k3s_kubectl() {
  case "$3:$4" in
    get:configmap) cat defaults ;;
    get:settings.longhorn.io/engine-replica-timeout) cat setting.json ;;
    patch:settings.longhorn.io/engine-replica-timeout)
      echo patch >> calls
      # Simulate an operator changing the setting before our version test.
      sed -i 's/"generation": 1/"generation": 2/' setting.json
      return 1 ;;
    *) return 1 ;;
  esac
}
seed_longhorn_replica_timeout
test ! -e calls
echo initial-longhorn-settings >stage
echo 'engine-replica-timeout: custom' >defaults
seed_longhorn_replica_timeout
test ! -e calls
: >defaults
seed_longhorn_replica_timeout
test "$(wc -l <calls)" -eq 1
"""
        with tempfile.TemporaryDirectory() as tmp:
            setting = {"metadata": {"name": "engine-replica-timeout", "generation": 1,
                                    "resourceVersion": "17", "managedFields": [
                                        {"manager": "longhorn-manager", "fieldsV1": {"f:value": {}}}]},
                       "value": '{"v1":"8","v2":"8"}'}
            pathlib.Path(tmp, "setting.json").write_text(json.dumps(setting))
            subprocess.run(["bash", "-ec", script, "bash", str(ROOT), tmp], check=True,
                           env={**os.environ, "BOREALIS_ENGINE_LIBRARY_MODE": "1"})

    def test_csi_deployment_rechecks_conflicts_and_skips_matching_or_inherited_settings(self):
        script = r"""
source "$1/Engine.sh"
cd "$2"
BUILD_LOG="$PWD/build.log"
log_status() { :; }
k3s_kubectl() {
  case "$3" in
    get) cat setting.json ;;
    patch)
      if [[ ! -f conflict ]]; then
        touch conflict
        echo '{"metadata":{"resourceVersion":"28"},"value":"{\"csi-resizer\":{}}"}' > setting.json
        return 1
      fi
      python3 -c 'import json,sys; p=json.loads(sys.argv[1]); assert p[0]["value"]=="28"; print(json.dumps({"metadata":{"resourceVersion":"29"},"value":p[1]["value"]}))' "${!#}" > setting.json
      echo applied >> calls
      ;;
    *) return 1 ;;
  esac
}
PROFILE_RANK=0 PROFILE_CLUSTER_SIZING_RANK="" ensure_profile_csi_resources
PROFILE_RANK=1 PROFILE_CLUSTER_SIZING_RANK=1 ensure_profile_csi_resources
PROFILE_RANK=2 PROFILE_CLUSTER_SIZING_RANK=2 ensure_profile_csi_resources
PROFILE_RANK=3 PROFILE_CLUSTER_SIZING_RANK="" ensure_profile_csi_resources
test ! -e calls && test ! -e conflict
PROFILE_RANK=2 PROFILE_CLUSTER_SIZING_RANK="" ensure_profile_csi_resources
PROFILE_RANK=1 PROFILE_CLUSTER_SIZING_RANK="" ensure_profile_csi_resources
"""
        with tempfile.TemporaryDirectory() as tmp:
            directory = pathlib.Path(tmp)
            setting = directory / "setting.json"
            setting.write_text('{"metadata":{"resourceVersion":"27"},"value":""}')
            subprocess.run(["bash", "-ec", script, "bash", str(ROOT), tmp],
                           env={**os.environ, "BOREALIS_ENGINE_LIBRARY_MODE": "1"}, check=True)
            self.assertEqual((directory / "calls").read_text(), "applied\n")
            effective = json.loads(json.loads(setting.read_text())["value"])
            self.assertEqual(effective["csi-resizer"], {})
            self.assertEqual(len(effective), 7)

    def test_render_preserves_pinned_objects_except_resources(self):
        for cpu, memory in (("100m", "128Mi"), ("0.125", "256M"), ("8", "2Gi")):
            value = copy.deepcopy(BOUNDS)
            value["limits"] = {"cpu": cpu, "memory": memory}
            with self.subTest(cpu=cpu, memory=memory):
                rendered = list(yaml.safe_load_all(RENDERER.render(MANIFEST, json.dumps(value))))
                resources = rendered[1]["spec"]["template"]["spec"]["containers"][0].pop("resources")
                self.assertEqual(resources, value)
                self.assertEqual(rendered, list(yaml.safe_load_all(MANIFEST)))

    def test_rejects_invalid_bounds(self):
        cases = ["{}", "null", "[]", '{"requests":{},"requests":{}}', json.dumps({**BOUNDS, "unknown": {}})]
        for group in ("requests", "limits"):
            for field in ("cpu", "memory"):
                for bad in (None, True, 1, "", "0", "-1", "1e3", " 1", "1\n", "9999999999999999Gi", "$(id)"):
                    value = copy.deepcopy(BOUNDS)
                    value[group][field] = bad
                    cases.append(json.dumps(value))
                value = copy.deepcopy(BOUNDS)
                del value[group][field]
                cases.append(json.dumps(value))
        for field, value in (("cpu", "1"), ("memory", "129Mi")):
            changed = copy.deepcopy(BOUNDS)
            changed["requests"][field] = value
            cases.append(json.dumps(changed))
        for raw in cases:
            with self.subTest(raw=raw), self.assertRaises((ValueError, TypeError)):
                RENDERER.resources(raw)

    def test_rejects_template_drift(self):
        for template in (MANIFEST.replace("        name:", "        renamed:"), MANIFEST + MANIFEST,
                         MANIFEST + "        resources: {}\n"):
            with self.assertRaises(ValueError):
                RENDERER.render(template, json.dumps(BOUNDS))

    def test_cli_bounds_and_private_failure(self):
        with tempfile.TemporaryDirectory() as temp:
            path = pathlib.Path(temp) / "resources.json"
            for data, valid in ((json.dumps(BOUNDS), True), ("private-material", False), (" " * 4097, False)):
                path.write_text(data)
                result = subprocess.run([sys.executable, str(CLUSTER / "render-system-upgrade.py"), "config", str(path)], capture_output=True, text=True)
                self.assertEqual(result.returncode == 0, valid)
                if valid:
                    self.assertEqual(json.loads(result.stdout), BOUNDS)
                else:
                    self.assertEqual(result.stdout, "")
                    self.assertNotIn("private-material", result.stderr)
            path.unlink()
            with self.assertRaises(OSError):
                RENDERER.read_resources(path)

    def test_cert_manager_changes_only_controller_resources(self):
        rendered = list(yaml.safe_load_all(RENDERER.render_cert_manager(CERT_MANIFEST, json.dumps(BOUNDS))))
        resource = rendered[0]["spec"]["template"]["spec"]["containers"][0].pop("resources")
        self.assertEqual(resource, BOUNDS)
        self.assertEqual(rendered, list(yaml.safe_load_all(CERT_MANIFEST)))
        for template in (CERT_MANIFEST.replace("  name: cert-manager\n", "  name: other\n"),
                         CERT_MANIFEST + "\n---\n" + CERT_MANIFEST,
                         CERT_MANIFEST.replace("        - name: cert-manager-controller", "        - name: other"),
                         RENDERER.render_cert_manager(CERT_MANIFEST, json.dumps(BOUNDS))):
            with self.subTest(template=template), self.assertRaises(ValueError):
                RENDERER.render_cert_manager(template, json.dumps(BOUNDS))
        with self.assertRaises(ValueError):
            RENDERER.render_cert_manager(CERT_MANIFEST, '{}')

    def test_webhook_render_preserves_other_objects_and_rejects_drift(self):
        render = RENDERER.render_cert_manager_webhook
        rendered = list(yaml.safe_load_all(render(CERT_MANIFEST, json.dumps(WEBHOOK_BOUNDS))))
        resources = rendered[1]["spec"]["template"]["spec"]["containers"][0].pop("resources")
        self.assertEqual(resources, WEBHOOK_BOUNDS)
        self.assertEqual(rendered, list(yaml.safe_load_all(CERT_MANIFEST)))
        for template in (CERT_MANIFEST.replace("  name: cert-manager-webhook\n", "  name: other\n"),
                         CERT_MANIFEST + "\n---\n" + CERT_MANIFEST,
                         CERT_MANIFEST.replace("        - name: cert-manager-webhook", "        - name: other"),
                         render(CERT_MANIFEST, json.dumps(WEBHOOK_BOUNDS))):
            with self.subTest(template=template), self.assertRaises(ValueError):
                render(template, json.dumps(WEBHOOK_BOUNDS))
        with self.assertRaises(ValueError):
            render(CERT_MANIFEST, '{}')
        with self.assertRaises(ValueError):
            RENDERER.render_cert_manager_deployment(CERT_MANIFEST, json.dumps(BOUNDS), "unknown")

    def test_cainjector_render_preserves_other_objects_and_rejects_drift(self):
        render = RENDERER.render_cert_manager_cainjector
        rendered = list(yaml.safe_load_all(render(CERT_MANIFEST, json.dumps(CAINJECTOR_BOUNDS))))
        resources = rendered[2]["spec"]["template"]["spec"]["containers"][0].pop("resources")
        self.assertEqual(resources, CAINJECTOR_BOUNDS)
        self.assertEqual(rendered, list(yaml.safe_load_all(CERT_MANIFEST)))
        for template in (CERT_MANIFEST.replace("  name: cert-manager-cainjector\n", "  name: other\n"),
                         CERT_MANIFEST + "\n---\n" + CERT_MANIFEST,
                         CERT_MANIFEST.replace("        - name: cert-manager-cainjector", "        - name: other"),
                         render(CERT_MANIFEST, json.dumps(CAINJECTOR_BOUNDS))):
            with self.subTest(template=template), self.assertRaises(ValueError):
                render(template, json.dumps(CAINJECTOR_BOUNDS))
        with self.assertRaises(ValueError):
            render(CERT_MANIFEST, '{}')
        # Final component failure must not emit partially bounded cert-manager YAML.
        with tempfile.TemporaryDirectory() as temp:
            path = pathlib.Path(temp) / "manifest.yaml"
            path.write_text(CERT_MANIFEST.replace("        - name: cert-manager-cainjector", "        - name: other"))
            result = subprocess.run([sys.executable, str(CLUSTER / "render-system-upgrade.py"),
                                     "cert-manager-manifest", str(path), json.dumps(CERT_BOUNDS),
                                     json.dumps(WEBHOOK_BOUNDS), json.dumps(CAINJECTOR_BOUNDS)], capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, "")

    def test_longhorn_render_preserves_other_fields_and_requires_both_bounds(self):
        render = RENDERER.render_longhorn_manager
        rendered = list(yaml.safe_load_all(render(LONGHORN_MANIFEST, json.dumps(MANAGER_BOUNDS), json.dumps(PREPULL_BOUNDS))))
        containers = rendered[0]["spec"]["template"]["spec"]["containers"]
        self.assertEqual(containers[0].pop("resources"), MANAGER_BOUNDS)
        self.assertEqual(containers[1].pop("resources"), PREPULL_BOUNDS)
        self.assertEqual(rendered, list(yaml.safe_load_all(LONGHORN_MANIFEST)))
        for template in (LONGHORN_MANIFEST.replace("kind: DaemonSet", "kind: Deployment"),
                         LONGHORN_MANIFEST.replace("  namespace: longhorn-system", "  namespace: other"),
                         LONGHORN_MANIFEST.replace("  name: longhorn-manager\n", "  name: other\n"),
                         LONGHORN_MANIFEST.replace("      - name: longhorn-manager", "      - name: other"),
                         LONGHORN_MANIFEST.replace("      - name: pre-pull-share-manager-image", "      - name: other"),
                         LONGHORN_MANIFEST + "\n---\n" + LONGHORN_MANIFEST,
                         render(LONGHORN_MANIFEST, json.dumps(MANAGER_BOUNDS), json.dumps(PREPULL_BOUNDS))):
            with self.subTest(template=template), self.assertRaises(ValueError):
                render(template, json.dumps(MANAGER_BOUNDS), json.dumps(PREPULL_BOUNDS))
        for manager, prepull in (("{}", json.dumps(PREPULL_BOUNDS)), (json.dumps(MANAGER_BOUNDS), "{}")):
            with self.assertRaises(ValueError):
                render(LONGHORN_MANIFEST, manager, prepull)

    def test_longhorn_ui_render_preserves_other_objects_and_rejects_drift(self):
        render = RENDERER.render_longhorn_ui
        rendered = list(yaml.safe_load_all(render(LONGHORN_MANIFEST, json.dumps(UI_BOUNDS))))
        resources = rendered[2]["spec"]["template"]["spec"]["containers"][0].pop("resources")
        self.assertEqual(resources, UI_BOUNDS)
        self.assertEqual(rendered, list(yaml.safe_load_all(LONGHORN_MANIFEST)))
        for template in (LONGHORN_MANIFEST.replace("kind: Deployment", "kind: DaemonSet"),
                         LONGHORN_MANIFEST.replace("  name: longhorn-ui\n", "  name: other\n"),
                         LONGHORN_MANIFEST.replace("  namespace: longhorn-system", "  namespace: other"),
                         LONGHORN_MANIFEST.replace("      - name: longhorn-ui", "      - name: other"),
                         LONGHORN_MANIFEST.replace("      - name: longhorn-ui", "      - name: longhorn-ui\n      - name: longhorn-ui"),
                         LONGHORN_MANIFEST + "\n---\n" + LONGHORN_MANIFEST,
                         render(LONGHORN_MANIFEST, json.dumps(UI_BOUNDS))):
            with self.subTest(template=template), self.assertRaises(ValueError):
                render(template, json.dumps(UI_BOUNDS))
        with self.assertRaises(ValueError):
            render(LONGHORN_MANIFEST, '{}')

    def test_longhorn_driver_preserves_objects_and_requires_both_bounds(self):
        render = RENDERER.render_longhorn_driver
        driver, wait = json.dumps(DRIVER_BOUNDS), json.dumps(WAIT_BOUNDS)
        rendered = list(yaml.safe_load_all(render(LONGHORN_MANIFEST, driver, wait)))
        spec = rendered[3]["spec"]["template"]["spec"]
        self.assertEqual(spec["containers"][0].pop("resources"), DRIVER_BOUNDS)
        self.assertEqual(spec["initContainers"][0].pop("resources"), WAIT_BOUNDS)
        self.assertEqual(rendered, list(yaml.safe_load_all(LONGHORN_MANIFEST)))
        for template in (LONGHORN_MANIFEST.replace("kind: Deployment", "kind: DaemonSet"),
                         LONGHORN_MANIFEST.replace("  name: longhorn-driver-deployer\n", "  name: other\n"),
                         LONGHORN_MANIFEST.replace("  namespace: longhorn-system", "  namespace: other"),
                         LONGHORN_MANIFEST.replace("        - name: longhorn-driver-deployer", "        - name: other"),
                         LONGHORN_MANIFEST.replace("        - name: wait-longhorn-manager", "        - name: other"),
                         LONGHORN_MANIFEST.replace("        - name: wait-longhorn-manager", "        - name: wait-longhorn-manager\n        - name: wait-longhorn-manager"),
                         LONGHORN_MANIFEST.replace("        - name: longhorn-driver-deployer", "        - name: longhorn-driver-deployer\n        - name: longhorn-driver-deployer"),
                         LONGHORN_MANIFEST + "\n---\n" + LONGHORN_MANIFEST,
                         render(LONGHORN_MANIFEST, driver, wait)):
            with self.subTest(template=template), self.assertRaises(ValueError):
                render(template, driver, wait)
        for main, init in (("{}", wait), (driver, "{}")):
            with self.assertRaises(ValueError):
                render(LONGHORN_MANIFEST, main, init)

    def test_longhorn_cli_never_emits_partially_bounded_manifest(self):
        with tempfile.TemporaryDirectory() as temp:
            path = pathlib.Path(temp) / "manifest.yaml"
            for mode in ("valid", "missing prepull", "invalid prepull", "missing UI", "invalid UI", "missing driver", "invalid driver", "missing wait", "invalid wait", "legacy CLI", "legacy UI CLI", "missing wait argument"):
                path.write_text(LONGHORN_MANIFEST.replace("      - name: pre-pull-share-manager-image", "      - name: other") if mode == "missing prepull" else LONGHORN_MANIFEST)
                if mode == "missing UI":
                    path.write_text(LONGHORN_MANIFEST.replace("      - name: longhorn-ui", "      - name: other"))
                for role, name in (("driver", "longhorn-driver-deployer"), ("wait", "wait-longhorn-manager")):
                    if mode == "missing " + role:
                        path.write_text(LONGHORN_MANIFEST.replace("        - name: " + name, "        - name: other"))
                command = [sys.executable, str(CLUSTER / "render-system-upgrade.py"),
                           "longhorn-manifest", str(path), json.dumps(MANAGER_BOUNDS),
                           "{}" if mode == "invalid prepull" else json.dumps(PREPULL_BOUNDS),
                           "{}" if mode == "invalid UI" else json.dumps(UI_BOUNDS),
                           "{}" if mode == "invalid driver" else json.dumps(DRIVER_BOUNDS),
                           "{}" if mode == "invalid wait" else json.dumps(WAIT_BOUNDS)]
                if mode == "legacy CLI":
                    command = command[:6]
                    command[2] = "longhorn-manager-manifest"
                if mode == "legacy UI CLI": command = command[:7]
                if mode == "missing wait argument": command = command[:-1]
                result = subprocess.run(command, capture_output=True, text=True)
                if mode == "valid":
                    self.assertEqual(result.returncode, 0, result.stderr)
                    containers = list(yaml.safe_load_all(result.stdout))[0]["spec"]["template"]["spec"]["containers"]
                    self.assertEqual([c["resources"] for c in containers], [MANAGER_BOUNDS, PREPULL_BOUNDS])
                    self.assertEqual(list(yaml.safe_load_all(result.stdout))[2]["spec"]["template"]["spec"]["containers"][0]["resources"], UI_BOUNDS)
                    spec = list(yaml.safe_load_all(result.stdout))[3]["spec"]["template"]["spec"]
                    self.assertEqual(spec["containers"][0]["resources"], DRIVER_BOUNDS)
                    self.assertEqual(spec["initContainers"][0]["resources"], WAIT_BOUNDS)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(result.stdout, "")

    def test_workflow_preflight_precedes_mutation(self):
        script = (CLUSTER / "cluster-node-workflow.sh").read_text()
        self.assertIn('"${script_dir}/apply-pinned-dependencies.sh" "${upgrade_resources}" "${cert_resources}" "${webhook_resources}" "${cainjector_resources}" "${manager_resources}" "${prepull_resources}" "${ui_resources}" "${driver_resources}" "${wait_resources}" "${instance_resources}"', script)
        for prefix in ('upgrade_resources="', 'cert_resources="', 'webhook_resources="', 'cainjector_resources="', 'manager_resources="', 'prepull_resources="', 'ui_resources="', 'driver_resources="', 'wait_resources="', 'instance_resources="'):
            assignment = next(line for line in script.splitlines() if line.startswith(prefix))
            self.assertLess(script.index(assignment), script.index('install -d -m 0700'))
            with tempfile.TemporaryDirectory() as temp:
                result = subprocess.run(["bash", "-c", 'set -euo pipefail\nscript_dir="$TEST_CLUSTER"\nrepo_root="$TEST_ROOT"\n' + assignment + '\nprintf reached-mutation'],
                                        env=dict(os.environ, TEST_CLUSTER=str(CLUSTER), TEST_ROOT=temp), capture_output=True, text=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_actual_apply_path_requires_frozen_bounds_and_checksum(self):
        for component in ("system-upgrade-controller", "cert-manager", "cert-manager-webhook", "cert-manager-cainjector", "longhorn-manager", "pre-pull-share-manager-image", "longhorn-ui", "longhorn-driver-deployer", "wait-longhorn-manager"):
            self.check_apply_path(component)

    def test_instance_policy_installation_gate(self):
        self.check_apply_path("instance-manager")

    def test_first_host_instance_admission(self):
        self.check_apply_path("instance-manager", fresh=True)

    def check_apply_path(self, component, fresh=False):
        dependency = "longhorn" if component in ("longhorn-manager", "pre-pull-share-manager-image", "longhorn-ui", "longhorn-driver-deployer", "wait-longhorn-manager", "instance-manager") else ("system-upgrade-controller" if component == "system-upgrade-controller" else "cert-manager")
        modes = ("valid", "canonical rewrite", "missing", "invalid", "caller drift", "download drift", "removed during download", "bad checksum", "template drift", "other missing", "other download drift", "UI download drift", "driver download drift", "wait download drift", "legacy caller", "legacy six-source caller", "legacy seven-source caller", "legacy eight-source caller", "legacy nine-source caller", "instance download drift")
        if component == "instance-manager":
            modes += ("policy failure", "probe delayed", "probe unbounded", "probe error", "probe malformed", "probe mismatch", "instance drift after policy", "instance drift after probe")
        if fresh:
            modes = ("valid", "access denied", "label drift", "probe error", "instance drift after probe")
        for mode in modes:
            with self.subTest(component=component, mode=mode), tempfile.TemporaryDirectory() as temp:
                root = pathlib.Path(temp)
                cluster = root / "Data/Engine/K3s/cluster"
                cluster.mkdir(parents=True)
                for name in ("apply-pinned-dependencies.sh", "render-system-upgrade.py", "render-longhorn-instance-manager.py"):
                    (cluster / name).write_text((CLUSTER / name).read_text())
                deploy = root / "Engine/Deploy"
                deploy.mkdir(parents=True)
                upgrade_source = deploy / "system-upgrade-resources.json"
                cert_source = deploy / "cert-manager-controller-resources.json"
                upgrade_source.write_text(json.dumps(BOUNDS))
                cert_source.write_text(json.dumps(CERT_BOUNDS))
                webhook_source = deploy / "cert-manager-webhook-resources.json"
                webhook_source.write_text(json.dumps(WEBHOOK_BOUNDS))
                cainjector_source = deploy / "cert-manager-cainjector-resources.json"
                cainjector_source.write_text(json.dumps(CAINJECTOR_BOUNDS))
                manager_source = deploy / "longhorn-manager-resources.json"
                manager_source.write_text(json.dumps(MANAGER_BOUNDS))
                prepull_source = deploy / "longhorn-pre-pull-resources.json"
                prepull_source.write_text(json.dumps(PREPULL_BOUNDS))
                ui_source = deploy / "longhorn-ui-resources.json"
                ui_source.write_text(json.dumps(UI_BOUNDS))
                driver_source = deploy / "longhorn-driver-deployer-resources.json"
                driver_source.write_text(json.dumps(DRIVER_BOUNDS))
                wait_source = deploy / "longhorn-driver-wait-resources.json"
                wait_source.write_text(json.dumps(WAIT_BOUNDS))
                instance_source = deploy / "longhorn-instance-manager-resources.json"
                instance_source.write_text(json.dumps(INSTANCE_BOUNDS))
                sources = {"instance-manager": instance_source, "system-upgrade-controller": upgrade_source, "cert-manager": cert_source, "cert-manager-webhook": webhook_source, "cert-manager-cainjector": cainjector_source, "longhorn-manager": manager_source, "pre-pull-share-manager-image": prepull_source, "longhorn-ui": ui_source, "longhorn-driver-deployer": driver_source, "wait-longhorn-manager": wait_source}
                source = sources[component]
                other_source = cert_source if component == "cert-manager-webhook" else webhook_source
                template = LONGHORN_MANIFEST if dependency == "longhorn" else (CERT_MANIFEST if dependency == "cert-manager" else MANIFEST)
                payload = template
                if mode == "template drift":
                    payload = template.replace(f"  name: {component}\n", "  name: other\n") if dependency == "cert-manager" else template.replace("name:", "renamed:")
                if mode == "label drift":
                    payload = template.replace("app: longhorn-manager", "app: renamed")
                manifest = root / "manifest.yaml"
                manifest.write_text(payload)
                digest = hashlib.sha256(payload.encode()).hexdigest() if mode != "bad checksum" else "0" * 64
                (cluster / "dependencies.lock").write_text(f"{dependency}|test-version|https://example.invalid/pinned|{digest}\n")
                binaries = root / "bin"
                binaries.mkdir()
                curl = binaries / "curl"
                curl.write_text('''#!/usr/bin/env python3
import json,os,pathlib,sys
args=sys.argv[1:]
pathlib.Path(os.environ['TEST_DOWNLOAD']).touch()
pathlib.Path(args[args.index('-o')+1]).write_bytes(pathlib.Path(os.environ['TEST_MANIFEST']).read_bytes())
p=pathlib.Path(os.environ['TEST_SOURCE'])
mode=os.environ['TEST_MODE']
if mode=='download drift':
 v=json.loads(p.read_text());v['limits']['memory']='256Mi';p.write_text(json.dumps(v))
if mode=='removed during download': p.unlink()
if mode=='canonical rewrite': p.write_text(json.dumps(json.loads(p.read_text()),sort_keys=True,indent=4))
if mode=='other download drift': pathlib.Path(os.environ['TEST_OTHER_SOURCE']).write_text('{}')
if mode=='UI download drift': pathlib.Path(os.environ['TEST_UI_SOURCE']).write_text('{}')
if mode=='driver download drift': pathlib.Path(os.environ['TEST_DRIVER_SOURCE']).write_text('{}')
if mode=='wait download drift': pathlib.Path(os.environ['TEST_WAIT_SOURCE']).write_text('{}')
if mode=='instance download drift': pathlib.Path(os.environ['TEST_INSTANCE_SOURCE']).write_text('{}')
''')
                kubectl = binaries / "kubectl"
                kubectl.write_text('''#!/usr/bin/env python3
import json,os,pathlib,sys
args=sys.argv[1:]
with open(os.environ['TEST_CALLS'],'a') as stream: stream.write(' '.join(args)+'\\n')
mode=os.environ['TEST_MODE']
source=pathlib.Path(os.environ['TEST_INSTANCE_SOURCE'])
fresh=bool(os.environ.get('BOREALIS_FIRST_HOST_ALLOCATION'))
access=source.parent/'prerequisites'
if args[0]=='apply':
 data=pathlib.Path(args[args.index('-f')+1]).read_bytes()
 if 'instance-policy.json' in args[-1]:
  if mode=='policy failure': sys.exit(1)
  pathlib.Path(os.environ['TEST_POLICY']).write_bytes(data)
  if mode=='instance drift after policy': source.write_text('{}')
 elif fresh and args[1:3]==['-l','app!=longhorn-manager']:
  if mode=='access denied': sys.exit(1)
  access.write_bytes(data)
 else:
  if fresh:
   assert args[1:3]==['-l','app=longhorn-manager']
   assert data==access.read_bytes()
  pathlib.Path(os.environ['TEST_APPLIED']).write_bytes(data)
elif 'create' in args:
 if fresh and not access.exists(): sys.exit(1)
 assert '--dry-run=server' in args
 assert '--as=system:serviceaccount:longhorn-system:longhorn-service-account' in args
 assert '--request-timeout=5s' in args
 assert pathlib.Path(os.environ['TEST_POLICY']).exists()
 count=pathlib.Path(os.environ['TEST_PROBES'])
 n=int(count.read_text())+1 if count.exists() else 1
 count.write_text(str(n))
 if mode=='probe error': sys.exit(1)
 if mode=='probe malformed': print('{}');sys.exit(0)
 pod=json.loads(pathlib.Path(args[args.index('-f')+1]).read_text())
 if mode!='probe unbounded' and not (mode=='probe delayed' and n==1):
  bounds=json.loads(source.read_text())
  bounds['requests']['cpu']='1m'
  pod['spec']['containers'][0]['resources']=bounds
 if mode=='probe mismatch': pod['spec']['containers'][0]['resources']['limits']['memory']='81Mi'
 if mode=='instance drift after probe': source.write_text('{}')
 print(json.dumps(pod))
''')
                sleep = binaries / "sleep"
                sleep.write_text("#!/bin/sh\nexit 0\n")
                sleep.chmod(0o755)
                curl.chmod(0o755)
                kubectl.chmod(0o755)
                if mode == "missing": source.unlink()
                if mode == "invalid": source.write_text('{}')
                if mode == "other missing": other_source.unlink()
                calls, applied = root / "calls", root / "applied.yaml"
                command = ["bash", str(cluster / "apply-pinned-dependencies.sh")]
                command.extend(RENDERER.resources(json.dumps(bounds)) for bounds in (BOUNDS, CERT_BOUNDS, WEBHOOK_BOUNDS, CAINJECTOR_BOUNDS, MANAGER_BOUNDS, PREPULL_BOUNDS, UI_BOUNDS, DRIVER_BOUNDS, WAIT_BOUNDS))
                command.append(json.dumps(INSTANCE_BOUNDS, sort_keys=True, separators=(",", ":")))
                if mode == "caller drift": command[{"system-upgrade-controller": 2, "cert-manager": 3, "cert-manager-webhook": 4, "cert-manager-cainjector": 5, "longhorn-manager": 6, "pre-pull-share-manager-image": 7, "longhorn-ui": 8, "longhorn-driver-deployer": 9, "wait-longhorn-manager": 10, "instance-manager": 11}[component]] = '{}'
                if mode == "canonical rewrite": command = command[:2]  # Standalone entrypoint snapshots all files.
                if mode == "legacy caller": command = command[:6]
                if mode == "legacy six-source caller": command = command[:8]  # UI evidence cannot be omitted.
                if mode == "legacy seven-source caller": command = command[:9]
                if mode == "legacy eight-source caller": command = command[:10]
                if mode == "legacy nine-source caller": command = command[:11]
                env = dict(os.environ, PATH=str(binaries) + os.pathsep + os.environ["PATH"], BOREALIS_KUBECTL_BIN=str(kubectl),
                           TEST_INSTANCE_SOURCE=str(instance_source), TEST_POLICY=str(root / "policy.json"), TEST_PROBES=str(root / "probes"), TEST_DOWNLOAD=str(root / "downloaded"), TEST_MANIFEST=str(manifest), TEST_SOURCE=str(source), TEST_OTHER_SOURCE=str(other_source), TEST_UI_SOURCE=str(ui_source), TEST_DRIVER_SOURCE=str(driver_source), TEST_WAIT_SOURCE=str(wait_source), TEST_MODE=mode, TEST_CALLS=str(calls), TEST_APPLIED=str(applied))
                if fresh:
                    env["BOREALIS_FIRST_HOST_ALLOCATION"] = "f" * 64
                else:
                    env.pop("BOREALIS_FIRST_HOST_ALLOCATION", None)
                result = subprocess.run(command, env=env, capture_output=True, text=True)
                valid = mode in ("valid", "canonical rewrite", "probe delayed")
                self.assertEqual(result.returncode == 0, valid, result.stderr)
                if valid:
                    docs = list(yaml.safe_load_all(applied.read_text()))
                    expected = ((0, 0, CERT_BOUNDS), (1, 0, WEBHOOK_BOUNDS), (2, 0, CAINJECTOR_BOUNDS)) if dependency == "cert-manager" else (((0, 0, MANAGER_BOUNDS), (0, 1, PREPULL_BOUNDS), (2, 0, UI_BOUNDS), (3, 0, DRIVER_BOUNDS)) if dependency == "longhorn" else ((1, 0, BOUNDS),))
                    for index, container_index, bounds in expected:
                        container = docs[index]["spec"]["template"]["spec"]["containers"][container_index]
                        self.assertEqual(container.pop("resources"), bounds)
                    if dependency == "longhorn":
                        self.assertEqual(docs[3]["spec"]["template"]["spec"]["initContainers"][0].pop("resources"), WAIT_BOUNDS)
                    self.assertEqual(docs, list(yaml.safe_load_all(template)))
                    self.assertEqual(calls.read_text().count('apply '), 2 + int(fresh) if dependency == 'longhorn' else 1)
                    if dependency == "longhorn":
                        entries = calls.read_text().splitlines()
                        self.assertTrue(entries[0].startswith('apply --server-side --field-manager=borealis-cluster-bootstrap -f '))
                        probe_index = next(i for i, line in enumerate(entries) if 'create --dry-run=server' in line)
                        if fresh:
                            self.assertTrue(entries[1].startswith('apply -l app!=longhorn-manager -f '))
                            self.assertLess(1, probe_index)
                        prefix = 'apply -l app=longhorn-manager -f ' if fresh else 'apply -f '
                        manifest_index = next(i for i, line in enumerate(entries) if line.startswith(prefix))
                        self.assertLess(probe_index, manifest_index)
                        policy = json.loads((root / 'policy.json').read_text())
                        self.assertEqual([item['kind'] for item in policy['items']], ['MutatingAdmissionPolicy', 'MutatingAdmissionPolicyBinding'])
                        self.assertIn('"memory": "80Mi"', policy['items'][0]['spec']['mutations'][0]['jsonPatch']['expression'])
                        self.assertEqual((root / 'probes').read_text(), '2' if mode == 'probe delayed' else '1')
                else:
                    gate_failure = mode.startswith("probe ") or mode.startswith("instance drift after") or mode in ("policy failure", "access denied")
                    if gate_failure:
                        self.assertTrue(calls.exists(), result.stderr)
                        self.assertNotIn('apply -f ', calls.read_text())
                        self.assertNotIn('apply -l app=longhorn-manager', calls.read_text())
                        if mode == "access denied":
                            self.assertNotIn('create --dry-run', calls.read_text())
                        if mode in ("probe unbounded", "probe error", "probe malformed", "probe mismatch"):
                            self.assertEqual((root / 'probes').read_text(), '15')
                    else:
                        self.assertFalse(calls.exists(), result.stderr)
                    self.assertFalse(applied.exists())
                    if mode in ("missing", "invalid", "caller drift", "other missing", "legacy caller", "legacy six-source caller", "legacy seven-source caller", "legacy eight-source caller", "legacy nine-source caller"):
                        self.assertFalse((root / "downloaded").exists())
