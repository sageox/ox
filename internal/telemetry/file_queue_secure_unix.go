//go:build unix

package telemetry

import "syscall"

// legacyOpenFlags prevents opening a substituted FIFO from blocking startup
// before f.Stat() validates that the opened handle is a regular file.
const legacyOpenFlags = syscall.O_NONBLOCK
