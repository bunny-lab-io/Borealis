package engineidentity

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

var errIdentityPrefix = errors.New("prepared pre-join identity prefix or custody changed")

// WithPreparedPrejoinPrefix holds the exclusive startup fence across the
// outer journal handoff. Only exact, ordered publications from an initially
// empty tree qualify. The caller must verify the entire source tree, retain
// the producer lock and persist the successor intent before calling finish.
func (install Installation) WithPreparedPrejoinPrefix(material *Material, tree func(map[string][]byte) error, handoff func(check, finish func() error) error) (result error) {
	marker, err := install.PrejoinPreparationMarker(material)
	if err != nil || install.Check == nil || install.Quiesced == nil || tree == nil || handoff == nil || install.Check() != nil || install.Quiesced() != nil {
		return errIdentityPrefix
	}
	fence, err := openIdentityFence(install.Root, true)
	if err != nil {
		return errIdentityPrefix
	}
	defer func() { result = errors.Join(result, fence.Close()) }()
	backup, err := openIdentityRoot(install.Journal)
	if err != nil {
		return errIdentityPrefix
	}
	defer backup.Close()
	journal := installationJournal{Version: 2, Binding: install.Binding, Target: install.Target, Incoming: material.Digest(), State: "prepared", Created: []string{"Auth_Tokens", "Certificates", "Certificates/Code-Signing"}, Files: map[string]fileRecord{}}
	for _, name := range identityPaths {
		journal.Files[name] = fileRecord{}
	}
	prepared, err := json.Marshal(journal)
	if err != nil {
		return errIdentityPrefix
	}
	files := material.InstalledFiles()
	defer func() {
		for _, raw := range files {
			clear(raw)
		}
	}()
	boundary := func() error {
		if install.Check() != nil || install.Quiesced() != nil || fence.check() != nil {
			return errIdentityPrefix
		}
		info, err := backup.Stat(".")
		if err != nil || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
			return errIdentityPrefix
		}
		current, err := os.Lstat(install.Journal)
		if err != nil || !os.SameFile(info, current) {
			return errIdentityPrefix
		}
		raw, m, err := readIdentityFile(backup, "journal.json")
		if err != nil || m.UID != os.Geteuid() || m.GID != os.Getegid() || !bytes.Equal(raw, prepared) {
			return errIdentityPrefix
		}
		entries, err := os.ReadDir(install.Journal)
		if err != nil || len(entries) != 1 {
			return errIdentityPrefix
		}
		raw, m, err = readIdentityFile(fence.root, recoveryMarker)
		if err != nil || m.UID != install.UID || m.GID != install.GID || !bytes.Equal(raw, marker) {
			return errIdentityPrefix
		}
		return nil
	}
	prefix := map[string][]byte{}
	verify := func(discover bool) error {
		if boundary() != nil {
			return errIdentityPrefix
		}
		for i, name := range installedPaths {
			raw, m, err := readIdentityFile(fence.root, name)
			exact := bytes.Equal(raw, files[name]) && m.UID == install.UID && m.GID == install.GID
			clear(raw)
			if err != nil || m.Present && !exact {
				return errIdentityPrefix
			}
			if discover && m.Present && i == len(prefix) {
				prefix[name] = files[name]
			}
			if m.Present != (i < len(prefix)) {
				return errIdentityPrefix
			}
		}
		return boundary()
	}
	check := func() error { return verify(false) }
	if verify(true) != nil || tree(prefix) != nil {
		return errIdentityPrefix
	}
	finish := func() error {
		if check() != nil {
			return errIdentityPrefix
		}
		for _, name := range installedPaths[len(prefix):] {
			if boundary() != nil {
				return errIdentityPrefix
			}
			if len(prefix) >= len(identityPaths) {
				if check() != nil || install.publishWorker(fence.root, name, files[name], boundary) != nil {
					return errIdentityPrefix
				}
			} else if err := publishPrivateFile(fence.root, name, files[name], fileRecord{UID: install.UID, GID: install.GID, Mode: 0600}, true); err != nil {
				return errIdentityPrefix
			}
			prefix[name] = files[name]
		}
		if check() != nil || tree(prefix) != nil {
			return errIdentityPrefix
		}
		for _, dir := range []string{".", "Auth_Tokens", filepath.Dir(ScriptKeyPath)} {
			if syncDirectory(fence.root, dir) != nil {
				return errIdentityPrefix
			}
		}
		if boundary() != nil {
			return errIdentityPrefix
		}
		journal.State = "committed"
		if writeJournal(backup, journal) != nil {
			return errIdentityPrefix
		}
		return install.recheckCommittedFence(material, &committedFenceProof{fence: fence, marker: marker, markerPresent: true}, true)
	}
	return handoff(check, finish)
}
