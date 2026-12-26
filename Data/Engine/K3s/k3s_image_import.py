"""Maintain native K3s conditional imports for Borealis-owned images."""
import json
import os
import re
import stat
import sys
from pathlib import Path


def stamp(directory, name, previous=0):
    file = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
    try:
        info = os.fstat(file)
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid()
                or info.st_nlink != 1 or info.st_mode & 0o022):
            raise SystemExit("Unsafe K3s image archive")
        second = 1_000_000_000
        # Preserve the next import, including a replacement in the same second.
        rounded = ((info.st_mtime_ns + second - 1) // second) * second
        if previous:
            rounded = max(rounded, (previous // second + 1) * second)
        if rounded != info.st_mtime_ns:
            os.utime(file, ns=(info.st_atime_ns, rounded))
    finally:
        os.close(file)


def main():
    directory = Path(sys.argv[2])
    if not directory.is_absolute() or directory.resolve() != directory:
        raise SystemExit("Unsafe K3s image import directory")
    os.umask(0o077)
    directory.mkdir(parents=True, exist_ok=True)
    fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        owner = os.fstat(fd)
        if owner.st_uid != os.geteuid() or owner.st_mode & 0o022:
            raise SystemExit("Unsafe K3s image import directory ownership or mode")
        if sys.argv[1] == "publish":
            pending, final = sys.argv[3:]
            if Path(pending).name != pending or Path(final).name != final:
                raise SystemExit("Unexpected image archive path")
            previous = 0
            try:
                previous = os.stat(final, dir_fd=fd, follow_symlinks=False).st_mtime_ns
            except FileNotFoundError:
                pass
            stamp(fd, pending, previous)
            return
        if sys.argv[1] != "enable":
            raise SystemExit("Unknown image import action")
        try:
            marker = os.open(".cache.json", os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600, dir_fd=fd)
        except FileExistsError:
            info = os.stat(".cache.json", dir_fd=fd, follow_symlinks=False)
            if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_nlink != 1
                    or stat.S_IMODE(info.st_mode) & ~0o044 != 0o600):
                raise SystemExit("Unsafe K3s image import cache")
        else:
            os.close(marker)
            os.fsync(fd)
        roles = "|".join(re.escape(role) for role in sys.argv[4:])
        named = re.compile(r"borealis-(?:development-[0-9a-f]{64}|(?:" + roles + r")-[0-9a-f]{16})\.tar")
        reserved = {"borealis-node-k3s-images-linux-amd64.tar", "borealis-node-postgresql-linux-amd64.oci.tar"}
        for component in json.loads(Path(sys.argv[3]).read_bytes())["components"]:
            for image in component["images"]:
                basename = image["reference"].split("@")[0].split(":")[0].rsplit("/", 1)[-1]
                reserved.add(f"borealis-node-external-{basename}-linux-amd64.oci.tar")
        for name in os.listdir(fd):
            if name in reserved or named.fullmatch(name):
                stamp(fd, name)
    finally:
        os.close(fd)


if __name__ == "__main__":
    main()
