package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMemberRemovalOnlySignalsOriginalServiceAfterPermanentRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, "sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer cancel()
	root := t.TempDir()
	marker, drop, name, tomb := filepath.Join(root, "fence"), filepath.Join(root, "drop"), filepath.Join(root, "name"), filepath.Join(root, "tombstone")
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	id, _ := memberRemovalFixture()
	service := serviceFixture(child.Process.Pid)
	restart, state := "no", "disabled"
	command := func(_ context.Context, _, exe string, args ...string) (string, error) {
		if exe != "systemctl" || args[0] != "show" {
			t.Fatalf("unexpected executable command %s %v", exe, args)
		}
		switch args[1] {
		case "--property=Restart":
			return restart, nil
		case "--property=UnitFileState":
			return state, nil
		case "k3s.service":
			return service, nil
		default:
			t.Fatal(args)
			return "", nil
		}
	}
	live, err := originalService(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	bound := removalMarker{memberRemovalIdentity: id, Service: live, Disabled: true}
	persist := func(record removalMarker) {
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		write(marker, string(data), 0600)
	}
	attempt := func() error { return requestRemovedServiceExit(ctx, bound, command, marker, drop, root) }
	reject := func(reason string) {
		t.Helper()
		if attempt() == nil {
			t.Fatalf("sent SIGTERM despite %s", reason)
		}
	}
	persist(bound)
	write(name, id.EtcdMemberName, 0600)
	write(drop, restartFence, 0644)
	reject("missing tombstone")
	write(tomb, "damaged", 0600)
	reject("nonempty tombstone")
	write(tomb, "", 0644)
	reject("unexpected tombstone mode")
	write(tomb, "", 0600)
	if verifyNativeRemoval(root, id.EtcdMemberName, false) == nil {
		t.Fatal("accepted preexisting tombstone")
	}
	write(name, "other", 0600)
	reject("other member")
	write(name, id.EtcdMemberName, 0600)
	restart = "always"
	reject("restart enabled")
	restart = "no"
	state = "enabled"
	reject("boot enabled")
	state = "disabled"
	write(drop, "", 0644)
	reject("missing override")
	write(drop, restartFence, 0644)
	for _, change := range []func(*removalMarker){
		func(m *removalMarker) { m.Disabled = false },
		func(m *removalMarker) { m.NodeUID = m.OperationID },
		func(m *removalMarker) { m.OperationID = m.NodeID },
		func(m *removalMarker) { m.Service.Start++ },
	} {
		other := bound
		change(&other)
		persist(other)
		reject("altered durable marker")
	}
	persist(bound)
	service = strings.Replace(service, "12345678", "87654321", 1)
	reject("new service invocation")
	service = serviceFixture(child.Process.Pid)
	if err := attempt(); err != nil {
		t.Fatal(err)
	}
	err = child.Wait()
	if err == nil || child.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Fatalf("expected graceful SIGTERM, got %v", err)
	}
}
