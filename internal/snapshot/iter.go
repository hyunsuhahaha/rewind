package snapshot

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"
)

const (
	taskRecSize = 120
	tcpRecSize  = 80
)

// Iter collects keyframes with BPF iterators (iter/task, iter/tcp).
type Iter struct {
	objs     snapiterObjects
	taskLink *link.Iter
	tcpLink  *link.Iter
	buf      []byte
	pageSize uint64
	// per-netns walk (netns.go): namespaces seen in the last process table
	self    uint32
	nsRefs  []NetNSRef
	noSetns bool // setns(2) returned EPERM (no CAP_SYS_ADMIN): use procfs for every other netns
	// HostNetNSOnly: skip the other namespaces (comparison runs)
	HostNetNSOnly bool
	NSCost        NetNSCost
	// threads of the last process table: kernel tgid -> namespaced tid ->
	// kernel tid (only processes in another pid namespace). Apps report
	// their own ids (OTel process.pid, thread.id); kernel events carry these.
	nsTIDs map[uint32]map[uint32]uint32
}

// ThreadIDs: the namespaced-tid map of the last Processes call. Not copied:
// each call builds a new map, so a returned one is never written again.
func (it *Iter) ThreadIDs() map[uint32]map[uint32]uint32 { return it.nsTIDs }

// LoadIter loads and attaches both iterators. Requires kernel BTF and
// CAP_BPF + CAP_PERFMON (or root); iter/tcp needs Linux >= 5.9.
func LoadIter() (*Iter, error) {
	it := &Iter{buf: make([]byte, 0, 1<<20), pageSize: uint64(unix.Getpagesize()), self: SelfNetNS()}
	if err := loadSnapiterObjects(&it.objs, nil); err != nil {
		return nil, fmt.Errorf("load snapshot iterators: %w", err)
	}
	var err error
	if it.taskLink, err = link.AttachIter(link.IterOptions{Program: it.objs.SnapTask}); err != nil {
		it.Close()
		return nil, fmt.Errorf("attach iter/task: %w", err)
	}
	if it.tcpLink, err = link.AttachIter(link.IterOptions{Program: it.objs.SnapTcp}); err != nil {
		it.Close()
		return nil, fmt.Errorf("attach iter/tcp: %w", err)
	}
	return it, nil
}

func (it *Iter) Close() {
	if it.taskLink != nil {
		it.taskLink.Close()
	}
	if it.tcpLink != nil {
		it.tcpLink.Close()
	}
	it.objs.Close()
}

// read drains one iterator instance into it.buf.
func (it *Iter) read(l *link.Iter) ([]byte, int, error) {
	rc, err := l.Open()
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	b := it.buf[:0]
	reads := 1 // open
	for {
		if cap(b)-len(b) < 64<<10 {
			nb := make([]byte, len(b), 2*cap(b)+64<<10)
			copy(nb, b)
			b = nb
		}
		n, err := rc.Read(b[len(b):cap(b)])
		reads++
		b = b[:len(b)+n]
		if err == io.EOF || (err == nil && n == 0) {
			break
		}
		if err != nil {
			return nil, reads, err
		}
	}
	it.buf = b
	return b, reads + 1, nil // + close
}

var le = binary.LittleEndian

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// Processes walks every task in the kernel and folds threads into processes.
func (it *Iter) Processes() ([]Process, Cost, error) {
	c := Cost{Method: "bpf_iter", StartNs: MonoNow()}
	t0 := time.Now()
	b, sys, err := it.read(it.taskLink)
	if err != nil {
		return nil, c, err
	}
	idx := make(map[uint32]int, len(b)/taskRecSize/2)
	procs := make([]Process, 0, len(b)/taskRecSize/2)
	nsTIDs := map[uint32]map[uint32]uint32{}
	for off := 0; off+taskRecSize <= len(b); off += taskRecSize {
		r := b[off : off+taskRecSize]
		tid, tgid := le.Uint32(r[0:]), le.Uint32(r[4:])
		nsTgid := le.Uint32(r[92:])
		if nsTgid != tgid {
			m := nsTIDs[tgid]
			if m == nil {
				m = map[uint32]uint32{}
				nsTIDs[tgid] = m
			}
			m[le.Uint32(r[88:])] = tid
		}
		state, exitState := le.Uint32(r[12:]), le.Uint32(r[16:])
		i, ok := idx[tgid]
		if !ok {
			i = len(procs)
			idx[tgid] = i
			procs = append(procs, Process{PID: nsTgid, HostPID: tgid})
		}
		p := &procs[i]
		p.CPUNs += le.Uint64(r[24:])
		p.CtxSwVol += le.Uint64(r[56:])
		p.CtxSwInvol += le.Uint64(r[64:])
		if state == 0 && exitState == 0 {
			p.RunningThreads++
		} else if state&0x2 != 0 && state != 0x402 {
			p.DThreads++
		}
		if tid == tgid {
			p.HostPPID = le.Uint32(r[8:])
			p.State = taskStateLetter(state, exitState)
			p.Threads = le.Uint32(r[20:])
			p.StartNs = le.Uint64(r[32:])
			p.RSSBytes = le.Uint64(r[40:]) * it.pageSize
			p.CgroupID = le.Uint64(r[48:])
			p.Comm = cstr(r[72:88])
			p.FDNext, p.FDTable = le.Uint32(r[96:]), le.Uint32(r[100:])
			p.NetNS = le.Uint32(r[112:])
			if lim := le.Uint64(r[104:]); lim < 1<<31 {
				p.NoFile = uint32(lim)
			}
		}
	}
	it.nsRefs = NetNamespaces(procs)
	it.nsTIDs = nsTIDs
	// parent in the agent's pid namespace (0 if the parent is outside it)
	for i := range procs {
		if j, ok := idx[procs[i].HostPPID]; ok {
			procs[i].PPID = procs[j].PID
		}
	}
	c.EndNs = MonoNow()
	c.Wall = time.Since(t0)
	c.Records, c.Bytes, c.Syscalls = len(procs), len(b), sys
	return procs, c, nil
}

