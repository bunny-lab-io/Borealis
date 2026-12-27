package patchmanagement

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseWindowsPatchInventoryPendingWUA(t *testing.T) {
	raw := `[
		{
			"kb":"5000001",
			"title":"2026-07 Cumulative Update for Windows (KB5000001)",
			"state":"not_installed",
			"source":"windows_update",
			"classification":"Security Updates",
			"severity":"Critical",
			"published_at":1783000000,
			"captured_at":1783000100,
			"metadata":{
				"is_downloaded":true,
				"is_mandatory":false,
				"requires_reboot":true,
				"update_id":"11111111-1111-1111-1111-111111111111",
				"revision_number":4
			}
		}
	]`
	rows, err := parseWindowsPatchInventory(raw)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected one row, got %d", len(rows))
	}
	row := rows[0]
	if row.KB != "KB5000001" || row.State != "pending" || row.Source != "wua_pending" {
		t.Fatalf("unexpected normalized row: %#v", row)
	}
	if row.PatchKey != "kb:KB5000001:state:pending" {
		t.Fatalf("unexpected patch key %q", row.PatchKey)
	}
	if row.Metadata["is_downloaded"] != true || row.Metadata["requires_reboot"] != true {
		t.Fatalf("pending metadata not preserved: %#v", row.Metadata)
	}
}

func TestParseWindowsPatchInventoryInstalledHotFix(t *testing.T) {
	raw := `{"hotfix_id":"KB6000001","title":"KB6000001 Security Update","state":"installed","source":"quickfixengineering","installed_on":1783000200,"captured_at":1783000300}`
	rows, err := parseWindowsPatchInventory(raw)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected one row, got %d", len(rows))
	}
	row := rows[0]
	if row.KB != "KB6000001" || row.State != "installed" || row.Source != "quick_fix_engineering" {
		t.Fatalf("unexpected installed row: %#v", row)
	}
	if row.InstalledOn != 1783000200 {
		t.Fatalf("installed_on not preserved: %d", row.InstalledOn)
	}
}

func TestParseWindowsPatchInventoryDedupeInstalledHistory(t *testing.T) {
	raw := `[
		{"kb":"KB7000001","title":"Security Update for Windows (KB7000001)","state":"installed","source":"wua_history","installed_on":1783000200,"captured_at":1783000300,"metadata":{"update_id":"22222222-2222-2222-2222-222222222222"}},
		{"kb":"7000001","title":"KB7000001 Security Update","state":"installed","source":"quick_fix_engineering","installed_on":1783000400,"captured_at":1783000500}
	]`
	rows, err := parseWindowsPatchInventory(raw)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected duplicate KB rows to merge, got %d: %#v", len(rows), rows)
	}
	row := rows[0]
	if row.Source != "quick_fix_engineering" {
		t.Fatalf("expected quick fix source to win installed duplicate, got %q", row.Source)
	}
	sources, _ := row.Metadata["sources"].([]string)
	if len(sources) != 2 {
		t.Fatalf("expected merged source list, got %#v", row.Metadata)
	}
}

func TestParseWindowsPatchInventoryNoKBFallsBackToUpdateIdentity(t *testing.T) {
	raw := `[
		{"title":"Driver update without KB","state":"pending","source":"wua_pending","metadata":{"update_id":"33333333-3333-3333-3333-333333333333","revision_number":9}},
		{"title":"Driver update without KB","state":"pending","source":"wua_pending","metadata":{"update_id":"33333333-3333-3333-3333-333333333333","revision_number":9}}
	]`
	rows, err := parseWindowsPatchInventory(raw)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected update identity fallback to dedupe, got %d", len(rows))
	}
	if !strings.HasPrefix(rows[0].PatchKey, "update:33333333-3333-3333-3333-333333333333:9:state:pending") {
		t.Fatalf("unexpected fallback key %q", rows[0].PatchKey)
	}
}

func TestPatchManagementUnsupportedHealth(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unsupported health only applies to non-Windows runtimes")
	}
	manager := New(nil, "linux-host", "system")
	health := manager.Health()
	if health.Status != "unsupported" || health.StatusCode != "unsupported" {
		t.Fatalf("expected unsupported health on non-Windows test runtime, got %#v", health)
	}
}

