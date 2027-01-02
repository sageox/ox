//go:build !darwin && !linux

package daemon

// Leave automatic compaction off when headroom cannot be verified.
func repackFreeBytes(string) uint64 { return 0 }
