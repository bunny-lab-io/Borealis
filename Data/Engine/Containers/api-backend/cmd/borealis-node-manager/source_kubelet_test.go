package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const sourceKubeletServiceFixture = "Id=k3s.service\nMainPID=42\nInvocationID=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\nActiveState=active\nSubState=running\n"
const sourceKubeletUnixHeader = "Num       RefCount Protocol Flags    Type St Inode Path\n"

func sourceKubeletStatFixture(ticks string) string {
	return "42 (k3s (server)) S " + strings.Repeat("0 ", 18) + ticks + " 0\n"
}
func sourceKubeletUnixFixture(root string) string {
	return sourceKubeletUnixHeader + "0000000000000000: 00000002 00000000 00010000 0001 01 123 " + root + clusterbootstrap.KubeletPodResourcesSuffix + "\n"
}

func TestSourceKubeletServiceAndListenerBoundaries(t *testing.T) {
	for _, mode := range []string{"valid", "inactive", "dead", "alias", "zero pid", "pid syntax", "zero invocation", "invocation case", "duplicate", "unknown", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			raw := sourceKubeletServiceFixture
			switch mode {
			case "inactive":
				raw = strings.Replace(raw, "ActiveState=active", "ActiveState=activating", 1)
			case "dead":
				raw = strings.Replace(raw, "SubState=running", "SubState=dead", 1)
			case "alias":
				raw = strings.Replace(raw, "Id=k3s.service", "Id=other.service", 1)
			case "zero pid":
				raw = strings.Replace(raw, "MainPID=42", "MainPID=0", 1)
			case "pid syntax":
				raw = strings.Replace(raw, "MainPID=42", "MainPID=042", 1)
			case "zero invocation":
				raw = strings.Replace(raw, strings.Repeat("a", 32), strings.Repeat("0", 32), 1)
			case "invocation case":
				raw = strings.Replace(raw, strings.Repeat("a", 32), strings.Repeat("A", 32), 1)
			case "duplicate":
				raw += "Id=k3s.service\n"
			case "unknown":
				raw += "Environment=private\n"
			case "oversize":
				raw += strings.Repeat(" ", 4096)
			}
			got, err := parseSourceKubeletService([]byte(raw))
			if mode == "valid" {
				if err != nil || got.pid != 42 {
					t.Fatal(err)
				}
			} else if err != clusterbootstrap.ErrPreparationConfig || got != (sourceKubeletService{}) {
				t.Fatal("unsafe service metadata")
			}
		})
	}
	for _, root := range []string{"/var/lib/kubelet", "/srv/custom kubelet", "/var/lib/rancher/k3s/agent/kubelet"} {
		got, inode, err := parseSourceUnixListener([]byte(sourceKubeletUnixFixture(root)), map[uint64]string{123: "5"}, clusterbootstrap.KubeletPodResourcesSuffix)
		if err != nil || got != root || inode != 123 {
			t.Fatalf("custom observed root: %q %v", root, err)
		}
	}
	for _, mode := range []string{"unowned", "connected", "datagram", "protocol", "not listening", "duplicate", "relative", "noncanonical", "root", "too long", "control", "missing", "bad header", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			raw := sourceKubeletUnixFixture("/var/lib/kubelet")
			owned := map[uint64]string{123: "5"}
			switch mode {
			case "unowned":
				owned = map[uint64]string{124: "5"}
			case "connected":
				raw = strings.Replace(raw, "0001 01", "0001 03", 1)
			case "datagram":
				raw = strings.Replace(raw, "0001 01", "0002 01", 1)
			case "protocol":
				raw = strings.Replace(raw, "00000000 00010000", "00000001 00010000", 1)
			case "not listening":
				raw = strings.Replace(raw, "00010000", "00000000", 1)
			case "duplicate":
				raw += strings.Split(raw, "\n")[1] + "\n"
			case "relative":
				raw = strings.Replace(raw, "/var/lib/kubelet", "relative", 1)
			case "noncanonical":
				raw = strings.Replace(raw, "/var/lib/kubelet", "/var/../lib/kubelet", 1)
			case "root":
				raw = strings.Replace(raw, "/var/lib/kubelet", "", 1)
			case "too long":
				raw = strings.Replace(raw, "/var/lib/kubelet", "/"+strings.Repeat("x", 100), 1)
			case "control":
				raw = strings.Replace(raw, "/var/lib/kubelet", "/var/\x00kubelet", 1)
			case "missing":
				raw = sourceKubeletUnixHeader
			case "bad header":
				raw = strings.Replace(raw, "Inode Path", "Wrong", 1)
			case "oversize":
				raw += strings.Repeat(" ", 1<<20)
			}
			root, inode, err := parseSourceUnixListener([]byte(raw), owned, clusterbootstrap.KubeletPodResourcesSuffix)
			if err != clusterbootstrap.ErrPreparationConfig || root != "" || inode != 0 {
				t.Fatal("unsafe listener accepted")
			}
		})
	}
}

