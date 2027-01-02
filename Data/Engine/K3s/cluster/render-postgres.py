#!/usr/bin/env python3
"""Render CNPG with the deployed Engine PostgreSQL resource contract (no writes)."""

import json
import pathlib
import re
import sys


CAPACITY_LIMIT = 2**53 - 1


def cpu_milli(value):
    match = re.fullmatch(r"(0|[1-9][0-9]{0,8})(?:\.([0-9]{1,3}))?(m)?", value) if isinstance(value, str) else None
    if not match or (match[2] and match[3]):
        raise ValueError("unsupported CPU quantity")
    result = int(match[1]) if match[3] else int(match[1]) * 1000 + int((match[2] or "").ljust(3, "0"))
    if not 0 < result <= CAPACITY_LIMIT:
        raise ValueError("CPU quantity out of range")
    return result


def memory_bytes(value):
    match = re.fullmatch(r"([1-9][0-9]{0,15})(Ki|Mi|Gi|Ti|k|M|G|T)?", value) if isinstance(value, str) else None
    if not match:
        raise ValueError("unsupported memory quantity")
    factors = {None: 1, "Ki": 2**10, "Mi": 2**20, "Gi": 2**30, "Ti": 2**40, "k": 1000, "M": 10**6, "G": 10**9, "T": 10**12}
    result = int(match[1]) * factors[match[2]]
    if not 0 < result <= CAPACITY_LIMIT:
        raise ValueError("memory quantity out of range")
    return result


def source_resources(source):
    metadata = source["metadata"]
    labels = metadata["labels"]
    if (source["apiVersion"], source["kind"], metadata["namespace"], metadata["name"]) != ("apps/v1", "StatefulSet", "borealis", "postgres-db") or any(labels.get(key) != value for key, value in {
        "app.kubernetes.io/name": "postgres-db", "app.kubernetes.io/part-of": "borealis", "app.kubernetes.io/managed-by": "Engine.sh",
    }.items()):
        raise ValueError("expected Engine-owned postgres-db StatefulSet")
    containers = source["spec"]["template"]["spec"]["containers"]
    if len(containers) != 1 or containers[0]["name"] != "postgres-db":
        raise ValueError("expected one postgres-db container")
    return checked_resources(containers[0]["resources"])


def checked_resources(resources):
    if set(resources) != {"requests", "limits"} or any(set(resources[key]) != {"cpu", "memory"} for key in resources):
        raise ValueError("explicit CPU/memory requests and limits required")
    for field, parse in (("cpu", cpu_milli), ("memory", memory_bytes)):
        if parse(resources["requests"][field]) > parse(resources["limits"][field]):
            raise ValueError("resource request exceeds limit")
    return resources


def render(template, source, instances):
    if instances not in (1, 3):
        raise ValueError("instance count must be one or three")
    return render_profile(template, source_resources(source), instances)


def render_profile(template, resources, instances):
    replacements = {
        "  instances: 3\n": f"  instances: {instances}\n",
        "  # BOREALIS_POSTGRES_RESOURCES": "  resources: " + json.dumps(resources, sort_keys=True, separators=(",", ":")),
        "    # BOREALIS_SYNCHRONOUS_CONFIGURATION": "" if instances == 1 else "\n".join((
            "    synchronous:", "      method: any", "      number: 1", "      dataDurability: required", "      failoverQuorum: true",
        )),
    }
    for marker, replacement in replacements.items():
        if template.count(marker) != 1:
            raise ValueError("missing or repeated CNPG template marker")
        template = template.replace(marker, replacement)
    return template


def main():
    try:
        if len(sys.argv) != 3:
            raise ValueError("expected template path and instance count")
        raw = sys.stdin.buffer.read(1024 * 1024 + 1)
        if len(raw) > 1024 * 1024:
            raise ValueError("source StatefulSet exceeds size limit")
        result = render(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), json.loads(raw), int(sys.argv[2]))
    except (ValueError, KeyError, TypeError, IndexError, AttributeError, OSError):
        # Do not echo source object fields, environment data or credentials.
        print("CNPG rendering failed: require Engine-owned postgres-db with explicit supported CPU/memory bounds and intact template.", file=sys.stderr)
        return 1
    sys.stdout.write(result)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())


# Library only. The existing CLI remains conversion-only.
def initial_server_config():
    """Initial server drop-in, alongside render_k3s_borealis_config, before first start."""
    return "cluster-init: true\n"


def initial_cluster(cpu_limit, memory_limit, operand):
    """Render the release template without discovering a standalone workload.

    Callers supply verified release inputs, including the resolved operand and
    formatted profile limits. No lookup of an operator default or mutable tag.
    """
    # CNPG parses the tag for upgrade detection. The immutable index binds
    # the AMD64 child verified by the release producer. Never substitute the
    # manifest, config hash, an observed tag, or the operator default here.
    pin = json.loads(pathlib.Path(__file__).with_name("initial-images.json").read_bytes())["postgres"]
    if (not isinstance(operand, str) or operand != pin["image"]
            or not re.fullmatch(r"ghcr\.io/cloudnative-pg/postgresql:[1-9][0-9]*\.[0-9]+-system-[a-z]+@sha256:[0-9a-f]{64}", operand)
            or operand.endswith("0" * 64) or operand.split("@")[1] in (pin["amd64"], pin["config"])):
        raise ValueError("verified PostgreSQL version tag and index digest required")
    resources = checked_resources({
        "requests": {"cpu": "100m", "memory": "256Mi"},
        "limits": {"cpu": cpu_limit, "memory": memory_limit},
    })
    template = pathlib.Path(__file__).with_name("postgres.yaml").read_text(encoding="utf-8")
    manifest = render_profile(template, resources, 1)
    if "imageName:" in manifest:
        raise ValueError("conflicting operand source")
    # Pinned CNPG generates its application Secret only when initdb has no
    # explicit source. Never change the shared conversion or recovery input.
    source = "      secret: {name: borealis-postgres-app}\n"
    if manifest.count(source) != 1:
        raise ValueError("expected exactly one application credential source")
    manifest = manifest.replace(source, "", 1)
    return manifest.replace("  instances: 1\n", f"  instances: 1\n  imageName: {operand}\n", 1)
