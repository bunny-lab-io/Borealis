package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const bootstrapK3sReloadProperties = bootstrapStartedK3sProperties + ",NRestarts"

type bootstrapK3sStartAck struct {
	sourceKubeletService
	restarts uint64
}

func readBootstrapK3sStartAck(ctx context.Context) ([]byte, error) {
	return sourceLinkCommand(ctx, "/usr/bin/systemctl", "show", "--no-pager", "--property="+bootstrapK3sReloadProperties, "--", "k3s.service")
}

// A unit-file change through systemd's install API dirties every loaded unit,
// including the fileless init.scope. The manager clears that flag on reload.
// The normal started-service parser remains strict in every read-only action.
func bootstrapK3sReloadState(raw []byte) (bootstrapK3sStartAck, []byte, bool, error) {
	values, err := bootstrapUnitProperties(raw, bootstrapK3sReloadProperties)
	if err != nil {
		return bootstrapK3sStartAck{}, nil, false, err
	}
	restarts, err := strconv.ParseUint(values["NRestarts"], 10, 32)
	if err != nil || strconv.FormatUint(restarts, 10) != values["NRestarts"] {
		return bootstrapK3sStartAck{}, nil, false, errBootstrapSource
	}
	stale := values["NeedDaemonReload"] == "yes"
	if stale {
		values["NeedDaemonReload"] = "no"
	}
	var normalized strings.Builder
	for _, name := range strings.Split(bootstrapStartedK3sProperties, ",") {
		normalized.WriteString(name + "=" + values[name] + "\n")
	}
	service, err := parseBootstrapStartedK3s(normalized.String())
	return bootstrapK3sStartAck{service, restarts}, []byte(normalized.String()), stale, err
}

const bootstrapReloadScopeProperties = "Id,LoadState,ActiveState,FragmentPath,SourcePath,DropInPaths,Job,NeedDaemonReload"

func bootstrapSystemdGlobalReload(ctx context.Context, root *os.Root) error {
	scope, err := sourceLinkCommand(ctx, "/usr/bin/systemctl", "show", "--no-pager", "--property="+bootstrapReloadScopeProperties, "--", "init.scope")
	v, parseErr := bootstrapUnitProperties(scope, bootstrapReloadScopeProperties)
	if err != nil || parseErr != nil || v["Id"] != "init.scope" || v["LoadState"] != "loaded" || v["ActiveState"] != "active" || v["FragmentPath"] != "" || v["SourcePath"] != "" || v["DropInPaths"] != "" || v["Job"] != "" || v["NeedDaemonReload"] != "yes" {
		return bootstrapSourceStage("startup.systemd_global_hint")
	}
	raw, err := sourceLinkCommand(ctx, "/usr/bin/systemctl", "show", "--property=UnitPath", "--value")
	if err != nil || verifyBootstrapK3sReloadPaths(root, string(raw)) != nil {
		return bootstrapSourceStage("startup.systemd_unit_paths")
	}
	return nil
}

// Check the manager's actual lookup path for pending fragments, service-wide
// and unit-specific drop-ins, and added dependencies before it rereads disk.
func verifyBootstrapK3sReloadPaths(root *os.Root, raw string) error {
	paths := strings.Fields(raw)
	if root == nil || len(paths) == 0 || len(paths) > 64 {
		return errBootstrapSource
	}
	found := false
	for _, dir := range paths {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
			return errBootstrapSource
		}
		for _, name := range []string{"k3s.service", "init.scope", "service.d", "scope.d", "k3s.service.d", "init.scope.d", "k3s.service.wants", "k3s.service.requires", "k3s.service.upholds"} {
			path := filepath.Join(strings.TrimPrefix(dir, "/"), name)
			if path == "etc/systemd/system/k3s.service" {
				if found {
					return errBootstrapSource
				}
				found = true // Its exact bytes/mode are checked in configured().
				continue
			}
			_, err := root.Lstat(path)
			if !errors.Is(err, os.ErrNotExist) {
				return errBootstrapSource
			}
		}
	}
	if !found {
		return errBootstrapSource
	}
	return nil
}

func settleBootstrapStartedService(ctx context.Context, original bootstrapK3sStartAck, read func(context.Context) ([]byte, error),
	global, check func(context.Context) error,
	hold func(context.Context, func(context.Context) ([]byte, error), func(func(context.Context) error) error) error,
	reload func(context.Context, func(context.Context) error) error) (result error) {
	begin := time.Now()
	stage := bootstrapSourceStage("startup.post_start_service")
	defer func() {
		if result != nil {
			startupObservationEvent(ctx, stage, "failed", begin)
			result = stage
		}
	}()
	if ctx.Err() != nil || check(ctx) != nil {
		return errBootstrapSource
	}
	raw, err := read(ctx)
	service, _, stale, parseErr := bootstrapK3sReloadState(raw)
	if err != nil || parseErr != nil {
		return errBootstrapSource
	}
	if !stale {
		return nil
	}
	// An already restarted service can pass ordinary read-only startup proof.
	// Only the original zero-restart invocation may refresh systemd.
	stage = "startup.original_invocation"
	if original.pid == 0 || original.restarts != 0 || service != original {
		return errBootstrapSource
	}

	reloaded := false
	// Keep the pinned executable, proc directory and PID/invocation through
	// the single systemctl command. After it returns the raw unit must be fresh.
	stable := func(ctx context.Context) ([]byte, error) {
		raw, err := read(ctx)
		current, normalized, dirty, parseErr := bootstrapK3sReloadState(raw)
		if err != nil || parseErr != nil || current != original || reloaded && dirty {
			return nil, errBootstrapSource
		}
		return normalized, nil
	}
	stage = "startup.post_start_process"
	return hold(ctx, stable, func(refresh func(context.Context) error) error {
		if refresh(ctx) != nil || check(ctx) != nil {
			return errBootstrapSource
		}
		stage = "startup.systemd_global_hint"
		if err := global(ctx); err != nil {
			var cause bootstrapSourceStage
			if errors.As(err, &cause) {
				stage = cause
			}
			return err
		}
		stage = "startup.systemd_reload"
		if err := observeBootstrapHostStep(ctx, stage, func() error { return reload(ctx, refresh) }); err != nil {
			return err
		}
		reloaded = true
		stage = "startup.post_reload_service"
		return refresh(ctx)
	})
}
