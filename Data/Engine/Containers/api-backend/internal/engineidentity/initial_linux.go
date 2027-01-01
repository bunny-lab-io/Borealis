//go:build borealis_c2 && !borealis_initial_db

package engineidentity

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var errFirstSecret = errors.New("first Engine session secret custody unavailable")

// FirstSessionSecret runs in the same pinned API executable that will consume
// this identity, under the installer's exclusive, pre-seal allocation. No key
// bytes are returned to the host launcher or exposed in an environment file.
func FirstSessionSecret(allocation string, create bool, check func() error) error {
	const root = "/opt/Borealis/Engine/"
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		return errFirstSecret
	}
	return firstSessionSecret(root+"Services/api-backend/secrets", root+"Deploy/.first-host-environment", allocation, 64646, 64646, create, check)
}

func firstSessionSecret(dir, stage, allocation string, uid, gid int, create bool, check func() error) error {
	binding, ok := strings.CutPrefix(allocation, "sha256:")
	if digest, e := hex.DecodeString(binding); !ok || e != nil || len(digest) != 32 || check == nil || check() != nil {
		return errFirstSecret
	}
	f, err := openIdentityFence(dir, true)
	if err != nil {
		return errFirstSecret
	}
	defer f.Close()
	bundle, err := openIdentityRoot(stage)
	if err != nil {
		return errFirstSecret
	}
	defer bundle.Close()
	parent, err := bundle.Open(".")
	if err != nil {
		return errFirstSecret
	}
	defer parent.Close()
	issued, err := parent.Stat()
	owner, e := f.directory.Stat()
	if err != nil || e != nil || issued.Mode() != os.ModeDir|0700 || int(issued.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() ||
		int(owner.Sys().(*syscall.Stat_t).Uid) != uid || int(owner.Sys().(*syscall.Stat_t).Gid) != gid {
		return errFirstSecret
	}
	current := func() bool {
		now, e := os.Lstat(stage)
		if e != nil || !os.SameFile(issued, now) || f.check() != nil || check() != nil {
			return false
		}
		_, e = f.root.Lstat(recoveryMarker)
		return errors.Is(e, os.ErrNotExist)
	}
	// Even a partial prior identity must not be completed with a new secret.
	for _, other := range []string{AgentJWTPath, ScriptKeyPath, ScriptPublicPath, WorkerVerifierFile, WorkerInternalTokenFile} {
		if _, err = f.root.Lstat(other); !errors.Is(err, os.ErrNotExist) || checkIdentityPath(f.root, other) != nil {
			return errFirstSecret
		}
	}
	pending := "api-secret-" + binding
	sums, e := bundle.Lstat("SHA256SUMS")
	entries, err := parent.Readdirnames(4)
	if e != nil || !sums.Mode().IsRegular() || int(sums.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || err != nil {
		return errFirstSecret
	}
	var receipt string
	for _, entry := range entries {
		switch {
		case entry == "SHA256SUMS", entry == pending:
		case receipt == "" && strings.HasPrefix(entry, "issued-"+binding+"-"):
			receipt = entry
		default:
			return errFirstSecret
		}
	}
	target, e := f.root.Lstat(EngineSecretPath)
	staged, err := bundle.Lstat(pending)
	if e != nil && !errors.Is(e, os.ErrNotExist) || err != nil && !errors.Is(err, os.ErrNotExist) || !current() {
		return errFirstSecret
	}
	from, to := int(parent.Fd()), int(f.directory.Fd())
	if target == nil && staged == nil {
		if !create || receipt != "" {
			return errFirstSecret
		}
		// Incomplete files have no directory entry. Publish only a complete,
		// synced file, and never overwrite a prior pending generation.
		temp, err := bundle.OpenFile(".", unix.O_TMPFILE|os.O_WRONLY, 0600)
		if err != nil {
			return errFirstSecret
		}
		defer temp.Close()
		secret, err := NewSessionSecret()
		if err != nil {
			return errFirstSecret
		}
		if _, err := temp.WriteString(secret + "\n"); err != nil || temp.Chown(uid, gid) != nil || temp.Chmod(0600) != nil ||
			temp.Sync() != nil || !current() || unix.Linkat(int(temp.Fd()), "", from, pending, unix.AT_EMPTY_PATH) != nil || parent.Sync() != nil {
			return errFirstSecret
		}
		staged, err = bundle.Lstat(pending)
		if err != nil {
			return errFirstSecret
		}
	}
	info := target
	if staged != nil {
		if !create || target != nil {
			return errFirstSecret
		}
		info = staged
	}
	st := info.Sys().(*syscall.Stat_t)
	if info.Mode() != 0600 || st.Nlink != 1 || int(st.Uid) != uid || int(st.Gid) != gid || info.Size() != int64(base64.RawURLEncoding.EncodedLen(64)+1) {
		return errFirstSecret
	}
	// The empty, installer-private directory survives publication. It is an
	// inode receipt, never a credential, a second copy or a grant to retry.
	name := fmt.Sprintf("issued-%s-%x-%x-%x", binding, st.Dev, st.Ino, info.ModTime().UnixNano())
	if receipt == "" && staged != nil {
		if !current() || bundle.Mkdir(name, 0700) != nil {
			return errFirstSecret
		}
		receipt = name
	}
	proof, err := bundle.Lstat(name)
	if err != nil || receipt != name || proof.Mode() != os.ModeDir|0700 || int(proof.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errFirstSecret
	}
	if staged != nil {
		if parent.Sync() != nil || !current() || unix.Renameat2(from, pending, to, EngineSecretPath, unix.RENAME_NOREPLACE) != nil {
			return errFirstSecret
		}
	}
	actual, err := f.root.Lstat(EngineSecretPath)
	if err != nil || !os.SameFile(actual, info) || f.directory.Sync() != nil || parent.Sync() != nil || !current() {
		return errFirstSecret
	}
	return nil
}
