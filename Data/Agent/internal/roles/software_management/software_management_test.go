package softwaremanagement

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseLinuxPackagesDedupeAndSort(t *testing.T) {
	rows := parseLinuxPackages("zlib\t1.2\tinstalled\nbash\t5.2\tinstalled\nbash\t5.2\tinstalled\nremoved\t3\tconfig-files\npending\t2\tunpacked\ntruncated\t1\n", "dpkg")
	if len(rows) != 2 {
		t.Fatalf("row count = %d, want 2: %#v", len(rows), rows)
	}
	if rows[0].Name != "bash" || rows[0].Version != "5.2" || rows[0].Source != "dpkg" {
		t.Fatalf("first row = %#v", rows[0])
	}
	if rows[1].Name != "zlib" {
		t.Fatalf("second row = %#v", rows[1])
	}
}

func TestParseWindowsSoftwareSingleObject(t *testing.T) {
	raw := `{"name":"Example App","version":"1.0","source":"registry","metadata":{"publisher":"Example Co","estimated_size_kb":1024,"windows_installer":true,"install_date":"20240115","install_date_source":"uninstall_key_last_write_time","install_date_confidence":"estimated","empty":""}}`
	rows, err := parseWindowsSoftware(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("row count = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.Name != "Example App" || row.Version != "1.0" || row.Source != "local_installed" {
		t.Fatalf("row = %#v", row)
	}
	if row.Metadata["publisher"] != "Example Co" || row.Metadata["windows_installer"] != true {
		t.Fatalf("metadata = %#v", row.Metadata)
	}
	if row.Metadata["install_date"] != "20240115" || row.Metadata["install_date_source"] != "uninstall_key_last_write_time" || row.Metadata["install_date_confidence"] != "estimated" {
		t.Fatalf("install date metadata = %#v", row.Metadata)
	}
	if _, ok := row.Metadata["empty"]; ok {
		t.Fatalf("empty metadata was retained: %#v", row.Metadata)
	}
}

func TestWindowsSoftwareInventoryScriptCollectsInstallDateFallbacks(t *testing.T) {
	script := windowsSoftwareInventoryScript()
	for _, expected := range []string{
		"registry_install_date",
		"RegQueryInfoKey",
		"WindowsInstaller.Installer",
		"uninstall_key_last_write_time",
		"install_location_creation_time",
		"install_date_confidence",
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("script missing %q", expected)
		}
	}
}

func TestParseWindowsSoftwareSuppressesUltraVNCWrapperNoise(t *testing.T) {
	raw := `[
  {"name":"UltraVNC","version":"1.8.2.1","source":"registry","metadata":{"estimated_size_kb":27000}},
  {"name":"UltraVNC - UNREGISTERED - Wrapped using MSI Wrapper from www.exemsi.com","version":"1.8.2.1","source":"registry","metadata":{"estimated_size_kb":6500}}
]`
	rows, err := parseWindowsSoftware(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("row count = %d, want 1: %#v", len(rows), rows)
	}
	if rows[0].Name != "UltraVNC" {
		t.Fatalf("unexpected row survived: %#v", rows[0])
	}
}

