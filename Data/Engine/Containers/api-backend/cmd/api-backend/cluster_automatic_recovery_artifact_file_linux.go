package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	recoveryArtifactMount = "/opt/Borealis/Engine/Services/api-backend/cache/AgentUpdates"
	recoveryManifestLimit = 8 << 10
	recoveryManifestName  = "recovery-artifact.json"
)

// Only these fixed check names can reach operational logs.
type recoveryArtifactReadError string

func (e recoveryArtifactReadError) Error() string { return string(e) }

func recoveryArtifactStat(fd int, name string, flags int) (unix.Statx_t, error) {
	var stat unix.Statx_t
	const fields = unix.STATX_MNT_ID | unix.STATX_INO | unix.STATX_TYPE | unix.STATX_SIZE | unix.STATX_CTIME | unix.STATX_MTIME
	if unix.Statx(fd, name, flags|unix.AT_SYMLINK_NOFOLLOW, fields, &stat) != nil || stat.Mask&fields != fields || stat.Mnt_id == 0 {
		return stat, errClusterUnavailable
	}
	return stat, nil
}

func readMountedRecoveryArtifact() (string, error) {
	root, err := unix.Open(recoveryArtifactMount, unix.O_PATH|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", recoveryArtifactReadError("open_mount")
	}
	defer unix.Close(root)
	var fs unix.Statfs_t
	// Longhorn RWX publishes an NFS share. A same-named directory baked
	// into a container, or an unrelated parent mount, must never qualify.
	mount, err := recoveryArtifactStat(root, "", unix.AT_EMPTY_PATH)
	if err != nil || unix.Fstatfs(root, &fs) != nil || fs.Type != unix.NFS_SUPER_MAGIC {
		return "", recoveryArtifactReadError("nfs_mount_identity")
	}
	parent, err := recoveryArtifactStat(unix.AT_FDCWD, filepath.Dir(recoveryArtifactMount), 0)
	if err != nil || parent.Mnt_id == mount.Mnt_id {
		return "", recoveryArtifactReadError("distinct_mount")
	}
	digest, err := readRecoveryManifestAt(root, mount.Mnt_id)
	if err != nil {
		return "", err
	}
	after, err := recoveryArtifactStat(unix.AT_FDCWD, recoveryArtifactMount, 0)
	if err != nil || after.Mnt_id != mount.Mnt_id || after.Ino != mount.Ino {
		return "", recoveryArtifactReadError("mount_changed")
	}
	return digest, nil
}

func readRecoveryManifestAt(root int, mount uint64) (string, error) {
	// O_PATH inspects the inode without opening a FIFO or device for I/O.
	// Reopen only this held regular inode, independent of directory replacement.
	fd, err := unix.Openat(root, recoveryManifestName, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", recoveryArtifactReadError("locate_fixed_manifest")
	}
	defer unix.Close(fd)
	before, err := recoveryArtifactStat(fd, "", unix.AT_EMPTY_PATH)
	if err != nil || before.Mnt_id != mount || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size == 0 || before.Size > recoveryManifestLimit {
		return "", recoveryArtifactReadError("manifest_type_size_or_mount")
	}
	file, err := os.Open("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return "", recoveryArtifactReadError("open_regular_manifest")
	}
	hash := sha256.New()
	n, readErr := io.Copy(hash, io.LimitReader(file, int64(before.Size)+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || n != int64(before.Size) {
		return "", recoveryArtifactReadError("read_or_close_manifest")
	}
	if err := revalidateRecoveryManifest(root, before); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func revalidateRecoveryManifest(root int, before unix.Statx_t) error {
	// The bytes can already be in the kernel page cache. Require fresh
	// server attributes before claiming the checked NFS file is accessible.
	after, err := recoveryArtifactStat(root, recoveryManifestName, unix.AT_STATX_FORCE_SYNC)
	if err != nil || before.Mnt_id != after.Mnt_id || before.Ino != after.Ino || before.Size != after.Size ||
		before.Ctime != after.Ctime || before.Mtime != after.Mtime {
		return recoveryArtifactReadError("revalidate_manifest_on_server")
	}
	return nil
}
