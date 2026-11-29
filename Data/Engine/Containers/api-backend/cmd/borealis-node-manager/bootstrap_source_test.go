package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestBootstrapControlInputInterruptsInheritedPipe(t *testing.T) {
	// Match systemd-run --pipe: stdin starts in blocking mode and the SSH
	// peer keeps its write end open until the helper returns.
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	inherited := os.NewFile(uintptr(fds[0]), "inherited stdin")
	defer inherited.Close()
	defer unix.Close(fds[1])
	input, err := bootstrapControlInput(inherited)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	var frame [1]byte
	if err := input.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Read(frame[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected interruptible read with peer still connected, got %v", err)
	}
	if err := input.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := input.Read(frame[:])
		result <- err
	}()
	input.Close()
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected closed control input, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("read did not exit while peer held stdin open")
	}
}

func TestBootstrapSourceScratchRequiresOwnedPreparationWrapper(t *testing.T) {
	valid := "/opt/borealis-bootstrap-root.aB12345678/manager"
	for _, mode := range []string{"valid", "old tmp wrapper", "direct opt", "other wrapper", "short suffix", "bad suffix", "other executable", "unclean path", "unsafe directory", "missing observer"} {
		t.Run(mode, func(t *testing.T) {
			path, calls := valid, 0
			safe := func(parent string) error {
				calls++
				if parent != filepath.Dir(valid) {
					t.Fatal("checked unrelated scratch parent", parent)
				}
				if mode == "unsafe directory" {
					return errors.New("unsafe")
				}
				return nil
			}
			switch mode {
			case "old tmp wrapper":
				path = strings.Replace(valid, "/opt/", "/var/tmp/", 1)
			case "direct opt":
				path = "/opt/manager"
			case "other wrapper":
				path = strings.Replace(valid, "bootstrap-root", "ssh-bootstrap", 1)
			case "short suffix":
				path = strings.Replace(valid, "aB12345678", "aB1234567", 1)
			case "bad suffix":
				path = strings.Replace(valid, "aB12345678", "aB1234567-", 1)
			case "other executable":
				path = strings.Replace(valid, "/manager", "/other", 1)
			case "unclean path":
				path = strings.Replace(valid, "/manager", "/./manager", 1)
			case "missing observer":
				safe = nil
			}
			parent, err := bootstrapSourceScratch(path, safe)
			if mode == "valid" {
				if err != nil || parent != filepath.Dir(valid) || calls != 1 {
					t.Fatal("owned wrapper rejected", parent, err, calls)
				}
			} else if err == nil || parent != "" || calls != 0 && mode != "unsafe directory" {
				t.Fatal("unowned/unsafe scratch accepted", parent, err, calls)
			}
		})
	}
}

