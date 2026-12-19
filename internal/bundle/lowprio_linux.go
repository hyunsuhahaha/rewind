//go:build linux

package bundle

import (
	"runtime"

	"golang.org/x/sys/unix"
)

const (
	ioprioWhoProcess = 1
	ioprioClassIdle  = 3
	ioprioClassShift = 13
)

// RunLowPriority runs fn on a dedicated OS thread set to nice 19 and the idle
// I/O class, so materialising a seal yields CPU and disk to the workload. The
// thread is never unlocked: it exits with the goroutine, so its lowered
// priority cannot leak to other goroutines. Best effort: failures to lower
// the priority are ignored.
func RunLowPriority(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		tid := unix.Gettid()
		_ = unix.Setpriority(unix.PRIO_PROCESS, tid, 19)
		_, _, _ = unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, uintptr(tid), ioprioClassIdle<<ioprioClassShift)
		fn()
	}()
	<-done
}
