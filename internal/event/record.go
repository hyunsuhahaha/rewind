// Package event defines the fixed-size kernel event record and its JSON form.
//
// Records are kept as raw 104-byte slices end-to-end (ring buffer -> rolling
// buffer -> bundle writer) so the hot path does no per-event heap allocation.
// Decoding to JSON happens only when an incident is persisted.
package event

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
)

// SchemaVersion of the persisted JSONL event format. Bump on any field change.
const SchemaVersion = "rewind.event/v1"

// RecordSize must equal sizeof(struct rw_event) in bpf/rewind.h.
const RecordSize = 104

const (
	TypeSched    = 1
	TypeBlock    = 2
	TypeTCPRetx  = 3
	TypeTCPState = 4
	// TypeIOSleep: uninterruptible sleep of a traced thread (a process that
	// sends OTel spans). Sched payload: SchedDelayNs = sleep, SchedKind = 1
	// iowait (io_schedule) / 2 other D state (journal commit, page lock...).
	TypeIOSleep = 5
)

var le = binary.LittleEndian

// Record is a view over one raw event. It does not own the bytes.
type Record []byte

func (r Record) Ts() uint64          { return le.Uint64(r[0:]) }
func (r Record) CgroupID() uint64    { return le.Uint64(r[8:]) }
func (r Record) TaskStartNs() uint64 { return le.Uint64(r[16:]) }
func (r Record) Type() uint32        { return le.Uint32(r[24:]) }
func (r Record) CPU() uint32         { return le.Uint32(r[28:]) }
func (r Record) PID() uint32         { return le.Uint32(r[32:]) }
func (r Record) TID() uint32         { return le.Uint32(r[36:]) }
func (r Record) Comm() string        { return cstr(r[40:56]) }

// sched payload
func (r Record) SchedDelayNs() uint64 { return le.Uint64(r[56:]) }
func (r Record) SchedKind() uint32    { return le.Uint32(r[64:]) }

// block payload
func (r Record) BlockLatencyNs() uint64 { return le.Uint64(r[56:]) }
func (r Record) BlockSector() uint64    { return le.Uint64(r[64:]) }
func (r Record) BlockDev() uint32       { return le.Uint32(r[72:]) }
func (r Record) BlockBytes() uint32     { return le.Uint32(r[76:]) }
func (r Record) BlockOp() uint32        { return le.Uint32(r[80:]) }
func (r Record) BlockIssuerSrc() uint32 { return le.Uint32(r[84:]) }
func (r Record) BlockError() uint32     { return le.Uint32(r[88:]) }

// tcp payload
func (r Record) SkAddr() uint64   { return le.Uint64(r[56:]) }
func (r Record) Family() uint8    { return r[100] }
func (r Record) SPort() uint16    { return le.Uint16(r[96:]) }
func (r Record) DPort() uint16    { return le.Uint16(r[98:]) }
func (r Record) TCPState() uint8  { return r[101] }
func (r Record) TCPNewSt() uint8  { return r[102] }
func (r Record) SAddr() string    { return ipString(r.Family(), r[64:80]) }
func (r Record) DAddr() string    { return ipString(r.Family(), r[80:96]) }

// SAddrIP / DAddrIP return parsed addresses (IPv4-mapped IPv6 unmapped).
func (r Record) SAddrIP() netip.Addr { return ipAddr(r.Family(), r[64:80]) }
func (r Record) DAddrIP() netip.Addr { return ipAddr(r.Family(), r[80:96]) }

func ipAddr(family uint8, b []byte) netip.Addr {
	switch family {
	case 2:
		return netip.AddrFrom4([4]byte(b[:4]))
	case 10:
		return netip.AddrFrom16([16]byte(b[:16])).Unmap()
	}
	return netip.Addr{}
}

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func ipString(family uint8, b []byte) string {
	switch family {
	case 2:
		return netip.AddrFrom4([4]byte(b[:4])).String()
	case 10:
		return netip.AddrFrom16([16]byte(b[:16])).String()
	}
	return ""
}

// DevString renders a kernel dev_t (major<<20|minor) as "major:minor".
func DevString(dev uint32) string { return fmt.Sprintf("%d:%d", dev>>20, dev&0xfffff) }

var tcpStates = [...]string{"", "ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT1", "FIN_WAIT2",
	"TIME_WAIT", "CLOSE", "CLOSE_WAIT", "LAST_ACK", "LISTEN", "CLOSING", "NEW_SYN_RECV"}

func TCPStateName(s uint8) string {
	if int(s) < len(tcpStates) && tcpStates[s] != "" {
		return tcpStates[s]
	}
	return fmt.Sprintf("STATE_%d", s)
}

func TypeName(t uint32) string {
	switch t {
	case TypeSched:
		return "sched_latency"
	case TypeBlock:
		return "block_latency"
	case TypeTCPRetx:
		return "tcp_retransmit"
	case TypeTCPState:
		return "tcp_state"
	case TypeIOSleep:
		return "io_sleep"
	}
	return fmt.Sprintf("unknown_%d", t)
}

