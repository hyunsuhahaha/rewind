// Package snapshot collects state keyframes: the process table and the TCP
// socket table at one instant. Keyframes are the "I-frames" of REWIND's state
// timeline; the kernel events recorded between them are the deltas.
//
// Three collection methods exist so they can be benchmarked against each
// other (experiment H): procfs text, netlink sock_diag (sockets only), and BPF
// iterators. The agent uses whichever docs/state-snapshot.md selected.
package snapshot

import (
	"net/netip"
	"time"
)

// Process is one thread group at the keyframe instant.
type Process struct {
	PID  uint32 `json:"pid"`            // as seen in the agent's /proc (pid namespace)
	PPID uint32 `json:"ppid,omitempty"` // procfs only
	// HostPID/HostPPID are init-namespace ids (iterator only). Kernel events carry
	// these, so they are the join key. On a host-PID agent they equal PID/PPID.
	HostPID  uint32 `json:"host_pid,omitempty"`
	HostPPID uint32 `json:"host_ppid,omitempty"`
	Comm    string `json:"comm"`
	State   string `json:"state"` // ps letter: R S D T t X Z P I
	Threads uint32 `json:"threads"`
	// Runnable/blocked threads at the instant (iterator only; procfs reports the leader's state).
	RunningThreads uint32 `json:"running_threads,omitempty"`
	DThreads       uint32 `json:"d_threads,omitempty"`
	CPUNs          uint64 `json:"cpu_ns"` // cumulative CPU time of all live threads
	RSSBytes       uint64 `json:"rss_bytes"`
	StartNs        uint64 `json:"start_ns"` // boot-based start time; (pid,start) identifies a process
	CgroupID       uint64 `json:"cgroup_id,omitempty"`
	NetNS          uint32 `json:"netns,omitempty"` // network namespace inode
	CtxSwVol       uint64 `json:"ctxsw_voluntary,omitempty"`
	CtxSwInvol     uint64 `json:"ctxsw_involuntary,omitempty"`
	// File descriptors (iterator only): lowest possibly-free fd, allocated
	// table size, RLIMIT_NOFILE soft limit (0 = unlimited/unknown).
	FDNext  uint32 `json:"fd_next,omitempty"`
	FDTable uint32 `json:"fd_table,omitempty"`
	NoFile  uint32 `json:"nofile,omitempty"`
}

// Socket is one TCP socket at the keyframe instant.
type Socket struct {
	Sk      uint64     `json:"sk,omitempty"` // kernel address (iterator only); joins with tcp_state events
	Family  uint8      `json:"family"`
	State   uint8      `json:"state"`
	Src     netip.Addr `json:"src"`
	SPort   uint16     `json:"sport"`
	Dst     netip.Addr `json:"dst"`
	DPort   uint16     `json:"dport"`
	NetNS   uint32     `json:"netns,omitempty"` // network namespace inode; 0 = the agent's own
	SendQ   uint32     `json:"send_q"`
	RecvQ   uint32     `json:"recv_q"`
	SRTTUs  uint32     `json:"srtt_us,omitempty"`
	Retrans uint32     `json:"total_retrans,omitempty"`
	Cwnd    uint32     `json:"cwnd,omitempty"`
	UID     uint32     `json:"uid"`
	Full    bool       `json:"full"` // queues/rtt valid (not TIME_WAIT / SYN_RECV minisock)
	// Source is "event" when reconstruction changed or added this row after the keyframe:
	// its state is current but queue/rtt values are from the keyframe (or unknown).
	Source string `json:"source,omitempty"`
}

// Key identifies a connection independent of the collection method.
type Key struct {
	Src   netip.Addr
	SPort uint16
	Dst   netip.Addr
	DPort uint16
}

func (s *Socket) Key() Key { return Key{s.Src, s.SPort, s.Dst, s.DPort} }

var TCPStateName = [...]string{"", "ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT1", "FIN_WAIT2", "TIME_WAIT", "CLOSE", "CLOSE_WAIT", "LAST_ACK", "LISTEN", "CLOSING", "NEW_SYN_RECV"}

func StateName(s uint8) string {
	if int(s) < len(TCPStateName) {
		return TCPStateName[s]
	}
	return "?"
}

// Cost of producing one keyframe section. Collection is not atomic: StartNs
// and EndNs bound the window in which the state was read.
type Cost struct {
	Method   string        `json:"method"`
	StartNs  uint64        `json:"start_mono_ns"`
	EndNs    uint64        `json:"end_mono_ns"`
	Wall     time.Duration `json:"wall_ns"`
	Records  int           `json:"records"`
	Bytes    int           `json:"bytes"`
	Syscalls int           `json:"syscalls_est"`
}

// taskStateLetter mirrors the kernel's task_state_index()/task_state_array.
func taskStateLetter(state, exitState uint32) string {
	const taskReport = 0x7f
	const taskIdle = 0x402
	if state == taskIdle {
		return "I"
	}
	s := (state | exitState) & taskReport
	idx := 0
	for s != 0 {
		idx++
		s >>= 1
	}
	return string("RSDTtXZPI"[idx])
}
