//go:build borealis_c2 && !borealis_initial_db

package engineidentity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var errFirstSecret = errors.New("first Engine API identity custody unavailable")

// FirstAPIIdentity runs in the pinned API executable, under the installer's
// exclusive pre-seal allocation. No credential leaves the API boundary.
func FirstAPIIdentity(allocation string, create bool, check func() error) error {
	const root = "/opt/Borealis/Engine/"
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		return errFirstSecret
	}
	return firstAPIIdentity(root+"Services/api-backend/secrets", root+"Deploy/.first-host-environment", allocation, 64646, 64646, create, check)
}

var firstPaths = [...]string{EngineSecretPath, AgentJWTPath, ScriptKeyPath, ScriptPublicPath, WorkerVerifierFile, WorkerInternalTokenFile}

type firstIdentityFile struct {
	pending, issued string
	raw             []byte
}

func firstAPIIdentity(dir, stage, allocation string, uid, gid int, create bool, check func() error) error {
	binding, ok := strings.CutPrefix(allocation, "sha256:")
	if digest, e := hex.DecodeString(binding); !ok || e != nil || len(digest) != 32 || hex.EncodeToString(digest) != binding || strings.Trim(binding, "0") == "" || check == nil || check() != nil {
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
		!firstDir(owner, uid, gid) {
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
	// Only an ordered, allocation-bound prefix can be resumed. Inventory all
	// slots before creating anything, including a missing parent directory.
	var files [len(firstPaths)]firstIdentityFile
	defer func() {
		for _, file := range files {
			clear(file.raw)
		}
	}()
	sums, e := bundle.Lstat("SHA256SUMS")
	entries, err := parent.Readdirnames(len(files) + 4)
	if e != nil || !sums.Mode().IsRegular() || int(sums.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || sums.Mode().Perm()&0022 != 0 || sums.Sys().(*syscall.Stat_t).Nlink != 1 || err != nil {
		return errFirstSecret
	}
	dirPending := "directory-" + binding
	hasDir := false
scan:
	for _, entry := range entries {
		switch entry {
		case "SHA256SUMS":
			continue
		case dirPending:
			hasDir = true
			continue
		}
		for i := range files {
			prefix := fmt.Sprintf("%d-%s-", i, binding)
			switch {
			case files[i].pending == "" && strings.HasPrefix(entry, "pending-"+prefix):
				files[i].pending = entry
			case files[i].issued == "" && strings.HasPrefix(entry, "issued-"+prefix):
				st, err := bundle.Lstat(entry)
				if err != nil || st.Mode() != os.ModeDir|0700 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
					return errFirstSecret
				}
				files[i].issued = entry
			default:
				continue
			}
			continue scan
		}
		return errFirstSecret
	}
	stamp := func(i int, info os.FileInfo, digest string) string {
		st := info.Sys().(*syscall.Stat_t)
		return fmt.Sprintf("%d-%s-%x-%x-%x-%s", i, binding, st.Dev, st.Ino, info.ModTime().UnixNano(), digest)
	}
	n := 0
	for i, name := range firstPaths {
		slot := &files[i]
		source := f.root
		if slot.pending != "" {
			if _, err := f.root.Lstat(name); !errors.Is(err, os.ErrNotExist) || !create || checkIdentityPath(f.root, name) != nil {
				return errFirstSecret
			}
			source, name = bundle, slot.pending
		}
		raw, meta, err := readIdentityFile(source, name)
		slot.raw = raw
		if err != nil {
			return errFirstSecret
		}
		if !meta.Present {
			if !create || slot.pending != "" || slot.issued != "" {
				return errFirstSecret
			}
			continue
		}
		info, err := source.Lstat(name)
		if err != nil || info.Mode() != 0600 || meta.UID != uid || meta.GID != gid || n != i || hasDir {
			return errFirstSecret
		}
		tag := stamp(i, info, meta.Digest)
		if slot.pending != "" && slot.pending != "pending-"+tag || (slot.pending == "" || slot.issued != "") && slot.issued != "issued-"+tag {
			return errFirstSecret
		}
		if slot.pending == "" {
			n++
		}
	}
	if !current() {
		return errFirstSecret
	}
	// Directory creation uses the same fenced, no-replace publication as
	// files. A crash before chown can leave only this empty private stage.
	from := int(parent.Fd())
	// Pin the target directory before rechecking the allocation. Never let
	// rename resolve a nested path through a switched symlink.
	publish := func(pending, target string) bool {
		dir := filepath.Dir(target)
		destination, err := f.root.Open(dir)
		if err != nil {
			return false
		}
		defer destination.Close()
		pin, e := destination.Stat()
		if e != nil || !firstDir(pin, uid, gid) || parent.Sync() != nil || !current() || checkIdentityPath(f.root, target) != nil {
			return false
		}
		actual, e := f.root.Lstat(dir)
		return e == nil && os.SameFile(pin, actual) && unix.Renameat2(from, pending, int(destination.Fd()), filepath.Base(target), unix.RENAME_NOREPLACE) == nil &&
			destination.Sync() == nil && parent.Sync() == nil && current()
	}
	for _, name := range []string{"Auth_Tokens", "Certificates", filepath.Dir(ScriptKeyPath)} {
		info, e := f.root.Lstat(name)
		if errors.Is(e, os.ErrNotExist) {
			if !create || files[0].raw != nil || !current() {
				return errFirstSecret
			}
			if !hasDir && bundle.Mkdir(dirPending, 0700) != nil {
				return errFirstSecret
			}
			d, err := bundle.Lstat(dirPending)
			if err != nil || d.Mode() != os.ModeDir|0700 {
				return errFirstSecret
			}
			stat := d.Sys().(*syscall.Stat_t)
			children, childrenErr := fs.ReadDir(bundle.FS(), dirPending)
			if childrenErr != nil || len(children) != 0 {
				return errFirstSecret
			}
			if !(int(stat.Uid) == uid && int(stat.Gid) == gid || int(stat.Uid) == os.Geteuid() && int(stat.Gid) == os.Getegid()) ||
				bundle.Chown(dirPending, uid, gid) != nil || syncDirectory(bundle, dirPending) != nil || !publish(dirPending, name) {
				return errFirstSecret
			}
			hasDir = false
			info, e = f.root.Lstat(name)
		}
		if e != nil || !firstDir(info, uid, gid) {
			return errFirstSecret
		}
	}
	if hasDir {
		return errFirstSecret
	}
	var material Material
	defer func() { clear(material.jwt); clear(material.script) }()
	for i, name := range firstPaths {
		slot := &files[i]
		if i >= n && (!create || !current()) {
			return errFirstSecret
		}
		data, err := material.firstValue(name, slot.raw)
		if err != nil {
			return errFirstSecret
		}
		if slot.raw != nil {
			if !bytes.Equal(slot.raw, data) {
				clear(data)
				return errFirstSecret
			}
			clear(data)
		} else {
			slot.raw = data
		}
		if i < n {
			continue
		}
		if slot.pending == "" {
			// A complete durable file and its allocation, slot, inode and
			// digest become visible atomically. No second private copy.
			temp, e := bundle.OpenFile(".", unix.O_TMPFILE|os.O_WRONLY, 0600)
			if e != nil {
				return errFirstSecret
			}
			defer temp.Close()
			if _, e = temp.Write(slot.raw); e != nil || temp.Chown(uid, gid) != nil || temp.Chmod(0600) != nil || temp.Sync() != nil {
				return errFirstSecret
			}
			info, e := temp.Stat()
			if e != nil {
				return errFirstSecret
			}
			slot.pending = "pending-" + stamp(i, info, fmt.Sprintf("%x", sha256.Sum256(slot.raw)))
			if !current() || unix.Linkat(int(temp.Fd()), "", from, slot.pending, unix.AT_EMPTY_PATH) != nil || parent.Sync() != nil {
				return errFirstSecret
			}
		}
		if slot.issued == "" {
			slot.issued = "issued-" + strings.TrimPrefix(slot.pending, "pending-")
			if !current() || bundle.Mkdir(slot.issued, 0700) != nil {
				return errFirstSecret
			}
		}
		if !publish(slot.pending, name) {
			return errFirstSecret
		}
	}
	// Reread the published inodes and all bytes independently. Verify both
	// signing keys and the script keypair with the existing identity parser.
	primary := make(map[string][]byte, len(identityPaths))
	for i, name := range firstPaths {
		raw, meta, e := readIdentityFile(f.root, name)
		defer clear(raw)
		info, err := f.root.Lstat(name)
		if e != nil || err != nil || info.Mode() != 0600 || meta.UID != uid || meta.GID != gid || !bytes.Equal(files[i].raw, raw) ||
			files[i].issued != "issued-"+stamp(i, info, meta.Digest) {
			return errFirstSecret
		}
		if i < len(identityPaths) {
			primary[name] = raw
		}
	}
	read, err := ParseFiles(primary)
	if err != nil {
		return errFirstSecret
	}
	defer clear(read.jwt)
	defer clear(read.script)
	if !material.Equal(read) || !current() {
		return errFirstSecret
	}
	return nil
}

func firstDir(info os.FileInfo, uid, gid int) bool {
	st := info.Sys().(*syscall.Stat_t)
	return (info.Mode() == os.ModeDir|0700 || info.Mode() == os.ModeDir|0750) && int(st.Uid) == uid && int(st.Gid) == gid
}

func (m *Material) firstValue(name string, existing []byte) ([]byte, error) {
	switch name {
	case EngineSecretPath:
		if existing == nil {
			s, err := NewSessionSecret()
			if err != nil {
				return nil, err
			}
			m.secret = s
		} else {
			m.secret = strings.TrimSpace(string(existing))
			raw, err := base64.RawURLEncoding.Strict().DecodeString(m.secret)
			defer clear(raw)
			if err != nil || len(raw) != 64 {
				return nil, errFirstSecret
			}
		}
		return []byte(m.secret + "\n"), nil
	case AgentJWTPath, ScriptKeyPath:
		var key ed25519.PrivateKey
		var err error
		if existing != nil {
			key, err = parsePrivateKey(existing)
		} else {
			_, key, err = ed25519.GenerateKey(rand.Reader)
		}
		if err != nil || bytes.Equal(key, m.jwt) {
			return nil, errFirstSecret
		}
		if name == AgentJWTPath {
			m.jwt = key
		} else {
			m.script = key
		}
		return privatePEM(key), nil
	case ScriptPublicPath:
		return x509.MarshalPKIXPublicKey(m.script.Public())
	case WorkerVerifierFile:
		return m.jwt.Public().(ed25519.PublicKey), nil
	case WorkerInternalTokenFile:
		return []byte(WorkerToken([]byte(m.secret))), nil
	}
	return nil, errFirstSecret
}