func SchedKindName(k uint32) string {
	switch k {
	case 1:
		return "wakeup"
	case 2:
		return "wakeup_new"
	case 3:
		return "preempt"
	}
	return "unknown"
}

func SleepKindName(k uint32) string {
	switch k {
	case 1:
		return "iowait"
	case 2:
		return "uninterruptible"
	}
	return "unknown"
}

func BlockOpName(op uint32) string {
	switch op {
	case 0:
		return "read"
	case 1:
		return "write"
	case 2:
		return "flush"
	case 3:
		return "discard"
	case 5:
		return "secure_erase"
	case 9:
		return "write_zeroes"
	}
	return fmt.Sprintf("op_%d", op)
}

// JSON is the persisted per-event form (one line of *.jsonl).
type JSON struct {
	Seq         uint64 `json:"seq"`
	TsMonoNs    uint64 `json:"ts_mono_ns"`
	TsWall      string `json:"ts_wall"`
	Type        string `json:"type"`
	CPU         uint32 `json:"cpu"`
	PID         uint32 `json:"pid"`
	TID         uint32 `json:"tid"`
	Comm        string `json:"comm"`
	TaskStartNs uint64 `json:"task_start_ns"`
	CgroupID    uint64 `json:"cgroup_id"`
	// PIDSemantics explains what the pid/comm fields mean for this event type.
	PIDSemantics string `json:"pid_semantics"`

	// sched
	DelayNs   uint64 `json:"delay_ns,omitempty"`
	SchedKind string `json:"sched_kind,omitempty"`

	// block
	LatencyNs  uint64 `json:"latency_ns,omitempty"`
	Dev        string `json:"dev,omitempty"`
	Op         string `json:"op,omitempty"`
	Bytes      uint32 `json:"bytes,omitempty"`
	Sector     uint64 `json:"sector,omitempty"`
	IssuerSrc  string `json:"issuer_src,omitempty"`
	BlockError uint32 `json:"block_error,omitempty"`

	// tcp
	Family   string `json:"family,omitempty"`
	SAddr    string `json:"saddr,omitempty"`
	DAddr    string `json:"daddr,omitempty"`
	SPort    uint16 `json:"sport,omitempty"`
	DPort    uint16 `json:"dport,omitempty"`
	State    string `json:"state,omitempty"`
	NewState string `json:"new_state,omitempty"`
	SockID   string `json:"sock_id,omitempty"`
}

// Decode turns a raw record into its JSON form. wall is the wall-clock
// rendering of the monotonic timestamp (see ClockMap).
func Decode(r Record, seq uint64, wall string) JSON {
	j := JSON{
		Seq: seq, TsMonoNs: r.Ts(), TsWall: wall, Type: TypeName(r.Type()),
		CPU: r.CPU(), PID: r.PID(), TID: r.TID(), Comm: r.Comm(),
		TaskStartNs: r.TaskStartNs(), CgroupID: r.CgroupID(),
	}
	switch r.Type() {
	case TypeSched:
		j.DelayNs = r.SchedDelayNs()
		j.SchedKind = SchedKindName(r.SchedKind())
		j.PIDSemantics = "delayed_task"
	case TypeIOSleep:
		j.DelayNs = r.SchedDelayNs()
		j.SchedKind = SleepKindName(r.SchedKind())
		j.PIDSemantics = "sleeping_task"
	case TypeBlock:
		j.LatencyNs = r.BlockLatencyNs()
		j.Dev = DevString(r.BlockDev())
		j.Op = BlockOpName(r.BlockOp())
		j.Bytes = r.BlockBytes()
		j.Sector = r.BlockSector()
		j.BlockError = r.BlockError()
		if r.BlockIssuerSrc() == 1 {
			j.IssuerSrc = "insert"
			j.PIDSemantics = "task_at_rq_insert"
		} else {
			j.IssuerSrc = "issue"
			j.PIDSemantics = "task_at_rq_issue_may_be_kworker"
		}
	case TypeTCPRetx, TypeTCPState:
		if r.Family() == 2 {
			j.Family = "ipv4"
		} else if r.Family() == 10 {
			j.Family = "ipv6"
		} else {
			j.Family = fmt.Sprintf("af_%d", r.Family())
		}
		j.SAddr, j.DAddr = r.SAddr(), r.DAddr()
		j.SPort, j.DPort = r.SPort(), r.DPort()
		j.State = TCPStateName(r.TCPState())
		if r.Type() == TypeTCPState {
			j.NewState = TCPStateName(r.TCPNewSt())
		}
		j.SockID = fmt.Sprintf("%x", r.SkAddr())
		j.PIDSemantics = "interrupted_context_not_socket_owner"
	}
	j.Comm = strings.ToValidUTF8(j.Comm, "?")
	return j
}