func TestPatchInstallRequestNormalizesIdentity(t *testing.T) {
	spec := patchInstallRequest(map[string]any{
		"patch": map[string]any{
			"patch_key": "kb:KB5000001:state:pending",
			"kb":        "5000001",
			"title":     "Security Update",
			"state":     "pending",
			"metadata": map[string]any{
				"update_id":       "11111111-1111-1111-1111-111111111111",
				"revision_number": float64(7),
			},
		},
	})
	if spec == nil {
		t.Fatalf("expected install spec")
	}
	if spec["kb"] != "KB5000001" || spec["update_id"] != "11111111-1111-1111-1111-111111111111" || spec["revision_number"] != int64(7) {
		t.Fatalf("unexpected install spec %#v", spec)
	}
}

func TestPatchPolicyEnforcementUnsupportedOnNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unsupported path only applies to non-Windows runtimes")
	}
	manager := New(nil, "linux-host", "system")
	response, err := manager.HandlePolicyEnforcementRequest(context.Background(), map[string]any{
		"hostname": "linux-host",
		"mode":     "managed",
	})
	if err != nil {
		t.Fatalf("unexpected handler error: %v", err)
	}
	payload, _ := response.(map[string]any)
	if payload["error"] != "unsupported_platform" {
		t.Fatalf("expected unsupported response, got %#v", payload)
	}
}

func TestWindowsPatchPolicyEnforcementScriptIsReversible(t *testing.T) {
	script := windowsPatchPolicyEnforcementScript("managed", "policy-1")
	for _, expected := range []string{
		"HKLM:\\SOFTWARE\\Borealis\\PatchManagement",
		"Backup-Value $AUPath 'NoAutoUpdate' 'AU_NoAutoUpdate'",
		"Restore-Value $AUPath 'NoAutoUpdate' 'AU_NoAutoUpdate'",
		"New-ItemProperty -Path $AUPath -Name 'NoAutoUpdate' -Value 1",
		"New-ItemProperty -Path $AUPath -Name 'AUOptions' -Value 2",
		"ManagedBy' -Value 'Borealis'",
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("policy enforcement script missing %q", expected)
		}
	}
}

func TestWindowsPatchRebootScriptSkipsLoggedInUserByDefault(t *testing.T) {
	script := windowsPatchRebootScript("reboot-1", 60, false)
	for _, expected := range []string{
		"Win32_ComputerSystem",
		"if ($LoggedInUser -and -not $Force)",
		"skipped_logged_in_user",
		"shutdown.exe /r /t $DelaySeconds",
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("reboot script missing %q", expected)
		}
	}
}

func TestParsePatchInstallProgressJSONL(t *testing.T) {
	line := `{"kind":"progress","request_id":"patch-job-1-run-2","phase":"install","percent":42,"current_update_index":0,"current_update_percent":42,"message":"Installing selected update.","captured_at":1783000999}`
	progress := parsePatchInstallProgressLine(line)
	if progress == nil {
		t.Fatalf("expected progress payload")
	}
	if progress["phase"] != "install" || progress["percent"] != int64(42) || progress["captured_at"] != int64(1783000999) {
		t.Fatalf("unexpected progress payload %#v", progress)
	}

	output := strings.Join([]string{
		`{"kind":"progress","phase":"download","percent":100}`,
		`{"kind":"result","ok":true,"status":"completed","result_code":2,"installed_count":1}`,
	}, "\n")
	result := parsePatchInstallResult(output)
	if result == nil || result["ok"] != true || result["result_code"] != float64(2) {
		t.Fatalf("unexpected parsed JSONL result %#v", result)
	}
}

func TestWindowsPatchInstallScriptFallsBackToKBWhenIdentityIsStale(t *testing.T) {
	script := windowsPatchInstallScript(map[string]any{
		"request_id":      "patch-job-243-run-6889",
		"patch_key":       "kb:KB2267602:state:pending",
		"kb":              "KB2267602",
		"title":           "Security Intelligence Update for Microsoft Defender Antivirus - KB2267602",
		"update_id":       "fffd624f-7798-480c-9a2b-a3d947fa358e",
		"revision_number": int64(200),
	})
	if !strings.Contains(script, "function Test-BorealisKBMatch") {
		t.Fatalf("expected explicit KB fallback matcher in installer script")
	}
	if strings.Contains(script, "return $false\n  }\n  $requestedKB") {
		t.Fatalf("installer script still short-circuits on stale WUA identity")
	}
}

