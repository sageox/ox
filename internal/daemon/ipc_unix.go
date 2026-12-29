//go:build !windows

package daemon

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// umaskMu serializes the process-wide umask change in listen so concurrent
// callers (such as parallel IPC tests) cannot restore umask out of order.
var umaskMu sync.Mutex

// listen creates a Unix socket listener with owner-only permissions.
//
// Security (ox-79cg / ox-79cg-followup):
//   - Socket is created mode 0600 (umask 0077) so only the socket owner
//     can connect.
//   - Parent directory is chmod'd to 0700 EVEN IF IT ALREADY EXISTS.
//     MkdirAll only sets perms on directories it creates; if a previous
//     ox version or another process left the parent at 0755, we tighten
//     it now. Otherwise a directory traversal could expose the socket
//     name on a shared host.
//   - Layered with the peer-credential check in handleConnection: even
//     if a directory perm slips, the kernel-mediated UID check still
//     refuses connections from other users.
func listen(path string) (net.Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("socket path must be absolute")
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	// Reject pre-planted symlinks and directories owned by another UID,
	// even when running with privileges that would allow chmod to succeed.
	info, err := os.Lstat(parent)
	if err != nil {
		return nil, fmt.Errorf("stat socket directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Uid != currentProcessUID() {
		return nil, fmt.Errorf("socket directory must be owned by the current user and not be a symlink")
	}
	// Explicit chmod handles the "directory already existed with looser
	// perms" case that MkdirAll silently leaves alone.
	if err := os.Chmod(parent, 0700); err != nil {
		return nil, fmt.Errorf("chmod socket directory: %w", err)
	}
	// Checked before anything is bound or renamed: the short temporary name
	// below binds fine under a deep runtime directory, and renaming it to a
	// path too long to dial would publish a daemon no client can reach.
	if err := checkSocketPathFits(path); err != nil {
		return nil, err
	}

	// Bind first, then claim the path (sageox/ox#2081). Unlinking the path
	// before a bind that then fails (a sandbox denies bind but allows unlink)
	// left the running daemon alive but unreachable. Binding at a private name
	// in the same directory and renaming it over path means the path always
	// names a socket that answers: the old one until the rename, ours after.
	// A Unix socket stays bound across rename, on Linux and macOS alike.
	tmp := claimTempPath(parent)
	if len(tmp) > len(path) {
		// The temporary name must not push a socket path that fits past the
		// platform limit (104 bytes on macOS). Production socket names are
		// longer than the temporary one; only an unusually short name lands
		// here, and it keeps the old unlink-then-bind order.
		tmp = path
	}
	_ = os.Remove(tmp)

	// set restrictive umask before creating socket (mode 0600)
	umaskMu.Lock()
	oldMask := syscall.Umask(0077)
	listener, err := net.Listen("unix", tmp)
	syscall.Umask(oldMask)
	umaskMu.Unlock()
	if err != nil {
		return nil, err
	}

	// Go's *net.UnixListener.Close() unlinks the socket file by default.
	// That's wrong for ox: when a daemon is superseded by a replacement that
	// has already rebound the same path, our shutdown would delete the new
	// daemon's socket file, leaving it running but unreachable. Socket-file
	// lifetime is owned by Daemon.cleanup (which respects wasSuperseded);
	// listener shutdown must not unlink.
	if unixL, ok := listener.(*net.UnixListener); ok {
		unixL.SetUnlinkOnClose(false)
	}

	if tmp != path {
		if err := os.Rename(tmp, path); err != nil {
			_ = listener.Close()
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("claim socket path: %w", err)
		}
	}
	return listener, nil
}

// sunPathLimit is the size of sockaddr_un.sun_path: 108 bytes on Linux, 104
// on macOS and the BSDs.
var sunPathLimit = len(syscall.RawSockaddrUnix{}.Path)

// checkSocketPathFits fails when path is too long to bind or dial. Go needs
// room for the trailing NUL on every Unix (syscall SockaddrUnix.sockaddr).
func checkSocketPathFits(path string) error {
	if len(path) >= sunPathLimit {
		return fmt.Errorf("socket path is %d bytes, the limit is %d: %s", len(path), sunPathLimit-1, path)
	}
	return nil
}

// dial connects to a Unix socket and authenticates the server before any IPC data.
// Uses 5 second timeout to prevent indefinite hangs if daemon is stuck.
func dial(path string) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return authenticateDaemonPeer(conn, currentProcessUID())
}

// authenticateDaemonPeer closes conn unless its kernel-reported peer UID matches expectedUID.
func authenticateDaemonPeer(conn net.Conn, expectedUID uint32) (net.Conn, error) {
	uid, err := peerUID(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("authenticate daemon peer: %w", err)
	}
	if uid != expectedUID {
		_ = conn.Close()
		return nil, fmt.Errorf("authenticate daemon peer: UID mismatch")
	}
	return conn, nil
}

// cleanupSocket removes the socket file.
func cleanupSocket(path string) {
	os.Remove(path)
}
