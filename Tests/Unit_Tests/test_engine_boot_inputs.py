import base64
from dataclasses import replace
import hashlib
import io
import json
import os
from pathlib import Path
import sys
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "tools"))
import engine_boot_inputs as boot
from engine_input_plan import digest, InputPlan, Root
from engine_transfer_probe import (Delivery, Transfer, bind_parts, boot_scope, delivery_descriptor,
                                   offer_boot, receive, receive_boot, receive_delivery)
sys.path.pop(0)

ROOT = Root("owner/project", "qualification", "2026.12.1-rc.1", "a" * 40, "b" * 40)


def fixture_root(repo, files):
    git = boot.bootstrap.git
    repo.mkdir()
    git(repo, "init", "--quiet")
    for path, data in files.items():
        (repo / path).parent.mkdir(parents=True, exist_ok=True)
        (repo / path).write_bytes(data)
    git(repo, "add", ".")
    git(repo, "-c", "user.name=fixture", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture")
    return replace(ROOT, revision=git(repo, "rev-parse", "HEAD"), tree=git(repo, "rev-parse", "HEAD^{tree}"))


class BootInputs(unittest.TestCase):
    @staticmethod
    def image(**runtime):
        blobs = {}

        def store(kind, raw):
            data = json.dumps(raw).encode() if isinstance(raw, dict) else raw
            key = "sha256:" + hashlib.sha256(data).hexdigest()
            blobs[key] = data
            return dict(mediaType="application/vnd.oci.image." + kind, digest=key, size=len(data))

        layer = store("layer.v1.tar", b"layer")
        config = store("config.v1+json", dict(config=runtime, os="linux", architecture="amd64",
                                              rootfs={"diff_ids": [layer["digest"]]}))
        manifest = store("manifest.v1+json", dict(schemaVersion=2,
                         mediaType="application/vnd.oci.image.manifest.v1+json", config=config, layers=[layer]))
        index = store("index.v1+json", dict(schemaVersion=2, mediaType="application/vnd.oci.image.index.v1+json",
                      manifests=[dict(manifest, platform={"os": "linux", "architecture": "amd64"})]))
        return blobs, index, manifest, config, layer

    def test_oci_inputs(self):
        blobs, index, manifest, config, layer = self.image(Labels={"org.opencontainers.image.version": "19.0"})
        name = "ghcr.io/cloudnative-pg/postgresql"
        ref = name + ":19.0-system-trixie"
        actual = name + "@" + index["digest"]

        def read(key):
            return blobs[key.split("@")[1]]

        args = [ref, actual, manifest["digest"], config["digest"]]
        self.assertEqual(boot.resolve_operand(*args, read), (digest(b"layer"),))
        for i in range(4):
            bad = args.copy()
            bad[i] = "foreign"
            with self.assertRaises(ValueError):
                boot.resolve_operand(*bad, read)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            folder = root / "blobs/sha256"
            folder.mkdir(parents=True)
            for key, data in blobs.items():
                (folder / key[7:]).write_bytes(data)
            self.assertEqual(boot.verified_node_base(root, manifest["digest"]), (layer["digest"],))
            (folder / layer["digest"][7:]).write_bytes(b"wrong")
            with self.assertRaises(ValueError):
                boot.verified_node_base(root, manifest["digest"])

    def test_common_producers(self):
        pg, index, manifest, config, _ = self.image(Labels={"org.opencontainers.image.version": "19.0"})
        node, base, platform, runtime, _ = self.image(Env=["NODE_VERSION=22.24.0"])
        docs = {**pg, **node}
        pins = dict(
            postgres=dict(image="ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie@" + index["digest"],
                          amd64=manifest["digest"], config=config["digest"]),
            webui=dict(image="docker.io/library/node:22-alpine@" + base["digest"],
                       amd64=platform["digest"], config=runtime["digest"]))

        def read(ref):
            repo, key = ref.split("@")
            self.assertNotIn(":", repo)  # no tag lookup
            return docs[key]

        repo = Path(__file__).resolve().parents[2]
        dockerfile = boot.WEB + "/Dockerfile"
        build = "Data/Engine/Containers/build-manifest.json"
        lock = boot.WEB + "/data/web-interface/package-lock.json"
        archive = b"offline-dependency"
        expected = hashlib.sha512(archive).digest()
        entry = {"integrity": "sha512-" + base64.b64encode(expected).decode()}
        packages = {"": {}, "node_modules/one": entry, "node_modules/two": entry,
                    "node_modules/other": {"os": ["darwin"], "optional": True}}
        locked = json.dumps({"lockfileVersion": 3, "packages": packages}).encode()
        files = {dockerfile: (repo / dockerfile).read_bytes(), build: (repo / build).read_bytes(), lock: locked,
                 boot.INITIAL_IMAGES: json.dumps(pins).encode(),
                 boot.QUORUM_OVERLAY: (repo / boot.QUORUM_OVERLAY).read_bytes()}
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp).resolve()
            src, layout = work / "repo", work / "node"
            root = fixture_root(src, files)
            dev = replace(root, channel="development", release="dev-" + "1" * 64)
            blobs = layout / "blobs/sha256"
            blobs.mkdir(parents=True)
            (layout / "oci-layout").write_text('{"imageLayoutVersion":"1.0.0"}')
            (layout / "index.json").write_text(json.dumps(dict(schemaVersion=2, manifests=[platform])))
            for key, data in node.items():
                (blobs / key[7:]).write_bytes(data)
            npm = work / digest(files[lock]).sha256
            key = expected.hex()
            cached = npm / "_cacache/content-v2/sha512" / key[:2] / key[2:4] / key[4:]
            cached.parent.mkdir(parents=True)
            cached.write_bytes(archive)
            self.assertEqual(boot.verify_npm_seed(locked, npm), 1)
            release, buildx = boot.webui_command(src, root, read, layout, npm, work / "public", release_builder="fixture")
            private, buildctl = boot.webui_command(src, dev, read, layout, npm, work / "private")
            # A real package starts from the frozen private source, before
            # the generation digest exists. No source ref in the input repo.
            from build_engine_development import freeze_revision
            snapshot = work / "snapshot"
            freeze_revision(src, root.revision, snapshot)
            documents = work / "documents"
            documents.mkdir()
            for key, data in docs.items():
                (documents / key[7:]).write_bytes(data)
            variant = boot.private_webui_command(snapshot, dev.repository, root.revision, work, work, work / "variant")
            self.assertEqual((work / "variant/Dockerfile").read_bytes(), private.dockerfile)
            self.assertIn("context:borealis-node-base=oci-layout://node@" + private.web_manifest, variant)
            with self.assertRaises((ValueError, OSError, subprocess.CalledProcessError)):
                boot.private_webui_command(src, dev.repository, root.revision, work, work, work / "unfrozen")
            (documents / platform["digest"][7:]).write_bytes(b"{}")
            with self.assertRaises((ValueError, KeyError)):
                boot.private_webui_command(snapshot, dev.repository, root.revision, work, work, work / "changed")

            self.assertEqual(replace(private, root=root), release)
            self.assertEqual(release.operand, pins["postgres"]["image"])
            self.assertEqual(release.acquisition, "ghcr.io/cloudnative-pg/postgresql@" + index["digest"])
            media = InputPlan(root, (), (), (), (), (), ((boot.INITIAL_IMAGES, digest(files[boot.INITIAL_IMAGES])),),
                              (), ("source-postgresql-runtime",))
            content = digest(b"mocked archive")
            proof = dict(reference=release.acquisition, index_digest=index["digest"], manifest_digest=manifest["digest"],
                         config_digest=config["digest"], archive_bytes=content.size, archive_sha256=content.sha256,
                         layers=[dict(digest="sha256:" + release.operand_layers[0].sha256, blob_bytes=5)])
            extended = boot.with_operand(media, release, proof)
            self.assertEqual(extended.objects, ((boot.OPERAND_ARCHIVE, content),))
            self.assertEqual(media.objects, ())
            with self.assertRaisesRegex(ValueError, "private controller"):
                boot.protected_controller(src, root)
            raw = boot.protected_controller(src, dev)
            self.assertEqual(raw, files[boot.QUORUM_OVERLAY])
            role, binding = json.loads(raw)["items"]
            def allowed(ns="borealis", account="borealis-cluster-controller", subject_ns="borealis",
                        resource="failoverquorums", name="borealis-postgres", verb="get", group="postgresql.cnpg.io"):
                subject = dict(kind="ServiceAccount", name=account, namespace=subject_ns)
                return (binding["kind"] == "RoleBinding" and role["kind"] == "Role"
                        and role["metadata"]["namespace"] == ns == binding["metadata"]["namespace"]
                        and binding["roleRef"]["name"] == role["metadata"]["name"]
                        and binding["roleRef"]["kind"] == role["kind"] and subject in binding["subjects"]
                        and any(verb in r["verbs"] and resource in r["resources"] and group in r["apiGroups"]
                                and name in r["resourceNames"] for r in role["rules"]))
            self.assertTrue(allowed())
            for change in [dict(ns="default"), dict(subject_ns="default"), dict(name="other"), dict(name=""),
                           dict(account="site-worker"), dict(account="default"), dict(resource="secrets"),
                           dict(group=""), dict(resource="failoverquorums/status"),
                           *(dict(verb=v) for v in ("list", "watch", "create", "delete", "update", "patch", "*"))]:
                self.assertFalse(allowed(**change), change)
            for before, after in [(b'"Role"', b'"ClusterRole"'), (b'"get"', b'"get","watch"'),
                                  (b'"borealis-postgres"', b'"*"'), (b'"borealis"', b'"default"')]:
                with patch.object(boot, "source_bytes", return_value=raw.replace(before, after)):
                    with self.assertRaisesRegex(ValueError, "quorum overlay"):
                        boot.protected_controller(src, dev)
            private_media = work / "candidate"
            private_media.mkdir()
            operand = work / boot.OPERAND_ARCHIVE
            operand.write_bytes(b"mocked archive")
            with patch.object(boot, "verify_host_inputs", return_value=()) as verified:
                plan, _, overlay = boot.protected_boot_plan(src, replace(media, root=dev), private, proof, private_media, "noble", operand=operand)
                self.assertEqual((plan, overlay), boot.protected_destination(src, replace(media, root=dev), private, proof))
                self.assertEqual(dict(plan.objects)[boot.QUORUM_OVERLAY], digest(overlay))
                self.assertEqual(dict(plan.objects)[boot.OPERAND_ARCHIVE], content)
                verified.assert_called_once()
                link = work / "link"
                link.symlink_to(work, target_is_directory=True)
                for path in (private_media / boot.OPERAND_ARCHIVE, link / boot.OPERAND_ARCHIVE, work / "other"):
                    with self.assertRaisesRegex(ValueError, "redirected or embedded"):
                        boot.protected_boot_plan(src, replace(media, root=dev), private, proof,
                                                 private_media, "noble", operand=path)
                operand.write_bytes(b"broken archive")
                with self.assertRaisesRegex(ValueError, "local operand"):
                    boot.protected_boot_plan(src, replace(media, root=dev), private, proof, private_media, "noble", operand=operand)
            for changed in (dict(manifest_digest=config["digest"]), dict(config_digest=index["digest"]),
                            dict(index_digest=manifest["digest"]), dict(reference=release.operand), dict(layers=[]),
                            dict(archive_bytes=1 << 31)):
                with self.assertRaises(ValueError):
                    boot.with_operand(media, release, {**proof, **changed})
            for mismatch in (extended, replace(media, root=dev), replace(media, source_inputs=())):
                with self.assertRaises(ValueError):
                    boot.with_operand(mismatch, release, proof)
            self.assertEqual(release.dockerfile.count(b"FROM borealis-node-base AS "), 3)
            self.assertNotIn(b"FROM node:", release.dockerfile)
            for command in (buildx, buildctl):
                self.assertIn("@" + platform["digest"], " ".join(command))
                self.assertIn("NPM_CONFIG_OFFLINE=true", " ".join(command))

            def refuse(identity, cache=npm, builder=None):
                with self.assertRaises(ValueError):
                    boot.webui_command(src, identity, read, layout, cache, work / "bad", release_builder=builder)
                self.assertFalse((work / "bad").exists())

            cached.write_bytes(b"corrupted-dependency")
            refuse(dev)
            cached.unlink()
            refuse(root, builder="fixture")
            real = work / "outside"
            real.write_bytes(archive)
            cached.symlink_to(real)
            refuse(dev)
            cached.unlink()
            cached.write_bytes(archive)
            for invalid in ({"integrity": "sha512-AA=="}, {"optional": True, "cpu": ["x64"]},
                            {"os": ["darwin"]}, {"cpu": ["!x64"], "optional": True}):
                bad = json.dumps({"lockfileVersion": 3, "packages": {**packages, "extra": invalid}}).encode()
                with self.assertRaises(ValueError):
                    boot.verify_npm_seed(bad, npm)
            refuse(root)
            refuse(dev, builder="fixture")
            refuse(dev, cache=work)
            (layout / "index.json").write_text(json.dumps(dict(schemaVersion=2, manifests=[manifest])))
            refuse(dev)
            (layout / "index.json").write_text(json.dumps(dict(schemaVersion=2, manifests=[platform])))
            docs[config["digest"]] += b" "
            refuse(dev)
            docs.update(pg)
            (src / dockerfile).write_bytes(b"FROM foreign")
            refuse(dev)
            for i, (path, old, new) in enumerate([
                    (dockerfile, b"node:22-alpine AS build", b"foreign AS build"),
                    (dockerfile, b"--from=build", b"--from=foreign"),
                    (boot.INITIAL_IMAGES, b"19.0-", b"19.1-"),
                    (boot.INITIAL_IMAGES, b":19.0-system-trixie", b""),
                    (boot.INITIAL_IMAGES, runtime["digest"].encode(), config["digest"].encode())]):
                trial = work / str(i)
                identity = fixture_root(trial, {**files, path: files[path].replace(old, new)})
                with self.assertRaises(ValueError):
                    boot.producer_inputs(trial, identity, read)

    def test_packages_and_planning(self):
        data = io.BytesIO()
        with tarfile.open(fileobj=data, mode="w") as archive:
            info = tarfile.TarInfo("fixture.deb")
            info.size = 3
            archive.addfile(info, io.BytesIO(b"one"))
        raw = data.getvalue()
        pin = dict(file=info.name, size=3, sha256=digest(b"one").sha256)
        boot.verify_packages(io.BytesIO(raw), [pin])
        for pins in ([], [dict(pin, file="other")], [dict(pin, sha256=digest(b"two").sha256)], [pin, pin]):
            with self.assertRaises(ValueError):
                boot.verify_packages(io.BytesIO(raw), pins)
        with self.assertRaises(ValueError):
            boot.boot_names("other")
        p = InputPlan(ROOT, (), (("job", "x"),), (), (), (), (), (), ())
        diff = boot.changed_families(p, replace(p, images=(("web", "x"),)))
        self.assertEqual(diff["images"], ("job", "web"))
        self.assertFalse(any(boot.changed_families(p, p).values()))

    def test_reproducible_web_inputs(self):
        stages = ("deps", "build", "prod")
        raw = "\n".join(f"FROM node:22-alpine AS {name}" for name in stages).encode()
        roots = dict.fromkeys(stages, "sha256:" + "a" * 64)
        old = boot.web_recipe(raw, roots, b"lock")
        self.assertNotEqual(old, boot.web_recipe(raw, roots, b"changed"))
        for changed in ({}, dict(roots, build="sha256:" + "b" * 64)):
            with self.assertRaises(ValueError):
                boot.web_recipe(raw, changed, b"lock")

    @patch("engine_transfer_probe.PART", 4)
    def test_authenticated_staging(self):
        payload = b"AAAABBBBcc"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "source-root"
            identity = fixture_root(root, {"source": payload})
            source, dest = root / "source", root / "receiver"
            dest.mkdir(mode=0o700)
            whole = Transfer(identity, "node-2", "fp", "op", 2, 1, digest(payload))
            release = InputPlan(identity, (("file", whole.content),), (), (), (), (), (), (), ())
            scope = Delivery("file", whole, 90, 120)
            tick = [100]
            clock = lambda: tick[0]
            control = [scope]
            def stage():
                return delivery_descriptor(root, release, scope, source, lambda: control[0], clock=clock)
            data, commitment = stage()
            grant = [(scope, commitment)]
            calls = []
            def read(start, end):
                calls.append(start)
                if len(calls) == 2:
                    tick[0] = 120  # authority expires between request and delivery
                part = payload[start:end+1] if len(calls) != 3 else b"X" * 4
                return 206, f"bytes {start}-{end}/10", part
            def run(approval=scope, raw=data, capacity=10, media=release):
                return receive_delivery(root, media, approval, raw, lambda: grant[0], dest, read,
                                        capacity, retries=1, clock=clock)
            control[0] = None
            with self.assertRaises(PermissionError):
                stage()
            for grant[0] in (None, (), (scope,), (scope, None)):
                with self.assertRaises(PermissionError):
                    run()
            grant[0] = scope, commitment
            with self.assertRaises(ValueError):
                run(media=replace(release, objects=(("file", digest(b"another")),)))
            with self.assertRaises(PermissionError):
                run(raw=data.replace(digest(b"AAAA").sha256.encode(), digest(b"xxxx").sha256.encode()))
            for changed in (replace(whole, target="node-3"), replace(whole, operation="other"),
                            replace(whole, attempt=2), replace(whole, fingerprint="other"),
                            replace(whole, generation=3), replace(whole, root=replace(identity, tree="d" * 40))):
                with self.assertRaises((PermissionError, ValueError)):
                    run(replace(scope, whole=changed))
            for tick[0] in (89, 120):
                with self.assertRaises(PermissionError):
                    run()
            tick[0] = 100
            self.assertFalse(calls)
            self.assertFalse(list(dest.iterdir()))
            with self.assertRaises(PermissionError):
                run()
            pending = next(dest.iterdir())
            self.assertEqual(pending.read_bytes(), b"AAAA")
            tick[0] = 125
            renewed = replace(scope, valid_from=120, expires=151)
            grant[0] = renewed, commitment
            with self.assertRaises(ValueError):
                run(renewed)  # old descriptor cannot travel under a fresh grant
            fresh, approval = delivery_descriptor(root, release, renewed, source, lambda: renewed, clock=clock)
            grant[0] = renewed, approval
            with self.assertRaises(ValueError):
                run(renewed, fresh, 5)
            self.assertEqual(run(renewed, fresh, 6), 6)
            self.assertEqual(calls, [0, 4, 4, 4, 8])
            self.assertEqual(run(renewed, fresh, 0), 0)
            self.assertEqual((dest / whole.content.sha256).read_bytes(), payload)
            grant[0] = None
            with self.assertRaises(PermissionError):
                run(renewed, fresh, 0)
            self.assertEqual(len(calls), 5)

    @patch("engine_transfer_probe.PART", 4)
    def test_receiver_restart(self):
        payload = b"AAAABBBBcc"
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            source = folder / "source"
            source.write_bytes(payload)
            whole = Transfer(ROOT, "first", "fp", "op", 2, 1, digest(payload))
            plan = bind_parts(whole, source)
            source.write_bytes(payload[::-1])
            with self.assertRaises(ValueError):
                bind_parts(whole, source)
            current = [plan]
            calls = []

            def read(a, b):
                calls.append(a)
                if len(calls) == 2:
                    raise TimeoutError
                data = payload[a:b+1] if len(calls) != 3 else b"bad!"
                return 206, f"bytes {a}-{b}/10", data

            def run(capacity, retries=0):
                return receive(plan, folder, lambda: current[0], read, capacity, retries=retries)

            with self.assertRaises(TimeoutError):
                run(10)
            self.assertEqual(run(6, 1), 6)
            self.assertEqual(calls, [0, 4, 4, 4, 8])
            target = folder / whole.content.sha256
            self.assertEqual(target.read_bytes(), payload)
            self.assertEqual(run(0), 0)
            part = folder / ("." + target.name + ".partial")
            os.link(target, part)
            target.chmod(0o600)  # interrupted after link and before publication sync
            self.assertEqual(run(0), 0)
            self.assertFalse(part.exists())
            self.assertEqual(target.stat().st_mode & 0o777, 0o400)
            self.assertEqual(len(calls), 5)
            current[0] = replace(plan, generation=3)
            with self.assertRaises(PermissionError):
                run(0)
            current[0] = plan
            target.unlink()
            part.symlink_to(source)
            with self.assertRaises(OSError):
                run(10)
            self.assertEqual(source.read_bytes(), payload[::-1])

    @unittest.skipUnless(sys.platform == "linux", "requires Linux peer credentials")
    @patch("engine_transfer_probe.PART", 4)
    def test_bound_first_boot_processes(self):
        import multiprocessing
        import socket
        import time

        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp).resolve()
            src, dst = folder / "source", folder / "receiver"
            dst.mkdir(mode=0o700)
            payloads = {boot.OPERAND_ARCHIVE: b"AAAABBBBc", boot.QUORUM_OVERLAY: b"rbac", "catalog": b"engine", "image": b"web"}
            root = replace(fixture_root(src, payloads), channel="development", release="dev-" + "c" * 64)
            paths = {name: src / name for name in payloads}
            names = tuple((name, digest(data)) for name, data in payloads.items())
            plan = InputPlan(root, names, (), (), (), (), (), (), ())
            now = int(time.time())
            scope = boot_scope(plan, "node", "peer", "op", 1, 1, now, now + 90)
            transcript = folder / "ranges"

            def exchange(fault="", offered=plan, requested=scope):
                owner = os.getpid()
                with socket.socket(socket.AF_UNIX) as listener:
                    listener.settimeout(5)
                    listener.bind("")
                    listener.listen()
                    address = listener.getsockname()

                    class Sender(socket.socket):
                        def sendall(self, data):
                            if fault == "replace" and b'"hashes":' in data:
                                paths[boot.OPERAND_ARCHIVE].write_bytes(b"changed!!")
                            if data in (b"AAAA", b"BBBB", b"c", b"engi", b"ne", b"rbac", b"web"):
                                with transcript.open("ab") as out:
                                    out.write(data + b"\n")
                            if data == b"BBBB":
                                if fault == "lost":
                                    raise ConnectionError("partial range")
                                if self.damage:
                                    self.damage = False
                                    data = b"xxxx"
                            if fault == "map" and b'"hashes":' in data:
                                data = data[:-1] + b" "
                            super().sendall(data)

                    def source():
                        listener.close()
                        grant = boot_scope(offered, "node", "peer", "op", 1, 1, now, now + 90)
                        try:
                            with Sender(socket.AF_UNIX) as sock:
                                sock.damage = fault == "corrupt"
                                sock.connect(address)
                                offer_boot(sock, owner, src, offered, grant, lambda: grant, paths)
                        except (OSError, ValueError):
                            if not fault:
                                raise

                    child = multiprocessing.get_context("fork").Process(target=source)
                    child.start()
                    try:
                        sock, _ = listener.accept()
                        with sock:
                            pid = owner if fault == "peer" else child.pid
                            def current():
                                return None if fault == "revoke" and transcript.exists() else requested
                            return receive_boot(sock, pid, src, plan, requested, current, dst, lambda: 64, retries=1)
                    finally:
                        child.join(5)
                        if child.is_alive():
                            child.kill()
                            child.join(5)
                        self.assertEqual(child.exitcode, 0)

            for name in (boot.OPERAND_ARCHIVE, boot.QUORUM_OVERLAY):
                with self.assertRaises(ValueError):
                    boot_scope(replace(plan, objects=tuple(n for n in names if n[0] != name)),
                               "node", "peer", "op", 1, 1, now, now + 90)
                paths[name].write_bytes(bytes(len(payloads[name])))
                with self.assertRaises(ConnectionError):
                    exchange("tampered")
                # A trusted peer cannot substitute a self-consistent foreign plan.
                other = tuple((key, digest(paths[key].read_bytes())) for key in paths)
                with self.assertRaises(ConnectionError):
                    exchange("rebound", replace(plan, objects=other))
                paths[name].write_bytes(payloads[name])
            with self.assertRaises(ConnectionError):
                exchange("target", requested=replace(scope, whole=replace(scope.whole, target="other")))
            for fault in ("peer", "map"):
                with self.assertRaises(PermissionError):
                    exchange(fault)
            self.assertFalse(list(dst.iterdir()))
            self.assertFalse(transcript.exists())
            with self.assertRaisesRegex(OSError, "reconnect"):
                exchange("replace")
            self.assertFalse(transcript.exists())
            paths[boot.OPERAND_ARCHIVE].write_bytes(payloads[boot.OPERAND_ARCHIVE])
            with self.assertRaises(PermissionError):
                exchange("revoke")
            self.assertEqual(next(dst.iterdir()).read_bytes(), b"")
            transcript.unlink()
            with self.assertRaisesRegex(OSError, "reconnect"):
                exchange("lost")
            self.assertEqual(next(dst.iterdir()).read_bytes(), b"AAAA")
            self.assertEqual(exchange("corrupt"), {boot.OPERAND_ARCHIVE: 5, boot.QUORUM_OVERLAY: 4, "catalog": 6, "image": 3})
            self.assertEqual(exchange(), dict.fromkeys(payloads, 0))
            self.assertEqual(transcript.read_bytes().splitlines(), [b"AAAA", b"BBBB", b"BBBB", b"BBBB", b"c", b"rbac", b"engi", b"ne", b"web"])
            for name, item in names:
                self.assertEqual((dst / item.sha256).read_bytes(), payloads[name])
