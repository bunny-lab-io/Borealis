package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

const bootstrapPrejoinEngine = "/opt/Borealis/Engine"
const bootstrapPrejoinSecrets = bootstrapPrejoinEngine + "/Services/api-backend/secrets"

func bootstrapPrejoinInstallation(ctx context.Context, request clusterbootstrap.PreparationSessionRequest, authority func(context.Context) error) (engineidentity.Installation, error) {
	invalid := engineidentity.Installation{}
	if _, err := request.Expected(); err != nil || request.IdentitySource == nil || authority == nil {
		return invalid, errBootstrapSource
	}
	quiesced, err := bootstrapPrejoinQuiescence(ctx, request)
	if err != nil {
		return invalid, err
	}
	return engineidentity.Installation{
		Root: bootstrapPrejoinSecrets, Journal: filepath.Join(bootstrapMutationRoot, "identity-attempt"),
		Binding: *request.IdentitySource,
		Target:  engineidentity.TargetBinding{ProvisioningID: request.Session.Binding.TargetID, SSHFingerprint: request.Session.Binding.HostKeyFingerprint},
		UID:     actionRuntimeID, GID: actionRuntimeID,
		Check: func() error {
			if authority(ctx) != nil || proveBootstrapRuntimeAccount(ctx) != nil || ctx.Err() != nil {
				return errBootstrapSource
			}
			return nil
		}, Quiesced: quiesced,
	}, nil
}

// Fresh targets have no workload inventory to substitute for actual custody.
// Pin the existing Engine ancestor and the newly published identity mount;
// scan known host consumers, mount namespaces and all runtime UID credentials.
// Quiescence does not depend on the controller lease, so rollback can still
// prove stopped consumers after authority loss. It never stops a process.
func bootstrapPrejoinQuiescence(ctx context.Context, request clusterbootstrap.PreparationSessionRequest) (func() error, error) {
	expected, err := request.Expected()
	if err != nil || request.IdentitySource == nil {
		return nil, errBootstrapSource
	}
	var manager func(string, unix.Statx_t) bool
	if bootstrapIdentityActivationAction(request.Action) {
		manager = bootstrapPreparedManagerMount(ctx, expected.Source.SourceSHA)
	}
	return newBootstrapPrejoinQuiescence(ctx, request.Action == "prepare_prejoin_identity_root", bootstrapPrejoinObservers{
		boundary: func() error {
			if err := verifyBootstrapSourceCustody(ctx, request, expected.TargetBootID); err != nil {
				return err
			}
			if proveBootstrapRuntimeAccount(ctx) != nil {
				return bootstrapSourceStage("runtime_account")
			}
			return nil
		},
		anchor: func() (identityRuntimeMount, error) { return captureIdentityRuntimeMount(bootstrapPrejoinEngine, 0, 0) },
		identity: func() (identityRuntimeMount, bool, error) {
			if _, err := os.Lstat(bootstrapPrejoinSecrets); errors.Is(err, os.ErrNotExist) {
				return identityRuntimeMount{}, false, nil
			} else if err != nil {
				return identityRuntimeMount{}, false, errBootstrapSource
			}
			mount, err := captureIdentityRuntimeMount(bootstrapPrejoinSecrets, actionRuntimeID, actionRuntimeID)
			return mount, true, err
		},
		processes: func(path string, mount identityRuntimeMount) error {
			return checkIdentityRuntimeProcessesWithManager(ctx, "/proc", path, mount, true, manager)
		},
	})
}

