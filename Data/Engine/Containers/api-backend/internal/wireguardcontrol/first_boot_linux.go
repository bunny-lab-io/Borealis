//go:build borealis_c2 && !borealis_initial_db

package wireguardcontrol

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// InitialServerKeys reuses normal key derivation, including a restart between
// exclusive private and public creation. Only the locked first host may call
// it. A later read can never generate a new key, even if both have vanished.
func InitialServerKeys(create bool) (string, string, error) {
	const service = "/opt/Borealis/Engine/Services/wireguard-tunnel"
	dir := service + "/secrets"
	fail := errors.New("initial WireGuard key custody not established")
	canonical, err := filepath.EvalSymlinks(dir)
	d, statErr := os.Lstat(dir)
	if err != nil || statErr != nil || canonical != dir || d.Mode() != os.ModeDir|0700 || d.Sys().(*syscall.Stat_t).Uid != 0 {
		return "", "", fail
	}
	var keys [2]string
	for pass := 0; pass < 2; pass++ {
		for i, name := range []string{"server_private.key", "server_public.key"} {
			path := filepath.Join(dir, name)
			meta, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) && pass == 0 && create {
				continue
			}
			if err != nil || !meta.Mode().IsRegular() || meta.Mode().Perm()&^0640 != 0 || meta.Size() != 45 ||
				meta.Sys().(*syscall.Stat_t).Uid != 0 || meta.Sys().(*syscall.Stat_t).Gid != 0 || meta.Sys().(*syscall.Stat_t).Nlink != 1 {
				return "", "", fail
			}
			keys[i], err = readWireGuardKey(path)
			if err != nil {
				return "", "", fail
			}
			if create && pass == 1 {
				f, err := os.Open(path)
				if err != nil {
					return "", "", fail
				}
				err = f.Sync()
				if f.Close() != nil || err != nil {
					return "", "", fail
				}
			}
		}
		if !create {
			break
		}
		if pass == 0 {
			if keys[0] == "" && keys[1] != "" {
				return "", "", fail
			}
			if _, _, err := ensureServerKeys(Config{ServiceRoot: service}); err != nil {
				return "", "", fail
			}
		} else {
			f, err := os.Open(dir)
			if err != nil {
				return "", "", fail
			}
			err = f.Sync()
			if f.Close() != nil || err != nil {
				return "", "", fail
			}
		}
	}
	return keys[0], keys[1], nil
}