func TestBootstrapSourceNativeProofBindings(t *testing.T) {
	r := identityRuntimeRequestFixture()
	expected := clusterbootstrap.PreparationExpected{
		Source: clusterbootstrap.Expected{Repository: r.Repository, Release: r.Release, SourceSHA: r.SourceSHA, AllowQualification: true}, Target: r.Binding,
		CohortSHA256: strings.Repeat("c", 64), TargetBootID: "55555555-5555-4555-8555-555555555555", KubeSystemUID: "66666666-6666-4666-8666-666666666666",
		ControlPlaneVIP: "192.168.3.248", EdgeVIP: "192.168.3.249", ManagementCIDR: "192.168.3.0/24", K3sVersion: "v1.36.3+k3s1", PodCIDR: "10.42.0.0/16", ServiceCIDR: "10.43.0.0/16",
		PeerAddresses: []string{"192.168.3.250", "192.168.3.251", "192.168.3.252"},
	}
	request, err := clusterbootstrap.NewPreparationSessionRequest(expected, r.ManagerSHA256, r.Nonce, "stage_source")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"valid", "invalid request", "missing observer", "host", "host drift", "boot", "boot drift", "paths", "paths drift", "unit", "cancel", "cancel during unit"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancel" {
				cancel()
			}
			want := request
			if mode == "invalid request" {
				want.Action = "join_cluster"
			}
			hosts, boots, paths, units := 0, 0, 0, 0
			observers := bootstrapSourceObservers{
				host: func(_ context.Context, got clusterbootstrap.SessionRequest) error {
					hosts++
					if got != r {
						t.Fatal("helper or host request substituted")
					}
					if mode == "host" || mode == "host drift" && hosts == 2 {
						return errors.New("private host error")
					}
					return nil
				},
				boot: func() (string, error) {
					boots++
					if mode == "boot" || mode == "boot drift" && boots == 2 {
						return "other\n", nil
					}
					return expected.TargetBootID + "\n", nil
				},
				paths: func(action string, destination bool) error {
					paths++
					if action != "stage_source" || !destination {
						t.Fatal("path scope substituted")
					}
					if mode == "paths" || mode == "paths drift" && paths == 2 {
						return errors.New("private path error")
					}
					return nil
				},
				units: func(_ context.Context) error {
					units++
					if mode == "unit" {
						return bootstrapSourceStage("k3s.service")
					}
					if mode == "cancel during unit" {
						cancel()
					}
					return nil
				},
			}
			if mode == "missing observer" {
				observers.boot = nil
			}
			err := verifyBootstrapSourceWith(ctx, want, true, observers)
			if (err == nil) != (mode == "valid") {
				t.Fatal("unexpected native proof", err)
			}
			if err != nil {
				var stage bootstrapSourceStage
				if !errors.As(err, &stage) || !errors.Is(err, errBootstrapSource) || strings.Contains(err.Error(), "private") {
					t.Fatal("missing sanitized failure stage", err)
				}
				if mode == "unit" && stage != "k3s.service" || mode == "paths drift" && stage != "host_paths_recheck" {
					t.Fatal("incorrect failing sub-check", stage)
				}
			}
			if mode == "valid" && (hosts != 2 || boots != 2 || paths != 2 || units != 1) {
				t.Fatal("missing repeated proof")
			}
			if (mode == "invalid request" || mode == "missing observer" || mode == "cancel") && hosts != 0 {
				t.Fatal("host accessed without valid request")
			}
		})
	}
}

func TestBootstrapSourcePaths(t *testing.T) {
	for _, mode := range []string{"fresh", "reconcile_source_absent", "reconcile", "prepare_runtime_identity", "complete_runtime_identity", "reconcile_runtime_identity", "prepare_prejoin_identity_root", "reconcile_prejoin_identity_root", "install_prejoin_identity", "reconcile_prejoin_identity", "missing account source", "occupied", "symlink", "unsafe ancestor", "file ancestor", "runtime", "missing source", "unknown action"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			if err := os.Mkdir(filepath.Join(base, "opt"), 0755); err != nil {
				t.Fatal(err)
			}
			action := "stage_source"
			switch mode {
			case "reconcile_source_absent":
				action = mode
			case "reconcile", "occupied", "prepare_runtime_identity", "complete_runtime_identity", "reconcile_runtime_identity", "prepare_prejoin_identity_root", "reconcile_prejoin_identity_root", "install_prejoin_identity", "reconcile_prejoin_identity":
				if err := os.Mkdir(filepath.Join(base, "opt", "Borealis"), 0755); err != nil {
					t.Fatal(err)
				}
				if mode == "reconcile" {
					action = "reconcile_source"
				}
				if strings.HasSuffix(mode, "runtime_identity") || strings.Contains(mode, "prejoin") {
					action = mode
				}
			case "symlink":
				if err := os.Symlink(t.TempDir(), filepath.Join(base, "opt", "Borealis")); err != nil {
					t.Fatal(err)
				}
			case "unsafe ancestor":
				if err := os.Chmod(filepath.Join(base, "opt"), 0777); err != nil {
					t.Fatal(err)
				}
			case "file ancestor":
				if err := os.WriteFile(filepath.Join(base, "etc"), []byte("preserve"), 0600); err != nil {
					t.Fatal(err)
				}
			case "runtime":
				if err := os.MkdirAll(filepath.Join(base, "var", "lib", "rancher", "k3s"), 0755); err != nil {
					t.Fatal(err)
				}
			case "missing source":
				action = "reconcile_source"
			case "missing account source":
				action = "prepare_runtime_identity"
			case "unknown action":
				action = "join_cluster"
			}
			root, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			err = verifyBootstrapSourcePaths(root, action, true)
			if (err == nil) != (mode == "fresh" || mode == "reconcile_source_absent" || mode == "reconcile" || strings.HasSuffix(mode, "runtime_identity") || strings.Contains(mode, "prejoin")) {
				t.Fatal("unsafe path evidence accepted", err)
			}
			if mode == "occupied" && verifyBootstrapSourcePaths(root, action, false) != nil {
				t.Fatal("post-publication authority incorrectly requires absent source")
			}
		})
	}
}