func TestWindowsPatchInstallScriptUsesWUAAsyncBeginEndContract(t *testing.T) {
	script := windowsPatchInstallScript(map[string]any{
		"request_id": "patch-job-247-run-6896",
		"kb":         "KB2267602",
		"title":      "Security Intelligence Update for Microsoft Defender Antivirus - KB2267602",
	})
	for _, expected := range []string{
		"$downloader.BeginDownload($null, $null, $downloadState)",
		"$downloader.EndDownload($downloadJob)",
		"$downloader.Download()",
		"$installer.BeginInstall($null, $null, $installState)",
		"$installer.EndInstall($installJob)",
		"$installer.Install()",
		"Using synchronous WUA download path.",
		"Using synchronous WUA install path.",
		"$payload['stderr'] = $Diagnostic",
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("installer script missing WUA async contract fragment %q", expected)
		}
	}
	if strings.Contains(script, ".GetResult()") {
		t.Fatalf("installer script still reads async WUA result from job.GetResult")
	}
}

func TestWindowsPatchInstallScriptHasRobustWUAInstallFallbacks(t *testing.T) {
	script := windowsPatchInstallScript(map[string]any{
		"request_id": "patch-job-266-run-6926",
		"kb":         "KB5087051",
		"title":      "2026-05 .NET Framework Security Update (KB5087051)",
	})
	for _, expected := range []string{
		"function Get-BorealisMatchingInstalledUpdates",
		"function Get-BorealisMatchingInstalledHistory",
		"Selected update is already installed or no longer applicable.",
		"already_installed = $true",
		"function Wait-BorealisWUAIdle",
		"Windows Update Agent stayed busy before download.",
		"Windows Update Agent stayed busy before install.",
		"function Get-BorealisUpdateResultSummaries",
		"$item['result_code_name'] = Get-BorealisOperationResultName $code",
		"update_results = $updateResults.items",
		"result_code_name = (Get-BorealisOperationResultName $resultCode)",
		"reboot_required_before_install = $rebootRequiredBeforeInstall",
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("installer script missing robustness fragment %q", expected)
		}
	}
}

func TestPatchInstallProgressPayloadIncludesSchedulerContext(t *testing.T) {
	payload := patchInstallProgressPayload("LAB-OPERATOR-01", map[string]any{
		"request_id":           "patch-job-9-run-12",
		"scheduled_job_id":     int64(9),
		"scheduled_job_run_id": int64(12),
		"kb":                   "KB5000001",
		"title":                "Security Update",
	}, map[string]any{
		"phase":       "download",
		"percent":     int64(37),
		"message":     "Downloading selected update.",
		"captured_at": int64(1783001111),
	})
	if payload["request_id"] != "patch-job-9-run-12" || payload["scheduled_job_id"] != int64(9) || payload["scheduled_job_run_id"] != int64(12) {
		t.Fatalf("scheduler context missing from payload %#v", payload)
	}
	if payload["hostname"] != "LAB-OPERATOR-01" || payload["phase"] != "download" || payload["percent"] != int64(37) {
		t.Fatalf("unexpected progress payload %#v", payload)
	}
}

func TestPatchInstallRequestAcceptedRunsAsync(t *testing.T) {
	manager := New(nil, "LAB-OPERATOR-01", "system")
	manager.supported = true
	manager.unsupportedReason = ""
	manager.publisher = func(context.Context, Snapshot) error { return nil }
	installStarted := make(chan struct{}, 1)
	manager.runner = func(_ context.Context, _ time.Duration, _ string, args ...string) (commandResult, error) {
		return commandResult{Stdout: `[]`}, nil
	}
	manager.installRunner = func(_ context.Context, _ time.Duration, _ map[string]any, _ func(map[string]any)) (patchInstallResult, error) {
		installStarted <- struct{}{}
		return patchInstallResult{Stdout: `{"ok":true,"status":"completed"}`, Parsed: map[string]any{"ok": true, "status": "completed"}}, nil
	}

	response, err := manager.HandleInstallRequest(context.Background(), map[string]any{
		"hostname": "LAB-OPERATOR-01",
		"patch": map[string]any{
			"patch_key": "update:33333333-3333-3333-3333-333333333333:9:state:pending",
			"title":     "Driver update without KB",
			"state":     "pending",
			"metadata": map[string]any{
				"update_id":       "33333333-3333-3333-3333-333333333333",
				"revision_number": 9,
			},
		},
	})
	if err != nil {
		t.Fatalf("install request failed: %v", err)
	}
	payload, _ := response.(map[string]any)
	if payload["status"] != "accepted" || payload["ok"] != true {
		t.Fatalf("unexpected install response %#v", payload)
	}
	select {
	case <-installStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("install runner was not called")
	}
}