func TestSourceKubeletObserverRechecksProcessAndService(t *testing.T) {
	for mode, want := range map[string]string{
		"valid":                           "",
		"custom root":                     "",
		"service failure":                 "initial service_read",
		"repeat service failure":          "repeat service_read",
		"service restart":                 "repeat service_identity_changed",
		"service stopped":                 "repeat service_state",
		"process restarted":               "repeat process_identity_changed",
		"socket replaced":                 "repeat process_identity_changed",
		"CSI socket replaced":             "repeat process_identity_changed",
		"CSI directory replaced":          "repeat process_identity_changed",
		"CSI permissions changed":         "repeat process_identity_changed",
		"root changed":                    "repeat csi_path",
		"socket closed":                   "repeat pod_resources_listener",
		"mount namespace changed":         "repeat host_namespace",
		"network namespace changed":       "repeat host_namespace",
		"executable changed":              "repeat executable_proof",
		"process UID changed":             "repeat process_uid",
		"host root changed":               "repeat csi_path",
		"zombie":                          "repeat process_start",
		"missing process":                 "repeat process_stat_read",
		"executable proof rejected":       "initial executable_proof",
		"executable replaced during hash": "initial executable_recheck",
		"CSI listener failure":            "initial csi_listener_capture",
		"CSI listener recheck failure":    "initial csi_listener_recheck",
		"CSI repeat typed":                "repeat csi_listener_capture predicate=membership_csi_process_changed",
		"CSI recheck typed":               "initial csi_listener_recheck predicate=membership_csi_process_changed",
		"CSI unknown typed":               "initial csi_listener_capture",
		"canceled":                        "repeat scope",
	} {
		t.Run(mode, func(t *testing.T) {
			proc := t.TempDir()
			root := "/var/lib/kubelet"
			if mode == "custom root" {
				root = "/srv/observed root"
			}
			write := func(name, value string) {
				t.Helper()
				p := filepath.Join(proc, name)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(name, target string) {
				t.Helper()
				p := filepath.Join(proc, name)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, p); err != nil {
					t.Fatal(err)
				}
			}
			replaceLink := func(name, target string) {
				t.Helper()
				if err := os.Remove(filepath.Join(proc, name)); err != nil {
					t.Fatal(err)
				}
				link(name, target)
			}
			write("42/stat", sourceKubeletStatFixture("100"))
			write("42/status", "Name:\tk3s\nUid:\t0\t0\t0\t0\n")
			write("42/net/unix", sourceKubeletUnixFixture(root))
			link("42/fd/5", "socket:[123]")
			write("host-net", "namespace")
			write("host-mnt", "namespace")
			write("other", "other")
			for _, pid := range []string{"1", "42"} {
				link(pid+"/root", proc)
				link(pid+"/ns/net", filepath.Join(proc, "host-net"))
				link(pid+"/ns/mnt", filepath.Join(proc, "host-mnt"))
			}
			link("42/exe", "/usr/bin/true")
			makeSourceCSISocket(t, proc, root)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			read := func(context.Context) ([]byte, error) {
				calls++
				raw := sourceKubeletServiceFixture
				if mode == "service failure" || mode == "repeat service failure" && calls == 2 {
					return nil, errors.New("private service diagnostic")
				}
				if calls == 2 {
					switch mode {
					case "CSI socket replaced":
						if err := os.Rename(filepath.Join(proc, root+clusterbootstrap.KubeletCSISocketSuffix), filepath.Join(proc, root+clusterbootstrap.KubeletCSISocketSuffix)+"-old"); err != nil {
							t.Fatal(err)
						}
						makeSourceCSISocket(t, proc, root)
					case "CSI directory replaced":
						dir := filepath.Join(proc, root+clusterbootstrap.KubeletCSIDirectorySuffix)
						if err := os.Rename(dir, dir+"-old"); err != nil {
							t.Fatal(err)
						}
						makeSourceCSISocket(t, proc, root)
					case "CSI permissions changed":
						if err := os.Chmod(filepath.Join(proc, root+clusterbootstrap.KubeletCSISocketSuffix), 0777); err != nil {
							t.Fatal(err)
						}
					case "service restart":
						raw = strings.Replace(raw, strings.Repeat("a", 32), strings.Repeat("b", 32), 1)
					case "service stopped":
						raw = strings.Replace(raw, "ActiveState=active", "ActiveState=inactive", 1)
					case "process restarted":
						write("42/stat", sourceKubeletStatFixture("101"))
					case "socket replaced":
						write("42/net/unix", strings.Replace(sourceKubeletUnixFixture(root), " 123 ", " 124 ", 1))
						replaceLink("42/fd/5", "socket:[124]")
					case "socket closed":
						write("42/net/unix", sourceKubeletUnixHeader)
						if err := os.Remove(filepath.Join(proc, "42/fd/5")); err != nil {
							t.Fatal(err)
						}
					case "root changed":
						write("42/net/unix", sourceKubeletUnixFixture("/other/root"))
					case "mount namespace changed":
						replaceLink("42/ns/mnt", filepath.Join(proc, "other"))
					case "network namespace changed":
						replaceLink("42/ns/net", filepath.Join(proc, "other"))
					case "executable changed":
						replaceLink("42/exe", "/usr/bin/false")
					case "process UID changed":
						write("42/status", "Uid:\t1\t1\t1\t1\n")
					case "host root changed":
						if err := os.Mkdir(filepath.Join(proc, "new-root"), 0700); err != nil {
							t.Fatal(err)
						}
						replaceLink("42/root", filepath.Join(proc, "new-root"))
						replaceLink("1/root", filepath.Join(proc, "new-root"))
					case "zombie":
						write("42/stat", strings.Replace(sourceKubeletStatFixture("100"), ") S ", ") Z ", 1))
					case "missing process":
						if err := os.Remove(filepath.Join(proc, "42/stat")); err != nil {
							t.Fatal(err)
						}
					case "canceled":
						cancel()
					}
				}
				return []byte(raw), nil
			}
			// Small root-owned system binary models the reviewed executable. The
			// native hash verifier still reads the descriptor selected by the observer.
			fixture, fixtureErr := os.ReadFile("/usr/bin/true")
			if fixtureErr != nil {
				t.Fatal(fixtureErr)
			}
			digest := sha256.Sum256(fixture)
			pin := clusterbootstrap.K3sAssetPin{Name: "bin/k3s", Size: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:])}
			checks := 0
			check := func(ctx context.Context, file *os.File) error {
				checks++
				if mode == "executable proof rejected" {
					return clusterbootstrap.ErrPreparationConfig
				}
				err := hashSourceKubeletExecutable(ctx, file, pin)
				if mode == "executable replaced during hash" && checks == 1 {
					replaceLink("42/exe", "/usr/bin/false")
				}
				return err
			}
			var diagnostic bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&diagnostic)
			defer log.SetOutput(previous)
			got, err := observeSourceKubelet(ctx, proc, read, check, func(context.Context, string, *sourceCSIPath) (*sourceCSIListenerObservation, error) {
				if mode == "CSI repeat typed" && calls == 2 {
					return nil, clusterbootstrap.MembershipFailure("membership_csi_process_changed")
				}
				if mode == "CSI unknown typed" {
					return nil, clusterbootstrap.MembershipFailure("membership_csi_private")
				}
				if mode == "CSI listener failure" {
					return nil, errors.New("private listener diagnostic")
				}
				recheck := func(context.Context) error {
					if mode == "CSI recheck typed" {
						return clusterbootstrap.MembershipFailure("membership_csi_process_changed")
					}
					if mode == "CSI listener recheck failure" {
						return errors.New("private listener diagnostic")
					}
					return nil
				}
				return &sourceCSIListenerObservation{value: sourceCSIListenerFixture(), recheck: recheck, close: func() {}}, nil
			})
			if want == "" {
				if diagnostic.Len() != 0 || err != nil || got.Validate() != nil || got.Root != root || got.PID != 42 || got.StartTicks != 100 || got.ListenerInode != 123 || calls != 2 || checks != 2 {
					t.Fatalf("native projection %+v %v", got, err)
				}
				return
			}
			var wantErr error = clusterbootstrap.ErrPreparationConfig
			if mode == "CSI repeat typed" || mode == "CSI recheck typed" {
				wantErr = clusterbootstrap.MembershipFailure("membership_csi_process_changed")
			}
			if err != wantErr || got != (clusterbootstrap.SourceKubelet{}) {
				t.Fatalf("unsafe observation: %+v %v", got, err)
			}
			wantRead, wantCheck, _ := strings.Cut(want, " ")
			suffix := "source kubelet observation rejected read=" + wantRead + " check=" + wantCheck + "\n"
			if !strings.HasSuffix(diagnostic.String(), suffix) || strings.Count(diagnostic.String(), "\n") != 1 || strings.Contains(diagnostic.String(), "private") {
				t.Errorf("expected one sanitized rejection %q; got %q", suffix, diagnostic.String())
			}
		})
	}
}