func TestBootstrapSourceUnits(t *testing.T) {
	valid := "LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nControlPID=0\nNeedDaemonReload=no\nJob=\n"
	if validateBootstrapAbsentUnit(valid) != nil {
		t.Fatal("absent unit rejected")
	}
	for _, raw := range []string{
		strings.Replace(valid, "not-found", "loaded", 1), strings.Replace(valid, "inactive", "active", 1),
		strings.Replace(valid, "dead", "running", 1), strings.Replace(valid, "MainPID=0", "MainPID=1", 1),
		strings.Replace(valid, "ControlPID=0", "ControlPID=2", 1), strings.Replace(valid, "NeedDaemonReload=no", "NeedDaemonReload=yes", 1),
		strings.Replace(valid, "Job=", "Job=3", 1), valid + "Job=\n", strings.TrimSuffix(valid, "Job=\n"), valid + "Unexpected=1\n", valid[:len(valid)-1],
	} {
		if validateBootstrapAbsentUnit(raw) == nil {
			t.Fatal("unknown or active unit accepted")
		}
	}
}

func TestBootstrapAbsentUnitInventory(t *testing.T) {
	units := []string{"k3s.service", "k3s-agent.service", "borealis-node-manager.service"}
	fields := "LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nControlPID=0\nNeedDaemonReload=no\nJob=\n"
	records := []string{"Id=" + units[2] + "\n" + fields, "Id=" + units[0] + "\n" + fields, "Id=" + units[1] + "\n" + fields}
	valid := strings.Join(records, "\n")
	if err := validateBootstrapAbsentUnits(valid, units); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Join(records[:2], "\n"), valid + "\n" + records[0],
		strings.Replace(valid, units[0], units[1], 1), strings.Replace(valid, units[1], "foreign.service", 1),
		strings.Replace(valid, "Id=", "Other=", 1), strings.Replace(valid, "Id=", "Id=k3s.service\nId=", 1),
		strings.Replace(valid, "NeedDaemonReload=no", "NeedDaemonReload=yes", 1),
		strings.Replace(valid, "MainPID=0", "MainPID=23", 1),
	} {
		if validateBootstrapAbsentUnits(bad, units) == nil {
			t.Fatal("accepted incomplete or changed unit inventory")
		}
	}
}

func TestBootstrapInspectionJournalFields(t *testing.T) {
	// Use a Unix datagram receiver as journald does, independently of SSH.
	path := filepath.Join(t.TempDir(), "journal")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	writeBootstrapInspectionFailure(path, "k3s.service", 25*time.Millisecond)
	var packet [512]byte
	n, err := conn.Read(packet[:])
	want := "PRIORITY=4\nSYSLOG_IDENTIFIER=borealis-native-inspection\nMESSAGE=Native progress inspection failed at k3s.service after 25ms\n"
	if err != nil || string(packet[:n]) != want {
		t.Fatalf("unexpected journal datagram: %q, %v", packet[:n], err)
	}
}

func TestBootstrapNativeCheckpointKeepsOnlyPublicCorrelation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	request := identityRuntimeRequestFixture()
	binding := request.Binding
	if err := binding.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"entered", "completed", "failed"} {
		writeBootstrapSessionEvent(path, binding, "stage_source", "native_action", status, "none_observed", 26*time.Millisecond)
		var packet [512]byte
		n, err := conn.Read(packet[:])
		if err != nil {
			t.Fatal(err)
		}
		line := string(packet[:n])
		for _, want := range []string{binding.OperationID, binding.TargetID, "action=stage_source", "status=" + status, "elapsed_ms=26"} {
			if !strings.Contains(line, want) {
				t.Fatal("missing journal field", want)
			}
		}
		for _, private := range []string{binding.HolderID, binding.HostKeyFingerprint, binding.MachineID, request.Nonce} {
			if strings.Contains(line, private) {
				t.Fatal("private binding field reached journal")
			}
		}
	}
}
