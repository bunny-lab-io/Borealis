package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestBootstrapStartedGlobalReload(t *testing.T) {
	for _, mode := range []string{"fresh", "fresh restarted", "fresh without initial PID", "dirty without initial PID", "global dirty", "already restarted", "restart during reload", "unit-only dirty", "pending drop-in", "different original", "already enabled", "pending job", "changed fragment", "lost authority", "wrong executable", "reload error", "still stale", "changed PID", "changed invocation"} {
		t.Run(mode, func(t *testing.T) {
			fresh := bootstrapStartedK3sFixture() + "NRestarts=0\n"
			service, _, _, err := bootstrapK3sReloadState([]byte(fresh))
			if err != nil {
				t.Fatal(err)
			}
			raw := strings.Replace(fresh, "NeedDaemonReload=no", "NeedDaemonReload=yes", 1)
			switch mode {
			case "fresh":
				raw = fresh
			case "fresh restarted":
				raw = strings.Replace(fresh, "NRestarts=0", "NRestarts=1", 1)
				raw = strings.Replace(raw, "MainPID=42", "MainPID=43", 1)
			case "already restarted":
				service.restarts++
				raw = strings.Replace(raw, "NRestarts=0", "NRestarts=1", 1)
			case "fresh without initial PID":
				service = bootstrapK3sStartAck{}
				raw = fresh
			case "dirty without initial PID":
				service = bootstrapK3sStartAck{}
			case "different original":
				service.pid++
			case "already enabled":
				raw = strings.Replace(raw, "UnitFileState=disabled", "UnitFileState=enabled", 1)
			case "pending job":
				raw = strings.Replace(raw, "Job=\n", "Job=9\n", 1)
			case "changed fragment":
				raw = strings.Replace(raw, "FragmentPath=/etc/systemd/system/k3s.service", "FragmentPath=/foreign.service", 1)
			}
			global := func(context.Context) error {
				if mode == "unit-only dirty" {
					return bootstrapSourceStage("startup.systemd_global_hint")
				}
				if mode == "pending drop-in" {
					return bootstrapSourceStage("startup.systemd_unit_paths")
				}
				return nil
			}
			read := func(context.Context) ([]byte, error) { return []byte(raw), nil }
			check := func(context.Context) error {
				if mode == "lost authority" {
					return errBootstrapSource
				}
				return nil
			}
			hold := func(ctx context.Context, unit func(context.Context) ([]byte, error), consume func(func(context.Context) error) error) error {
				if mode == "wrong executable" {
					return errBootstrapSource
				}
				refresh := func(ctx context.Context) error {
					b, err := unit(ctx)
					if err != nil {
						return err
					}
					got, err := parseBootstrapStartedK3s(string(b))
					if err != nil || got != service.sourceKubeletService {
						return errBootstrapSource
					}
					return check(ctx)
				}
				if err := refresh(ctx); err != nil {
					return err
				}
				if err := consume(refresh); err != nil {
					return err
				}
				return refresh(ctx)
			}
			reloads := 0
			reload := func(ctx context.Context, guard func(context.Context) error) error {
				if err := guard(ctx); err != nil {
					return err
				}
				reloads++
				switch mode {
				case "reload error":
					return errBootstrapSource
				case "still stale":
				case "restart during reload":
					raw = strings.Replace(fresh, "NRestarts=0", "NRestarts=1", 1)
				case "changed PID":
					raw = strings.Replace(fresh, "MainPID=42", "MainPID=43", 1)
				case "changed invocation":
					raw = strings.Replace(fresh, strings.Repeat("a", 32), strings.Repeat("b", 32), 1)
				default:
					raw = fresh
				}
				return guard(ctx)
			}
			var failed bootstrapSourceStage
			ctx := context.WithValue(context.Background(), bootstrapHostStepObserverKey{}, bootstrapHostStepObserver(func(s bootstrapSourceStage, status string, _ time.Duration) {
				if status == "failed" {
					failed = s
				}
			}))
			err = settleBootstrapStartedService(ctx, service, read, global, check, hold, reload)
			if (err == nil) != (mode == "fresh" || mode == "fresh restarted" || mode == "fresh without initial PID" || mode == "global dirty") {
				t.Fatal("unproved service accepted or healthy service rejected", err)
			}
			wantReload := 0
			switch mode {
			case "global dirty", "reload error", "still stale", "restart during reload", "changed PID", "changed invocation":
				wantReload = 1
			}
			if reloads != wantReload {
				t.Fatalf("reloads=%d want %d", reloads, wantReload)
			}
			if err != nil && (failed == "" || err != failed) {
				t.Fatal("missing safe rejection", failed, err)
			}
			if _, err := parseBootstrapStartedK3s(strings.Replace(bootstrapStartedK3sFixture(), "NeedDaemonReload=no", "NeedDaemonReload=yes", 1)); err == nil {
				t.Fatal("dirty read-only proof accepted")
			}
		})
	}
}

func TestBootstrapReloadRejectsPendingUnitInputs(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const paths = "/run/systemd/system /etc/systemd/system /usr/lib/systemd/system\n"
	for _, dir := range strings.Fields(paths) {
		if err = root.MkdirAll(dir[1:], 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err = verifyBootstrapK3sReloadPaths(root, paths); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"k3s.service", "k3s.service.d", "service.d", "init.scope.d", "scope.d", "k3s.service.wants", "k3s.service.requires", "k3s.service.upholds"} {
		path := "run/systemd/system/" + name
		if err = root.Symlink("/untrusted", path); err != nil {
			t.Fatal(err)
		}
		if verifyBootstrapK3sReloadPaths(root, paths) == nil {
			t.Fatal("unloaded unit input admitted", name)
		}
		if err = root.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if verifyBootstrapK3sReloadPaths(root, "/run/systemd/system") == nil {
		t.Fatal("incomplete unit path admitted")
	}
}