func TestSourceKubeletListenerRealKernelTable(t *testing.T) {
	root, err := os.MkdirTemp("", "borealis-kubelet-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, "pod-resources")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "kubelet.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	file, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fd := strconv.FormatUint(uint64(file.Fd()), 10)
	link, err := os.Readlink("/proc/self/fd/" + fd)
	if err != nil {
		t.Fatal(err)
	}
	var inode uint64
	if _, err = fmt.Sscanf(link, "socket:[%d]", &inode); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("/proc/self/net/unix")
	if err != nil {
		t.Fatal(err)
	}
	got, observed, err := parseSourceUnixListener(raw, map[uint64]string{inode: fd}, clusterbootstrap.KubeletPodResourcesSuffix)
	if err != nil || got != root || observed != inode {
		t.Fatalf("real kernel listener %q %d %v", got, observed, err)
	}
}

func TestAtomicPodResourcesEndpoint(t *testing.T) {
	root, err := os.MkdirTemp("", "podresources-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, "pod-resources")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	bindName := filepath.Join(dir, "77603520")
	canonical := filepath.Join(dir, "kubelet.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: bindName, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Rename(bindName, canonical); err != nil {
		t.Fatal(err)
	}
	file, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var inode uint64
	fd := strconv.Itoa(int(file.Fd()))
	link, err := os.Readlink("/proc/self/fd/" + fd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Sscanf(link, "socket:[%d]", &inode); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	path, err := captureSourceSocketPath(ctx, "/", canonical)
	if err != nil {
		t.Fatal(err)
	}
	defer path.close()
	peer, err := connectSourceCSIPeer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	table, err := os.ReadFile("/proc/self/net/unix")
	if err != nil {
		t.Fatal(err)
	}
	binding, observed, err := findSourceUnixBinding(table, map[uint64]string{inode: fd}, clusterbootstrap.KubeletPodResourcesSuffix)
	if err != nil || observed != inode || binding != bindName || int(peer.cred.Pid) != os.Getpid() || !peer.matchesBinding(binding) || peer.matchesBinding(canonical) {
		t.Fatal("canonical path did not identify the originally bound listener")
	}
	if err := os.Rename(canonical, canonical+".old"); err != nil {
		t.Fatal(err)
	}
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: canonical, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if path.recheckSocket(ctx, "/", canonical) == nil {
		t.Fatal("accepted replaced endpoint")
	}
}

func TestSourceCSIActiveStreams(t *testing.T) {
	const header = sourceKubeletUnixHeader
	row := "0000000000000000: 00000002 00000000 "
	active := row + "00000000 0001 03 999 //csi/csi.sock\n"
	listen := row + "00010000 0001 01 123 //csi/csi.sock\n"
	owned := map[uint64]string{999: "1", 123: "2", 456: "3"}
	for _, data := range []string{listen + active, active + listen} {
		root, inode, err := parseSourceUnixListener([]byte(header+data), owned, "/csi.sock")
		if err != nil || root != "/csi" || inode != 123 {
			t.Fatal("lost pinned Longhorn listener")
		}
	}
	for _, data := range []string{active, listen + strings.Replace(listen, "01 123", "01 456", 1), strings.Replace(listen, "//csi", "///csi", 1)} {
		if _, _, err := parseSourceUnixListener([]byte(header+data), owned, "/csi.sock"); err == nil {
			t.Fatal("accepted missing or ambiguous listener")
		}
	}
}