func TestHandleRefreshRequestRejectsInvalidPayloads(t *testing.T) {
	manager := New(nil, "test-host", "system")
	manager.supported = true
	response, err := manager.HandleRefreshRequest(context.Background(), map[string]any{
		"hostname": "other-host",
		"reason":   "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := response.(map[string]any)
	if payload["ok"] != false || payload["error"] != "not_for_host" {
		t.Fatalf("response = %#v", payload)
	}
	manager.supported = false
	manager.unsupportedReason = "unsupported"
	response, err = manager.HandleRefreshRequest(context.Background(), map[string]any{
		"hostname": "test-host",
		"reason":   "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload = response.(map[string]any)
	if payload["ok"] != false || payload["error"] != "unsupported_platform" {
		t.Fatalf("response = %#v", payload)
	}
}

func TestRefreshPublishesLinuxInventory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux inventory command wiring")
	}
	for _, tc := range []struct{ tool, source, command, output string }{
		{"dpkg-query", "dpkg", "dpkg-query -W -f=${Package}\t${Version}\t${db:Status-Status}", "bash\t5.2\tinstalled\ncoreutils\t9.1\tinstalled\nremoved\t2\tconfig-files\n"},
		{"rpm", "rpm", "rpm -qa --qf %{NAME}\t%{VERSION}-%{RELEASE}", "bash\t5.2\ncoreutils\t9.1\n"},
		{"pacman", "pacman", "pacman -Q", "bash 5.2\ncoreutils 1:9.1-2\n"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.tool), []byte("#!/bin/sh\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			manager := New(nil, "test-host", "system")
			if !manager.supported {
				t.Fatal(manager.unsupportedReason)
			}
			commands := []string{}
			manager.runner = func(_ context.Context, _ time.Duration, name string, args ...string) (commandResult, error) {
				commands = append(commands, strings.TrimSpace(name+" "+strings.Join(args, " ")))
				return commandResult{Stdout: tc.output, ExitCode: 0}, nil
			}
			published := make(chan []Software, 1)
			manager.publisher = func(_ context.Context, snapshot Snapshot) error {
				published <- snapshot.Software
				return nil
			}
			if err := manager.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			select {
			case rows := <-published:
				version := "9.1"
				if tc.source == "pacman" {
					version = "1:9.1-2"
				}
				if len(rows) != 2 || rows[1].Name != "coreutils" || rows[1].Version != version || rows[1].Source != tc.source || rows[0].Name != "bash" || rows[0].Version != "5.2" || rows[0].Source != tc.source {
					t.Fatalf("published rows = %#v", rows)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("software inventory was not published")
			}
			if len(commands) != 1 || commands[0] != tc.command {
				t.Fatalf("commands = %v", commands)
			}
		})
	}
}

func TestParseDisplayIconResource(t *testing.T) {
	parsed, ok := parseDisplayIconResource(`"C:\Program Files\App\app.exe",1`)
	if !ok {
		t.Fatalf("expected display icon resource")
	}
	if parsed.FilePath != `C:\Program Files\App\app.exe` || parsed.IconIndex != 1 {
		t.Fatalf("parsed = %#v", parsed)
	}
	parsed, ok = parseDisplayIconResource(`C:\Program Files\App\app.dll,-2`)
	if !ok || parsed.FilePath != `C:\Program Files\App\app.dll` || parsed.IconIndex != -2 {
		t.Fatalf("parsed dll = %#v ok=%t", parsed, ok)
	}
}

func TestApplySoftwareIconOverrides(t *testing.T) {
	rows := []Software{
		{
			Name:    "Example App",
			Version: "1.0",
			Source:  "local_installed",
			Metadata: map[string]any{
				"display_icon": `C:\Old\app.exe`,
				"icon_hash":    "old",
			},
		},
	}
	rows = applySoftwareIconOverrides(rows, []map[string]any{
		{
			"name":         "Example App",
			"display_icon": `C:\New\app.exe,0`,
			"rule_id":      "rule-1",
		},
	})
	metadata := rows[0].Metadata
	if metadata["display_icon"] != `C:\New\app.exe,0` || metadata["original_display_icon"] != `C:\Old\app.exe` {
		t.Fatalf("metadata = %#v", metadata)
	}
	if metadata["display_icon_override_rule_id"] != "rule-1" {
		t.Fatalf("metadata = %#v", metadata)
	}
}

func TestSoftwareIconSignatureIncludesDisplayIcon(t *testing.T) {
	rows := []Software{{Name: "Example", Source: "local_installed", Metadata: map[string]any{"display_icon": "a.exe"}}}
	first := softwareIconSignature(rows)
	rows[0].Metadata["display_icon"] = "b.exe"
	second := softwareIconSignature(rows)
	if first == second {
		t.Fatalf("signature did not change")
	}
}

func TestTrackedRefreshCallbacksStayWithTheirScan(t *testing.T) {
	m := New(nil, "test-host", "system")
	m.supported = true
	m.loopRunning = true
	firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	firstReturned := make(chan error, 1)
	callback := func(ch chan error) func(error) { return func(err error) { _ = m.Health(); ch <- err } }
	request := map[string]any{"hostname": "test-host", "reason": "tracked"}
	if ack, err := m.HandleRefreshRequestWithCompletion(context.Background(), request, callback(firstDone)); err != nil || ack.(map[string]any)["status"] != "accepted" {
		t.Fatal("refresh not accepted", ack, err)
	}
	go func() {
		firstReturned <- m.refreshBatch(func() error { close(firstStarted); <-releaseFirst; return nil })
	}()
	<-firstStarted
	if _, err := m.HandleRefreshRequestWithCompletion(context.Background(), request, callback(secondDone)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstDone:
		t.Fatal("acceptance became terminal")
	default:
	}
	close(releaseFirst)
	if err := <-firstReturned; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("first scan lost callback")
	}
	select {
	case <-secondDone:
		t.Fatal("concurrent request consumed earlier scan")
	default:
	}
	failed := fmt.Errorf("second scan failed")
	if err := m.refreshBatch(func() error { return failed }); err != failed {
		t.Fatal(err)
	}
	select {
	case err := <-secondDone:
		if err != failed {
			t.Fatal("scan failure lost", err)
		}
	default:
		t.Fatal("second scan lost callback")
	}
	if len(m.refreshCallbacks) != 0 {
		t.Fatal("completed callbacks retained")
	}
}
