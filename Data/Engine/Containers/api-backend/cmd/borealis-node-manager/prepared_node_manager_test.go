package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparedNodeManagerFiles(t *testing.T) {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("isolated root fixture required")
	}
	dir := t.TempDir()
	for _, path := range []string{"usr/local/sbin", "etc/systemd/system", "run"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "manager.fixture"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0700)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := []byte("authenticated fixture executable")
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	pin := &bootstrapExecutablePin{file: f, info: info, digest: fmt.Sprintf("%x", sha256.Sum256(data))}
	defer pin.installed.close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const unit = "[Service]\nExecStart=/usr/local/sbin/borealis-node-manager serve\n"
	rev := strings.Repeat("a", 40)
	verify := func(create bool, check func() error) error {
		return preparedManagerFiles(context.Background(), root, pin, unit, rev, os.Getegid(), create, check)
	}
	ok := func() error { return nil }
	if verify(false, ok) == nil {
		t.Fatal("accepted unstaged files")
	}
	if verify(true, func() error { return errors.New("expired") }) == nil {
		t.Fatal("changed files without authority")
	}
	config := filepath.Join(dir, "etc/borealis")
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Fatal("read-only or expired attempt created configuration")
	}
	if err := verify(true, ok); err != nil {
		t.Fatal(err)
	}
	if err := verify(false, ok); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(dir, defaultSecretPath)
	before, err := os.Stat(token)
	if err != nil {
		t.Fatal(err)
	}
	if verify(true, ok) == nil {
		t.Fatal("fresh publication adopted existing files")
	}
	after, err := os.Stat(token)
	if err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("re-observation replaced the token")
	}
	for _, tc := range []struct{ name, path string }{
		{"binary", preparedManagerBinary}, {"unit", preparedManagerUnit}, {"revision", defaultRevisionPath}, {"token", defaultSecretPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.path)
			pub, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(pub)
			if err := os.WriteFile(path, []byte("unexpected"), 0); err != nil {
				t.Fatal(err)
			}
			if verify(false, ok) == nil || verify(true, ok) == nil {
				t.Fatal("accepted conflicting existing file")
			}
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != "unexpected" {
				t.Fatal("overwrote conflicting file")
			}
			if err := os.WriteFile(path, pub, 0); err != nil {
				t.Fatal(err)
			}
			// A separate executor independently authenticates the restored fixture.
			pin.installed.close()
		})
	}
	if err := os.Link(token, filepath.Join(dir, "unexpected-hardlink")); err != nil {
		t.Fatal(err)
	}
	if verify(false, ok) == nil {
		t.Fatal("accepted hard-linked token")
	}
	if err := os.Remove(filepath.Join(dir, "unexpected-hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(token, 0644); err != nil {
		t.Fatal(err)
	}
	if verify(true, ok) == nil {
		t.Fatal("accepted world-readable token")
	}
	if err := os.Chmod(token, 0640); err != nil {
		t.Fatal(err)
	}
	fence := filepath.Join(dir, "etc/systemd/system/k3s.service.d/foreign.conf")
	if err := os.WriteFile(fence, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if verify(false, ok) == nil {
		t.Fatal("accepted foreign K3s drop-in")
	}
	if err := os.Remove(fence); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "development-catalog.env"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if verify(true, ok) == nil {
		t.Fatal("accepted caller-controlled service environment")
	}
}

func TestPreparedNodeManagerUnit(t *testing.T) {
	running := "Id=" + defaultServiceName + "\nLoadState=loaded\nUnitFileState=enabled\nFragmentPath=" + preparedManagerUnit + "\nDropInPaths=\nActiveState=active\nSubState=running\nMainPID=1234\nControlGroup=" + preparedManagerCgroup + "\nControlPID=0\nJob=\nNeedDaemonReload=no\n"
	if s, err := parsePreparedManagerUnit(running); err != nil || s.pid != 1234 || !s.enabled || s.reload || s.absent {
		t.Fatal("canonical running unit rejected")
	}
	for _, r := range [][2]string{
		{"DropInPaths=", "DropInPaths=/run/unrelated.conf"}, {"FragmentPath=" + preparedManagerUnit, "FragmentPath=/run/other.service"},
		{"MainPID=1234", "MainPID=0"}, {preparedManagerCgroup, "/foreign.slice/borealis-node-manager.service"},
		{"Job=", "Job=4"}, {"UnitFileState=enabled", "UnitFileState=masked"}, {"LoadState=loaded", "LoadState=not-found"},
		{"ControlPID=0", ""}, {"Id=", "Unexpected="},
	} {
		if _, err := parsePreparedManagerUnit(strings.Replace(running, r[0], r[1], 1)); err == nil {
			t.Fatalf("accepted conflicting property %s", r[0])
		}
	}
	absent := "Id=" + defaultServiceName + "\nLoadState=not-found\nUnitFileState=\nFragmentPath=\nDropInPaths=\nActiveState=inactive\nSubState=dead\nMainPID=0\nControlGroup=\nControlPID=0\nJob=\nNeedDaemonReload=no\n"
	if s, err := parsePreparedManagerUnit(absent); err != nil || !s.absent || s.pid != 0 {
		t.Fatal("canonical absent unit rejected")
	}
	for _, tc := range []struct {
		step bootstrapHostCommand
		verb string
	}{{bootstrapHostEnablePreparedManager, "enable --now"}} {
		plan, err := bootstrapHostCommandPlan(tc.step)
		if err != nil || plan.program != "/usr/bin/systemctl" || strings.Join(plan.args, " ") != tc.verb+" -- "+defaultServiceName {
			t.Fatal("wrong fixed systemd action")
		}
	}
}

func TestPreparedNodeManagerListener(t *testing.T) {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("isolated root fixture required")
	}
	dir, err := os.MkdirTemp("", "manager-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "node-manager.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := provePreparedManagerListener(ctx, path, os.Getpid(), os.Getegid()); err != nil {
		t.Fatal(err)
	}
	if provePreparedManagerListener(ctx, path, os.Getpid()+1, os.Getegid()) == nil {
		t.Fatal("accepted foreign socket peer")
	}
	if provePreparedManagerListener(ctx, path, os.Getpid(), os.Getegid()+1) == nil {
		t.Fatal("accepted wrong socket group")
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if provePreparedManagerListener(ctx, path, os.Getpid(), os.Getegid()) == nil {
		t.Fatal("accepted world-writable socket")
	}
}