// Pin the one verified service process for this identity exclusion. The
// expensive artifact proof runs once. Each allowed bind still requires the
// same procfs identity, executable, systemd cgroup and live socket peer.
func bootstrapPreparedManagerMount(ctx context.Context, revision string) func(string, unix.Statx_t) bool {
	var pinned, executable os.FileInfo
	return func(process string, leaf unix.Statx_t) bool {
		target, err := os.Readlink(filepath.Join(process, "exe"))
		if err != nil || target != preparedManagerBinary || ctx.Err() != nil {
			return false
		}
		pid, err := strconv.Atoi(filepath.Base(process))
		proc, procErr := os.Stat(process)
		running, exeErr := os.Stat(filepath.Join(process, "exe"))
		if err != nil || pid <= 1 || procErr != nil || exeErr != nil {
			return false
		}
		if pinned == nil {
			verified, err := preparedNodeManagerPID(ctx, revision, func(ctx context.Context) error { return ctx.Err() })
			if err != nil || verified != pid {
				return false
			}
			pinned, executable = proc, running
		}
		current, err := os.Stat(process)
		if err != nil || !os.SameFile(pinned, current) || !os.SameFile(executable, running) || !preparedManagerInheritsProjectMount(process, "/opt/Borealis", leaf) {
			return false
		}
		root, err := os.OpenRoot("/")
		if err != nil {
			return false
		}
		defer root.Close()
		return provePreparedManagerSocket(ctx, root, pid) == nil
	}
}

// ReadWritePaths binds the project directory, not any identity file or
// subdirectory. A separate bind below the project remains a hard rejection.
func preparedManagerInheritsProjectMount(process, project string, leaf unix.Statx_t) bool {
	const fields = unix.STATX_INO | unix.STATX_MNT_ID
	var host, local unix.Statx_t
	return unix.Statx(unix.AT_FDCWD, project, 0, fields, &host) == nil && host.Mask&fields == fields &&
		unix.Statx(unix.AT_FDCWD, filepath.Join(process, "root", project), 0, fields, &local) == nil && local.Mask&fields == fields &&
		local.Dev_major == host.Dev_major && local.Dev_minor == host.Dev_minor && local.Ino == host.Ino &&
		local.Mnt_id != 0 && local.Mnt_id == leaf.Mnt_id
}

type bootstrapPrejoinObservers struct {
	boundary  func() error
	anchor    func() (identityRuntimeMount, error)
	identity  func() (identityRuntimeMount, bool, error)
	processes func(string, identityRuntimeMount) error
}

func newBootstrapPrejoinQuiescence(ctx context.Context, create bool, o bootstrapPrejoinObservers) (func() error, error) {
	if o.boundary == nil || o.anchor == nil || o.identity == nil || o.processes == nil || ctx.Err() != nil || o.boundary() != nil {
		return nil, errBootstrapSource
	}
	anchor, err := o.anchor()
	if err != nil || anchor.Device == 0 || anchor.Inode == 0 || anchor.Mount == 0 {
		return nil, errBootstrapSource
	}
	identity, present, err := o.identity()
	if err != nil || present == create {
		return nil, errBootstrapSource
	}
	check := func() error {
		if ctx.Err() != nil {
			return bootstrapSourceStage("cancelled")
		}
		if err := o.boundary(); err != nil {
			return err
		}
		before, err := o.anchor()
		if err != nil || before != anchor {
			return bootstrapSourceStage("engine_mount")
		}
		current, exists, err := o.identity()
		if err != nil || present && (!exists || current != identity) || !exists && !create {
			return bootstrapSourceStage("identity_mount")
		}
		if exists {
			if current.Device == 0 || current.Inode == 0 || current.Mount == 0 {
				return bootstrapSourceStage("identity_mount")
			}
			identity, present = current, true
		}
		checkProcesses := func(path string, mount identityRuntimeMount, stage bootstrapSourceStage) error {
			if err := o.processes(path, mount); err != nil {
				var reason identityProcessCheck
				if errors.As(err, &reason) {
					return stage + "_" + bootstrapSourceStage(reason)
				}
				return stage
			}
			return nil
		}
		if err := checkProcesses(bootstrapPrejoinEngine, anchor, "engine_processes"); err != nil {
			return err
		}
		if exists {
			if err := checkProcesses(bootstrapPrejoinSecrets, current, "identity_processes"); err != nil {
				return err
			}
		}
		after, err := o.anchor()
		if err != nil || after != anchor {
			return bootstrapSourceStage("engine_mount_recheck")
		}
		last, lastExists, err := o.identity()
		if err != nil || lastExists != exists || last != current {
			return bootstrapSourceStage("identity_mount_recheck")
		}
		if ctx.Err() != nil {
			return bootstrapSourceStage("cancelled")
		}
		return o.boundary()
	}
	if err := check(); err != nil {
		return nil, err
	}
	return check, nil
}