func TestPatchInstallRequestWaitsForCompletion(t *testing.T) {
	manager := New(nil, "LAB-OPERATOR-01", "system")
	manager.supported = true
	manager.unsupportedReason = ""
	manager.publisher = func(context.Context, Snapshot) error { return nil }
	manager.runner = func(_ context.Context, _ time.Duration, _ string, args ...string) (commandResult, error) {
		return commandResult{Stdout: `[]`, ExitCode: 0}, nil
	}
	manager.installRunner = func(_ context.Context, _ time.Duration, _ map[string]any, onProgress func(map[string]any)) (patchInstallResult, error) {
		if onProgress != nil {
			onProgress(map[string]any{"kind": "progress", "phase": "install", "percent": 42, "captured_at": int64(1783000999)})
		}
		return patchInstallResult{
			Stdout:   `{"ok":true,"status":"completed","result_code":2,"reboot_required":false,"installed_count":1}`,
			Stderr:   "",
			ExitCode: 0,
			Parsed:   map[string]any{"ok": true, "status": "completed", "result_code": float64(2), "reboot_required": false, "installed_count": float64(1)},
		}, nil
	}

	response, err := manager.HandleInstallRequest(context.Background(), map[string]any{
		"hostname":            "LAB-OPERATOR-01",
		"wait_for_completion": true,
		"request_id":          "patch-job-1-run-2",
		"patch": map[string]any{
			"patch_key": "kb:KB5000001:state:pending",
			"kb":        "KB5000001",
			"title":     "Security Update",
			"state":     "pending",
		},
	})
	if err != nil {
		t.Fatalf("install request failed: %v", err)
	}
	payload, _ := response.(map[string]any)
	if payload["status"] != "completed" || payload["ok"] != true || payload["request_id"] != "patch-job-1-run-2" {
		t.Fatalf("unexpected install response %#v", payload)
	}
	if payload["result_code"] != float64(2) || payload["installed_count"] != float64(1) {
		t.Fatalf("expected WUA result details in response %#v", payload)
	}
	if manager.Health().Details["install_running"] != "false" {
		t.Fatalf("install running flag was not cleared")
	}
}

