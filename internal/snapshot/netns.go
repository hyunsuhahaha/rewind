package snapshot

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Sockets and the /proc/net counters are per network namespace: a reader
// sees only its own netns. On a Kubernetes node every pod has its own, so
// reading only the agent's netns misses every socket inside pods (found in
// review: all socket scenarios of experiments L-N ran in the host netns).
//
// The task iterator records each process's netns; one process per netns is
// enough to reach it:
//   - sockets: enter the netns with setns(2) on a locked OS thread and open
//     the tcp iterator there (an iterator instance is bound to the netns of
//     the task that opens it). Needs CAP_SYS_ADMIN. Without it, or if setns
//     fails, /proc/<pid>/net/tcp{,6} of that process is parsed instead.
//   - counters: /proc/<pid>/net/{snmp,netstat} need no extra privilege.

// NetNSRef is one network namespace and a process that lives in it.
type NetNSRef struct {
	Inode  uint32 `json:"inode"`
	PID    uint32 `json:"pid"`  // lowest host (init pid namespace) pid in it
	NsPID  uint32 `json:"ns_pid"` // the same process in its innermost pid namespace
	PIDComm string `json:"-"`     // comm of that process (identity check without ptrace access)
	Comm   string `json:"comm"` // names the namespace's owner (see NetNamespaces)
	Cgroup uint64 `json:"cgroup_id,omitempty"`
}

// SelfNetNS is the agent's own network namespace inode (0 if unknown).
func SelfNetNS() uint32 { return nsInode("/proc/self/ns/net") }

func nsInode(path string) uint32 {
	var st unix.Stat_t
	if unix.Stat(path, &st) != nil {
		return 0
	}
	return uint32(st.Ino)
}

// NetNamespaces groups processes by netns, one representative each: the
// lowest host pid enters the namespace; the name is the lowest-pid process
// that is not a Kubernetes/CRI sandbox holder ("pause" owns every pod's
// netns and always has the lowest pid in it, so it would name nothing).
func NetNamespaces(procs []Process) []NetNSRef {
	by := map[uint32]Process{}
	name := map[uint32]Process{}
	for _, p := range procs {
		if p.NetNS == 0 {
			continue
		}
		if cur, ok := by[p.NetNS]; !ok || p.HostPID < cur.HostPID {
			by[p.NetNS] = p
		}
		if p.Comm == "pause" {
			continue
		}
		if cur, ok := name[p.NetNS]; !ok || p.HostPID < cur.HostPID {
			name[p.NetNS] = p
		}
	}
	out := make([]NetNSRef, 0, len(by))
	for ns, p := range by {
		n := p
		if q, ok := name[ns]; ok {
			n = q
		}
		out = append(out, NetNSRef{Inode: ns, PID: p.HostPID, NsPID: p.PID, PIDComm: p.Comm, Comm: n.Comm, Cgroup: n.CgroupID})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Inode < out[j].Inode })
	return out
}

// procPath: /proc/<pid> of the representative process, if it still lives
// in netns r.Inode (it may have exited, or the pid been reused, since the
// process table was read). Which pid the agent's /proc shows depends on the
// agent's pid namespace: the host pid with hostPID (Kubernetes), the
// innermost one when agent and process share a nested namespace (a WSL2
// distro, measured: BPF tgid 71047, /proc of the agent 3236). Both are
// tried; the netns inode decides.
//
// Stat of /proc/<pid>/ns/net needs ptrace read access: with the Helm
// chart's capabilities (BPF, PERFMON, SYS_RESOURCE) it is EACCES for every
// process holding capabilities the agent lacks, i.e. most pods, while
// /proc/<pid>/net/{tcp,snmp,netstat} stay readable (measured with setpriv,
// docs/investigation.md). Then the process is identified by its comm: a pid
// reused within the few ms since the process table was read would also
// have to carry the same name.
func procPath(r NetNSRef) (string, uint32, bool) {
	for _, pid := range []uint32{r.PID, r.NsPID} {
		if pid == 0 {
			continue
		}
		p := "/proc/" + strconv.FormatUint(uint64(pid), 10)
		var st unix.Stat_t
		err := unix.Stat(p+"/ns/net", &st)
		if err == nil {
			if uint32(st.Ino) == r.Inode {
				return p, pid, true
			}
			continue
		}
		if err == unix.EACCES {
			if b, e := os.ReadFile(p + "/comm"); e == nil && strings.TrimRight(string(b), "\n") == r.PIDComm {
				return p, pid, true
			}
		}
	}
	return "", 0, false
}

// ResolveNetNS: inode -> /proc/<pid> for every namespace except the agent's.
func ResolveNetNS(refs []NetNSRef) map[uint32]string {
	self := SelfNetNS()
	out := make(map[uint32]string, len(refs))
	for _, r := range refs {
		if r.Inode == self {
			continue
		}
		if p, _, ok := procPath(r); ok {
			out[r.Inode] = p
		}
	}
	return out
}

// NetNSCost: what the per-netns walk did in one keyframe.
type NetNSCost struct {
	Namespaces int    `json:"namespaces"`
	Setns      int    `json:"setns"`        // walked with the tcp iterator inside the netns
	Procfs     int    `json:"procfs"`       // fell back to /proc/<pid>/net/tcp
	Skipped    int    `json:"skipped"`      // representative process gone
	LastError  string `json:"last_error,omitempty"`
}

// inNetNS runs fn on a dedicated OS thread switched into the netns of
// /proc/<pid>. If switching back fails the thread is left locked, so the Go
// runtime discards it instead of reusing a thread in the wrong namespace.
func inNetNS(proc string, fn func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		self, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			runtime.UnlockOSThread()
			errc <- err
			return
		}
		defer self.Close()
		target, err := os.Open(proc + "/ns/net")
		if err != nil {
			runtime.UnlockOSThread()
			errc <- err
			return
		}
		defer target.Close()
		if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			errc <- &setnsError{err}
			return
		}
		ferr := fn()
		if err := unix.Setns(int(self.Fd()), unix.CLONE_NEWNET); err != nil {
			errc <- fmt.Errorf("setns back: %w (thread discarded)", err) // stays locked: the runtime kills it
			return
		}
		runtime.UnlockOSThread()
		errc <- ferr
	}()
	return <-errc
}

// setnsError: setns(2) into the target netns failed (as opposed to opening
// /proc/<pid>/ns/net, or fn failing inside the netns).
type setnsError struct{ err error }

func (e *setnsError) Error() string { return "setns: " + e.err.Error() }
func (e *setnsError) Unwrap() error { return e.err }

// setnsRefused: the setns call itself returned EPERM, i.e. the agent lacks
// CAP_SYS_ADMIN; that is the same for every namespace.
func setnsRefused(err error) bool {
	var se *setnsError
	return errors.As(err, &se) && errors.Is(se.err, unix.EPERM)
}

// NetNamespaces of the last process table read by the iterator collector.
func (it *Iter) NetNamespaces() []NetNSRef { return it.nsRefs }

// hostNetNS: the network namespace of the host's init (host pid 1). When
// the agent runs with its own netns (a pod without hostNetwork), this is
// the node's, which then is just another namespace walked via /proc.
func hostNetNS(procs []Process) uint32 {
	for _, p := range procs {
		if p.HostPID == 1 {
			return p.NetNS
		}
	}
	return 0
}