// Sockets walks every TCP socket (v4 and v6, including TIME_WAIT and request
// socks) in the agent's netns and in every other netns that has a process.
func (it *Iter) Sockets() ([]Socket, Cost, error) {
	c := Cost{Method: "bpf_iter", StartNs: MonoNow()}
	t0 := time.Now()
	b, sys, err := it.read(it.tcpLink)
	if err != nil {
		return nil, c, err
	}
	out := it.parseTCP(b, 0, nil) // 0 = the agent's own netns (as the procfs/sock_diag fallback)
	c.Bytes = len(b)
	nc := NetNSCost{Namespaces: 1}
	for _, r := range it.nsRefs {
		if it.HostNetNSOnly {
			break
		}
		if r.Inode == it.self {
			continue
		}
		nc.Namespaces++
		path, _, ok := procPath(r)
		if !ok {
			nc.Skipped++
			continue
		}
		if !it.noSetns {
			var nb []byte
			var ns int
			err := inNetNS(path, func() error {
				var e error
				nb, ns, e = it.read(it.tcpLink)
				return e
			})
			if err == nil {
				out = it.parseTCP(nb, r.Inode, out)
				c.Bytes += len(nb)
				sys += ns + 4 // open x2, setns x2
				nc.Setns++
				continue
			}
			nc.LastError = err.Error()
			// Only setns(2) itself refusing with EPERM proves the agent lacks
			// CAP_SYS_ADMIN, which holds for every netns. Opening one
			// process's ns/net (EACCES without ptrace access to it) or a
			// process that exited says nothing about the others: this netns
			// alone falls back to /proc/<pid>/net/tcp below.
			if setnsRefused(err) {
				it.noSetns = true
			}
		}
		ps, pc, err := (&Procfs{Root: path}).Sockets()
		if err != nil {
			nc.LastError = err.Error()
			continue
		}
		for i := range ps {
			ps[i].NetNS = r.Inode
		}
		out = append(out, ps...)
		c.Bytes += pc.Bytes
		sys += pc.Syscalls
		nc.Procfs++
	}
	it.NSCost = nc
	c.EndNs = MonoNow()
	c.Wall = time.Since(t0)
	c.Records, c.Syscalls = len(out), sys
	return out, c, nil
}

func (it *Iter) parseTCP(b []byte, netns uint32, out []Socket) []Socket {
	if out == nil {
		out = make([]Socket, 0, len(b)/tcpRecSize)
	}
	for off := 0; off+tcpRecSize <= len(b); off += tcpRecSize {
		r := b[off : off+tcpRecSize]
		s := Socket{
			Sk: le.Uint64(r[0:]), SPort: le.Uint16(r[40:]), DPort: le.Uint16(r[42:]),
			Family: r[44], State: r[45], Full: r[46] == 1,
			SendQ: le.Uint32(r[48:]), RecvQ: le.Uint32(r[52:]), SRTTUs: le.Uint32(r[56:]),
			Retrans: le.Uint32(r[60:]), Cwnd: le.Uint32(r[64:]), UID: le.Uint32(r[68:]),
		}
		if s.Family == unix.AF_INET {
			s.Src = netip.AddrFrom4([4]byte(r[8:12]))
			s.Dst = netip.AddrFrom4([4]byte(r[24:28]))
		} else {
			s.Src = netip.AddrFrom16([16]byte(r[8:24])).Unmap()
			s.Dst = netip.AddrFrom16([16]byte(r[24:40])).Unmap()
		}
		s.NetNS = netns
		out = append(out, s)
	}
	return out
}

// ProgramStats exposes the iterator programs for bpf_stats accounting.
func (it *Iter) Programs() map[string]*ebpf.Program {
	return map[string]*ebpf.Program{"snap_task": it.objs.SnapTask, "snap_tcp": it.objs.SnapTcp}
}

// MonoNow returns CLOCK_MONOTONIC in ns (the clock kernel events use).
func MonoNow() uint64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint64(ts.Sec)*1e9 + uint64(ts.Nsec)
}