func TestPatchInstallRequestSerializesWhenInstallAlreadyRunning(t *testing.T) {
	manager := New(nil, "LAB-OPERATOR-01", "system")
	manager.supported = true
	manager.unsupportedReason = ""
	manager.publisher = func(context.Context, Snapshot) error { return nil }
	manager.runner = func(_ context.Context, _ time.Duration, _ string, args ...string) (commandResult, error) {
		return commandResult{Stdout: `[]`, ExitCode: 0}, nil
	}
	manager.mu.Lock()
	manager.installRunning = true
	manager.mu.Unlock()
	started := make(chan struct{}, 1)
	manager.installRunner = func(_ context.Context, _ time.Duration, _ map[string]any, _ func(map[string]any)) (patchInstallResult, error) {
		started <- struct{}{}
		return patchInstallResult{
			Stdout:   `{"ok":true,"status":"completed","result_code":2,"installed_count":1}`,
			ExitCode: 0,
			Parsed:   map[string]any{"ok": true, "status": "completed", "result_code": float64(2), "installed_count": float64(1)},
		}, nil
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		manager.finishInstall(nil)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := manager.HandleInstallRequest(ctx, map[string]any{
		"hostname":            "LAB-OPERATOR-01",
		"wait_for_completion": true,
		"request_id":          "patch-job-2-run-3",
		"patch": map[string]any{
			"patch_key": "kb:KB5000002:state:pending",
			"kb":        "KB5000002",
			"title":     "Security Update",
			"state":     "pending",
		},
	})
	if err != nil {
		t.Fatalf("install request failed: %v", err)
	}
	select {
	case <-started:
	default:
		t.Fatalf("queued install did not start after previous install finished")
	}
	payload, _ := response.(map[string]any)
	if payload["status"] != "completed" || payload["ok"] != true {
		t.Fatalf("unexpected serialized install response %#v", payload)
	}
}

func TestPatchInstallRequestWaitTimeout(t *testing.T) {
	manager := New(nil, "LAB-OPERATOR-01", "system")
	manager.supported = true
	manager.unsupportedReason = ""
	manager.mu.Lock()
	manager.installRunning = true
	manager.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	response, err := manager.HandleInstallRequest(ctx, map[string]any{
		"hostname":            "LAB-OPERATOR-01",
		"wait_for_completion": true,
		"request_id":          "patch-job-timeout",
		"patch": map[string]any{
			"patch_key": "kb:KB5000003:state:pending",
			"kb":        "KB5000003",
			"title":     "Security Update",
			"state":     "pending",
		},
	})
	if err != nil {
		t.Fatalf("install request failed: %v", err)
	}
	payload, _ := response.(map[string]any)
	if payload["error"] != "install_wait_failed" || payload["ok"] != false {
		t.Fatalf("unexpected timeout response %#v", payload)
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

func TestTrackedPatchWaitsForProgressAndMatchingInventory(t *testing.T) {
	for _, wait := range []bool{false, true} {
		for _, scenario := range []string{"success", "install_failed", "scan_failed", "unknown"} {
			t.Run(fmt.Sprintf("%v-%s", wait, scenario), func(t *testing.T) {
				m := New(nil, "fixture", "system")
				m.supported = true
				m.loopRunning = true // Run exactly the next scan in this test.
				progress, release := make(chan struct{}), make(chan struct{})
				m.progressPoster = func(_ context.Context, payload map[string]any) error {
					if coerceInt64(payload["scheduled_job_id"]) != 0 {
						t.Error("used admission as scheduled job")
					}
					close(progress)
					<-release
					return nil
				}
				m.installRunner = func(_ context.Context, _ time.Duration, _ map[string]any, post func(map[string]any)) (patchInstallResult, error) {
					post(map[string]any{"phase": "install", "percent": 50})
					return patchInstallResult{uncertain: scenario == "unknown", Parsed: map[string]any{"ok": scenario != "install_failed"}}, nil
				}
				done := make(chan error, 2)
				returned := make(chan map[string]any, 1)
				go func() {
					reply, _ := m.HandleInstallRequestWithCompletion(context.Background(), map[string]any{
						"hostname": "fixture", "job_id": 21, "request_id": "fixture-id", "wait_for_completion": wait,
						"patch": map[string]any{"patch_key": "kb:KB5000003:state:pending", "kb": "KB5000003", "title": "fixture", "state": "pending"},
					}, func(err error) { done <- err })
					returned <- reply.(map[string]any)
				}()
				select {
				case <-progress:
				case <-time.After(time.Second):
					t.Fatal("missing progress")
				}
				select {
				case <-m.wakeup:
					t.Fatal("unjoined progress")
				case <-done:
					t.Fatal("settled before scan")
				default:
				}
				close(release)
				var reply map[string]any
				select {
				case reply = <-returned:
				case <-time.After(time.Second):
					t.Fatal("missing response")
				}
				if !wait && reply["status"] != "accepted" {
					t.Fatal(reply)
				}
				if scenario == "unknown" {
					if wait && reply["status"] != "pending" {
						t.Fatal(reply)
					}
					if !wait { // Join the fixture's worker at the actual condition.
						end := time.Now().Add(time.Second)
						for time.Now().Before(end) {
							m.mu.Lock()
							held := m.lastInstallError != ""
							m.mu.Unlock()
							if held {
								break
							}
							runtime.Gosched()
						}
					}
					m.mu.Lock()
					defer m.mu.Unlock()
					if !m.installRunning || m.lastInstallError == "" || len(done) != 0 || len(m.refreshCallbacks) != 0 {
						t.Fatal("uncertain work released")
					}
					return
				}
				select {
				case <-m.wakeup:
				case <-time.After(time.Second):
					t.Fatal("no inventory")
				}
				if len(done) != 0 {
					t.Fatal("settled before scan")
				}
				m.refreshBatch(func() error {
					if scenario == "scan_failed" {
						return fmt.Errorf("fixture")
					}
					return nil
				})
				if len(done) != 1 || (<-done == nil) != (scenario == "success") {
					t.Fatal("incorrect terminal proof")
				}
			})
		}
	}
}
