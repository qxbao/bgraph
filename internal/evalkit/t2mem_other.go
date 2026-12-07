//go:build !linux

package evalkit

func machineMemBytes() int64 { return 0 }

// watchGroupMemory is a no-op outside Linux (no /proc): the CI evaluation runs on Linux runners.
func watchGroupMemory(pgid int, limit int64, kill func()) (stop func()) { return func() {} }
