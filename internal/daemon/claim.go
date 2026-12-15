package daemon

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/repotools"
)

// listenFn binds the daemon's IPC socket. A seam so tests can stage the
// sandbox's "bind: operation not permitted", which no portable fixture
// reproduces while the socket directory itself stays writable.
var listenFn = listen

// proveCanServe shows this process can do a daemon's job for the workspace
// before it claims the workspace (sageox/ox#2081). It write-probes the Ledger,
// then binds the IPC socket and returns the bound listener for the server.
//
// The Ledger goes first because its probe has no lasting effect, while a
// successful bind already replaces the socket path. On error nothing was
// claimed: no registry entry, PID file, or socket path changed.
//
// The listener is held from here on, so the socket accepts connections a few
// hundred milliseconds before the server starts serving them (setup measured
// 0.1-0.3 s); callers queue in the backlog instead of finding no socket.
func (d *Daemon) proveCanServe() (net.Listener, error) {
	if err := probeLedgerWritable(d.config.LedgerPath); err != nil {
		return nil, err
	}
	l, err := listenFn(SocketPath())
	if err != nil {
		return nil, fmt.Errorf("bind IPC socket: %w", err)
	}
	return l, nil
}

// PreflightReplacement shows that a daemon started from this process could
// serve workspaceID, without touching the running one: no IPC stop, signal,
// registry change, or write to its socket path. Callers that stop a live
// daemon to replace it run this first (sageox/ox#2081). The replacement's own
// proveCanServe still runs, since it may start in a different environment.
func PreflightReplacement(workspaceID string) error {
	return preflightReplacement(workspaceID, "")
}

func preflightReplacement(workspaceID, repoRoot string) error {
	path, err := replacementLedgerPathFn(repoRoot)
	if err != nil {
		return err
	}
	if err := probeLedgerWritable(path); err != nil {
		return err
	}
	if err := probeDaemonHostFn(SocketPathForWorkspace(workspaceID)); err != nil {
		return fmt.Errorf("probe IPC socket: %w", err)
	}
	return nil
}

// PreflightReplacementForCurrentWorkspace is PreflightReplacement for the
// workspace of the current directory.
func PreflightReplacementForCurrentWorkspace() error {
	return PreflightReplacement(CurrentWorkspaceID())
}

// replacementLedgerPathFn is a seam so tests can point the preflight at a
// Ledger this process cannot write.
var replacementLedgerPathFn = resolveReplacementLedgerPath

// ReplacementLedgerPath returns the Ledger a daemon started from the current
// directory uses, or "" when none is cloned yet. `ox daemon start` and the
// preflight share it, so the preflight probes the Ledger the replacement opens.
func ReplacementLedgerPath() (string, error) {
	return resolveReplacementLedgerPath("")
}

func resolveReplacementLedgerPath(repoRoot string) (string, error) {
	explicit := repoRoot != ""
	if !explicit {
		repoRoot, _ = repotools.FindRepoRoot(repotools.VCSGit)
	}
	if repoRoot != "" {
		path, err := ledger.ConfiguredPath(repoRoot)
		if err != nil {
			// A malformed local config must not disable an existing default
			// Ledger. Surface the config error if there is nothing usable.
			fallback := config.DefaultLedgerPath(config.GetRepoID(repoRoot), endpoint.GetForProject(repoRoot))
			if gitutil.IsGitRepo(fallback) {
				return fallback, nil
			}
			return "", err
		}
		if explicit || path != "" {
			return clonedLedgerPath(path), nil
		}
	}
	// Keep the legacy fallback when the current checkout lacks registration.
	path, _ := ledger.DefaultPath()
	return clonedLedgerPath(path), nil
}

func clonedLedgerPath(path string) string {
	if !gitutil.IsGitRepo(path) {
		return ""
	}
	return path
}

// probeLedgerWritable creates and removes a file in the Ledger's git
// directory, the first place the daemon writes (sparse-checkout lock, pulls).
// Permission bits cannot answer this: a sandbox denies writes the bits allow.
//
// A Ledger that does not exist yet is not a failure: the daemon starts without
// one and clones it later. Any other error, a failed stat included, is.
func probeLedgerWritable(ledgerPath string) error {
	if ledgerPath == "" {
		return nil
	}
	if _, err := os.Stat(ledgerPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	dir := filepath.Join(ledgerPath, ".git")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		// not a plain clone (or not cloned yet): the Ledger root is the
		// next place the daemon writes
		dir = ledgerPath
	}
	f, err := os.CreateTemp(dir, ".ox-daemon-write-probe-*")
	if err != nil {
		return fmt.Errorf("write probe in Ledger %s: %w", ledgerPath, err)
	}
	name := f.Name()
	if err := errors.Join(f.Close(), os.Remove(name)); err != nil {
		return fmt.Errorf("write probe in Ledger %s: %w", ledgerPath, err)
	}
	return nil
}

// claimSeq keeps temporary bind names unique when one process binds several
// sockets in the same directory (tests run many servers in one process).
var claimSeq atomic.Uint64

// claimTempPath returns a short, process-unique name in dir to bind before
// renaming over the real socket path. Several daemons, one per workspace,
// share the directory, so the PID is part of the name.
func claimTempPath(dir string) string {
	name := ".b" + strconv.FormatInt(int64(os.Getpid()), 36) + "." + strconv.FormatUint(claimSeq.Add(1), 36)
	return filepath.Join(dir, name)
}
