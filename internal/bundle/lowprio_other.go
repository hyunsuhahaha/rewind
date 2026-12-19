//go:build !linux

package bundle

// RunLowPriority runs fn as is (priority lowering is Linux-only).
func RunLowPriority(fn func()) { fn() }
