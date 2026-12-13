package snapshot

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Component collectors: node state beyond the process and socket tables.
// Each returns raw cumulative counters / gauges; rates are computed between
// keyframes by the summary. Which components run on every keyframe, only at
// triggers, or not at all is decided by experiment K (docs/state-snapshot.md)
// and can be changed at runtime from the console.

// Component is one state source.
type Component struct {
	Name    string
	Backend string // how it is collected, e.g. bpf_iter / procfs
	Collect func() (any, error)
	Close   func()
}

// ---------------------------------------------------------------- helpers

type fileReader struct{ buf []byte }

func (f *fileReader) read(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	if f.buf == nil {
		f.buf = make([]byte, 64<<10)
	}
	n := 0
	for {
		if n == len(f.buf) {
			f.buf = append(f.buf, make([]byte, len(f.buf))...)
		}
		m, err := unix.Read(fd, f.buf[n:])
		if m > 0 {
			n += m
		}
		if err != nil {
			return nil, err
		}
		if m == 0 {
			return f.buf[:n], nil
		}
	}
}

func u64(b []byte) uint64 {
	v, _ := strconv.ParseUint(string(b), 10, 64)
	return v
}

// kvLines parses "key value" / "key: value kB" lines, keeping wanted keys (nil = all).
func kvLines(b []byte, want map[string]bool, out map[string]uint64) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		line := b
		if i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		f := bytes.Fields(line)
		if len(f) < 2 {
			continue
		}
		k := string(bytes.TrimSuffix(f[0], []byte(":")))
		if want != nil && !want[k] {
			continue
		}
		v := u64(f[1])
		if len(f) > 2 && string(f[2]) == "kB" {
			v *= 1024
		}
		out[k] = v
	}
}

func set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// ---------------------------------------------------------------- scheduler

type CPUStat struct {
	CPU                                                   string `json:"cpu"`
	User, Nice, System, Idle, IOWait, IRQ, SoftIRQ, Steal uint64
	RunNs, WaitNs, Slices                                 uint64 // /proc/schedstat: time on cpu, time runnable but waiting, timeslices
}

type SchedState struct {
	PerCPU       []CPUStat `json:"per_cpu"`
	Ctxt         uint64    `json:"ctxt"`
	Forks        uint64    `json:"forks"`
	ProcsRunning uint64    `json:"procs_running"`
	ProcsBlocked uint64    `json:"procs_blocked"`
}

func SchedComponent() Component {
	var f fileReader
	return Component{Name: "sched", Collect: func() (any, error) {
		b, err := f.read("/proc/stat")
		if err != nil {
			return nil, err
		}
		var s SchedState
		idx := map[string]int{}
		for _, line := range bytes.Split(b, []byte("\n")) {
			fs := bytes.Fields(line)
			if len(fs) < 2 {
				continue
			}
			k := string(fs[0])
			switch {
			case strings.HasPrefix(k, "cpu") && k != "cpu" && len(fs) >= 9:
				c := CPUStat{CPU: k, User: u64(fs[1]), Nice: u64(fs[2]), System: u64(fs[3]), Idle: u64(fs[4]),
					IOWait: u64(fs[5]), IRQ: u64(fs[6]), SoftIRQ: u64(fs[7]), Steal: u64(fs[8])}
				idx[k] = len(s.PerCPU)
				s.PerCPU = append(s.PerCPU, c)
			case k == "ctxt":
				s.Ctxt = u64(fs[1])
			case k == "processes":
				s.Forks = u64(fs[1])
			case k == "procs_running":
				s.ProcsRunning = u64(fs[1])
			case k == "procs_blocked":
				s.ProcsBlocked = u64(fs[1])
			}
		}
		if b, err := f.read("/proc/schedstat"); err == nil {
			for _, line := range bytes.Split(b, []byte("\n")) {
				fs := bytes.Fields(line)
				if len(fs) >= 10 && bytes.HasPrefix(fs[0], []byte("cpu")) {
					if i, ok := idx[string(fs[0])]; ok {
						s.PerCPU[i].RunNs, s.PerCPU[i].WaitNs, s.PerCPU[i].Slices = u64(fs[7]), u64(fs[8]), u64(fs[9])
					}
				}
			}
		}
		return s, nil
	}}
}

// ---------------------------------------------------------------- memory

var meminfoKeys = set("MemTotal", "MemFree", "MemAvailable", "Buffers", "Cached", "SwapCached", "Active(anon)", "Inactive(anon)",
	"Active(file)", "Inactive(file)", "Dirty", "Writeback", "AnonPages", "Mapped", "Shmem", "Slab", "SReclaimable", "SUnreclaim",
	"KernelStack", "PageTables", "SwapTotal", "SwapFree", "Committed_AS", "CommitLimit", "HugePages_Total", "HugePages_Free")

var vmstatKeys = set("pgfault", "pgmajfault", "pswpin", "pswpout", "pgscan_kswapd", "pgscan_direct", "pgsteal_kswapd", "pgsteal_direct",
	"allocstall_normal", "allocstall_movable", "oom_kill", "workingset_refault_anon", "workingset_refault_file", "compact_stall",
	"thp_fault_alloc", "nr_dirty", "nr_writeback", "pgpgin", "pgpgout")

type MemState struct {
	Meminfo map[string]uint64 `json:"meminfo"` // bytes
	Vmstat  map[string]uint64 `json:"vmstat"`  // cumulative counters / pages
}

func MemoryComponent() Component {
	var f fileReader
	return Component{Name: "memory", Collect: func() (any, error) {
		s := MemState{Meminfo: map[string]uint64{}, Vmstat: map[string]uint64{}}
		b, err := f.read("/proc/meminfo")
		if err != nil {
			return nil, err
		}
		kvLines(b, meminfoKeys, s.Meminfo)
		if b, err = f.read("/proc/vmstat"); err == nil {
			kvLines(b, vmstatKeys, s.Vmstat)
		}
		return s, nil
	}}
}

// Slab: top caches by memory (root only; /proc/slabinfo is ~300 lines).
type SlabCache struct {
	Name    string `json:"name"`
	Objects uint64 `json:"active_objs"`
	Bytes   uint64 `json:"bytes"`
}

func SlabComponent() Component {
	var f fileReader
	return Component{Name: "slab", Collect: func() (any, error) {
		b, err := f.read("/proc/slabinfo")
		if err != nil {
			return nil, err
		}
		var out []SlabCache
		for _, line := range bytes.Split(b, []byte("\n")) {
			fs := bytes.Fields(line)
			if len(fs) < 6 || fs[0][0] == '#' || bytes.HasPrefix(fs[0], []byte("slabinfo")) {
				continue
			}
			n, sz := u64(fs[2]), u64(fs[3]) // num_objs, objsize
			out = append(out, SlabCache{Name: string(fs[0]), Objects: u64(fs[1]), Bytes: n * sz})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
		if len(out) > 15 {
			out = out[:15]
		}
		return out, nil
	}}
}

// ---------------------------------------------------------------- disk

type DiskDev struct {
	Name                          string `json:"name"`
	Reads, ReadSectors, ReadMs    uint64
	Writes, WriteSectors, WriteMs uint64
	InFlight, IOMs, WeightedMs    uint64
}

func DiskComponent() Component {
	var f fileReader
	return Component{Name: "disk", Collect: func() (any, error) {
		b, err := f.read("/proc/diskstats")
		if err != nil {
			return nil, err
		}
		var out []DiskDev
		for _, line := range bytes.Split(b, []byte("\n")) {
			fs := bytes.Fields(line)
			if len(fs) < 14 {
				continue
			}
			name := string(fs[2])
			if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") {
				continue
			}
			d := DiskDev{Name: name, Reads: u64(fs[3]), ReadSectors: u64(fs[5]), ReadMs: u64(fs[6]), Writes: u64(fs[7]),
				WriteSectors: u64(fs[9]), WriteMs: u64(fs[10]), InFlight: u64(fs[11]), IOMs: u64(fs[12]), WeightedMs: u64(fs[13])}
			if d.Reads+d.Writes+d.InFlight == 0 {
				continue
			}
			out = append(out, d)
		}
		return out, nil
	}}
}

// ---------------------------------------------------------------- network counters

type NetDev struct {
	Name                               string `json:"name"`
	RxBytes, RxPackets, RxErrs, RxDrop uint64
	TxBytes, TxPackets, TxErrs, TxDrop uint64
}

type NetState struct {
	TCP     map[string]uint64 `json:"tcp"`    // /proc/net/snmp Tcp
	TCPExt  map[string]uint64 `json:"tcpext"` // /proc/net/netstat TcpExt (selected)
	UDP     map[string]uint64 `json:"udp"`
	Devs    []NetDev          `json:"devs"`
	Softnet [][3]uint64       `json:"softnet"` // per cpu: processed, dropped, time_squeeze
	// NS: the same TCP counters for every other network namespace (pods),
	// read from /proc/<pid>/net of one process in each. TCP/TCPExt above
	// stay the agent's own netns.
	NS []NSCounters `json:"netns,omitempty"`
}

type NSCounters struct {
	Inode  uint32            `json:"inode"`
	Owner  string            `json:"owner"` // comm of the lowest-pid process in it
	PID    uint32            `json:"pid"`
	TCP    map[string]uint64 `json:"tcp"`
	TCPExt map[string]uint64 `json:"tcpext"`
}

// nsTCPKeys / nsExtKeys: the per-netns subset the indicators use.
var nsTCPKeys = set("RetransSegs", "OutSegs", "CurrEstab", "AttemptFails", "EstabResets")
var nsExtKeys = set("ListenOverflows", "ListenDrops", "TCPTimeouts", "TCPSynRetrans", "TCPAbortOnTimeout")

var netnsSource func() []NetNSRef

// SetNetNSSource tells the netstat component which namespaces exist (the
// keyframe collector's last process table). Without it only the agent's
// own netns is read.
func SetNetNSSource(f func() []NetNSRef) { netnsSource = f }

var tcpExtKeys = set("ListenOverflows", "ListenDrops", "TCPBacklogDrop", "TCPTimeouts", "TCPLossProbes", "TCPAbortOnMemory",
	"TCPAbortOnTimeout", "TCPAbortOnData", "TCPAbortOnClose", "TCPMemoryPressures", "TCPSynRetrans", "TCPRcvQDrop", "TCPZeroWindowDrop",
	"TCPOFOQueue", "TCPReqQFullDrop", "TCPReqQFullDoCookies", "SyncookiesSent", "TW", "TCPKeepAlive")

// snmpTable parses the header/value line pairs of /proc/net/snmp and /proc/net/netstat.
func snmpTable(b []byte, prefix string, want map[string]bool) map[string]uint64 {
	out := map[string]uint64{}
	lines := bytes.Split(b, []byte("\n"))
	for i := 0; i+1 < len(lines); i++ {
		if !bytes.HasPrefix(lines[i], []byte(prefix+":")) || !bytes.HasPrefix(lines[i+1], []byte(prefix+":")) {
			continue
		}
		h, v := bytes.Fields(lines[i]), bytes.Fields(lines[i+1])
		for j := 1; j < len(h) && j < len(v); j++ {
			k := string(h[j])
			if want == nil || want[k] {
				n, err := strconv.ParseInt(string(v[j]), 10, 64)
				if err == nil && n >= 0 {
					out[k] = uint64(n)
				}
			}
		}
		break
	}
	return out
}

func NetComponent() Component {
	var f fileReader
	return Component{Name: "netstat", Collect: func() (any, error) {
		var s NetState
		b, err := f.read("/proc/net/snmp")
		if err != nil {
			return nil, err
		}
		s.TCP = snmpTable(b, "Tcp", nil)
		s.UDP = snmpTable(b, "Udp", set("InDatagrams", "NoPorts", "InErrors", "RcvbufErrors", "SndbufErrors"))
		if b, err = f.read("/proc/net/netstat"); err == nil {
			s.TCPExt = snmpTable(b, "TcpExt", tcpExtKeys)
		}
		if b, err = f.read("/proc/net/dev"); err == nil {
			for _, line := range bytes.Split(b, []byte("\n")) {
				i := bytes.IndexByte(line, ':')
				if i < 0 {
					continue
				}
				fs := bytes.Fields(line[i+1:])
				if len(fs) < 16 {
					continue
				}
				s.Devs = append(s.Devs, NetDev{Name: string(bytes.TrimSpace(line[:i])), RxBytes: u64(fs[0]), RxPackets: u64(fs[1]),
					RxErrs: u64(fs[2]), RxDrop: u64(fs[3]), TxBytes: u64(fs[8]), TxPackets: u64(fs[9]), TxErrs: u64(fs[10]), TxDrop: u64(fs[11])})
			}
		}
		if netnsSource != nil {
			self := SelfNetNS()
			for _, r := range netnsSource() {
				if r.Inode == self {
					continue
				}
				path, pid, ok := procPath(r)
				if !ok {
					continue
				}
				nb, err := f.read(path + "/net/snmp")
				if err != nil {
					continue
				}
				c := NSCounters{Inode: r.Inode, Owner: r.Comm, PID: pid, TCP: snmpTable(nb, "Tcp", nsTCPKeys)}
				if nb, err = f.read(path + "/net/netstat"); err == nil {
					c.TCPExt = snmpTable(nb, "TcpExt", nsExtKeys)
				}
				s.NS = append(s.NS, c)
			}
		}
		if b, err = f.read("/proc/net/softnet_stat"); err == nil {
			for _, line := range bytes.Split(b, []byte("\n")) {
				fs := bytes.Fields(line)
				if len(fs) >= 3 {
					p, _ := strconv.ParseUint(string(fs[0]), 16, 64)
					d, _ := strconv.ParseUint(string(fs[1]), 16, 64)
					q, _ := strconv.ParseUint(string(fs[2]), 16, 64)
					s.Softnet = append(s.Softnet, [3]uint64{p, d, q})
				}
			}
		}
		return s, nil
	}}
}

// ---------------------------------------------------------------- cgroup v2

type CgroupStat struct {
	Path          string `json:"path"`
	ID            uint64 `json:"id,omitempty"` // kernfs id (directory inode): joins with Process.CgroupID
	CPUUsageUs    uint64 `json:"cpu_usage_usec"`
	NrPeriods     uint64 `json:"nr_periods"`
	NrThrottled   uint64 `json:"nr_throttled"`
	ThrottledUs   uint64 `json:"throttled_usec"`
	MemCurrent    uint64 `json:"memory_current"`
	MemMax        uint64 `json:"memory_max,omitempty"` // 0 = unlimited
	MemHighEvents uint64 `json:"memory_high_events,omitempty"`
	MemMaxEvents  uint64 `json:"memory_max_events,omitempty"`
	OOM           uint64 `json:"oom,omitempty"`
	OOMKill       uint64 `json:"oom_kill,omitempty"`
	PidsCurrent   uint64 `json:"pids_current"`
	PidsMax       uint64 `json:"pids_max,omitempty"`
	CPUPressureUs uint64 `json:"cpu_some_total_us,omitempty"`
	MemPressureUs uint64 `json:"memory_some_total_us,omitempty"`
	IOPressureUs  uint64 `json:"io_some_total_us,omitempty"`
}

// CgroupComponent walks the cgroup v2 tree up to maxDepth below root,
// reading cpu.stat, memory.current/max/events, pids.current/max and the
// per-cgroup PSI totals. Cost scales with the number of cgroups (experiment K).
func CgroupComponent(root string, maxDepth int, withPSI bool) Component {
	if withPSI {
		return CgroupComponentLevel(root, maxDepth, "full")
	}
	return CgroupComponentLevel(root, maxDepth, "nopsi")
}

// CgroupComponentLevel selects which files are read per cgroup (experiment K2):
//
//	full : cpu.stat, memory.current/max/events, pids.current/max, 3x PSI (10 files)
//	nopsi: full minus PSI (7 files)
//	core : cpu.stat, memory.events, pids.current/max (4 files): throttling, OOM, pid limits
//	cpu  : cpu.stat only (1 file): throttling
func CgroupComponentLevel(root string, maxDepth int, level string) Component {
	withPSI := level == "full"
	mem := level == "full" || level == "nopsi"
	core := level != "cpu"
	var f fileReader
	readU := func(p string) uint64 {
		b, err := f.read(p)
		if err != nil {
			return 0
		}
		return u64(bytes.TrimSpace(b))
	}
	psiTotal := func(p string) uint64 {
		b, err := f.read(p)
		if err != nil {
			return 0
		}
		// "some avg10=0.00 avg60=0.00 avg300=0.00 total=123"
		if i := bytes.Index(b, []byte("total=")); i >= 0 {
			e := bytes.IndexAny(b[i:], " \n")
			if e < 0 {
				e = len(b) - i
			}
			return u64(b[i+6 : i+e])
		}
		return 0
	}
	return Component{Name: "cgroup", Collect: func() (any, error) {
		// An unreadable root is missing evidence, not an all-zero host.
		if _, err := os.ReadFile(filepath.Join(root, "cgroup.controllers")); err != nil {
			return nil, fmt.Errorf("cgroup v2 root %s: %w", root, err)
		}
		var out []CgroupStat
		var failures []error
		var walk func(dir, rel string, depth int)
		walk = func(dir, rel string, depth int) {
			c := CgroupStat{Path: "/" + rel}
			var st unix.Stat_t
			if unix.Stat(dir, &st) == nil {
				c.ID = st.Ino
			}
			if b, err := f.read(dir + "/cpu.stat"); err == nil {
				m := map[string]uint64{}
				kvLines(b, nil, m)
				c.CPUUsageUs, c.NrPeriods, c.NrThrottled, c.ThrottledUs = m["usage_usec"], m["nr_periods"], m["nr_throttled"], m["throttled_usec"]
			} else if !os.IsNotExist(err) {
				failures = append(failures, fmt.Errorf("%s/cpu.stat: %w", dir, err))
			}
			if mem {
				c.MemCurrent = readU(dir + "/memory.current")
				c.MemMax = readU(dir + "/memory.max") // "max" parses to 0
			}
			if core {
				if b, err := f.read(dir + "/memory.events"); err == nil {
					m := map[string]uint64{}
					kvLines(b, nil, m)
					c.MemHighEvents, c.MemMaxEvents, c.OOM, c.OOMKill = m["high"], m["max"], m["oom"], m["oom_kill"]
				}
				c.PidsCurrent = readU(dir + "/pids.current")
				c.PidsMax = readU(dir + "/pids.max")
			}
			if withPSI {
				c.CPUPressureUs = psiTotal(dir + "/cpu.pressure")
				c.MemPressureUs = psiTotal(dir + "/memory.pressure")
				c.IOPressureUs = psiTotal(dir + "/io.pressure")
			}
			out = append(out, c)
			if depth >= maxDepth {
				return
			}
			ents, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range ents {
				if e.IsDir() {
					walk(dir+"/"+e.Name(), filepath.Join(rel, e.Name()), depth+1)
				}
			}
		}
		walk(root, "", 0)
		return out, errors.Join(failures...)
	}}
}

// ---------------------------------------------------------------- kernel log

type KmsgRecord struct {
	Prio    int    `json:"prio"` // 0 emerg .. 7 debug
	SeqNo   uint64 `json:"seq"`
	TsUs    uint64 `json:"ts_us"` // CLOCK_MONOTONIC us
	Message string `json:"msg"`
}

type KmsgState struct {
	Records []KmsgRecord `json:"records"`
	Dropped int          `json:"dropped"` // over the per-keyframe cap, or overwritten in the kernel ring
}

// KmsgComponent opens /dev/kmsg at agent start (positioned at the end: older
// history is not "new") and on each collection returns the records logged
// since the previous collection, non-blocking, at warning or worse (OOM
// killer, hung tasks, soft lockups, driver and filesystem errors). Only the
// newest `cap` are kept; the rest are counted in Dropped, never hidden.
func KmsgComponent(maxPrio, cap int) Component {
	fd, openErr := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if openErr == nil {
		unix.Seek(fd, 0, unix.SEEK_END)
	}
	buf := make([]byte, 8192)
	return Component{Name: "kmsg", Collect: func() (any, error) {
		if openErr != nil {
			return nil, openErr
		}
		var s KmsgState
		for {
			n, err := unix.Read(fd, buf)
			if err != nil {
				if errors.Is(err, syscall.EPIPE) { // overwritten in the kernel ring before we read it
					s.Dropped++
					continue
				}
				break // EAGAIN: caught up
			}
			// "prio,seq,ts_us,flags;message\n"
			line := buf[:n]
			semi := bytes.IndexByte(line, ';')
			if semi < 0 {
				continue
			}
			h := bytes.Split(line[:semi], []byte(","))
			if len(h) < 3 {
				continue
			}
			pf, _ := strconv.Atoi(string(h[0]))
			prio := pf & 7
			if prio > maxPrio {
				continue
			}
			msg := line[semi+1:]
			if i := bytes.IndexByte(msg, '\n'); i >= 0 {
				msg = msg[:i]
			}
			if len(s.Records) == cap {
				s.Records = s.Records[1:]
				s.Dropped++
			}
			s.Records = append(s.Records, KmsgRecord{Prio: prio, SeqNo: u64(h[1]), TsUs: u64(h[2]), Message: string(msg)})
		}
		return s, nil
	}, Close: func() {
		if openErr == nil {
			unix.Close(fd)
		}
	}}
}

// ---------------------------------------------------------------- interrupts

// InterruptsComponent sums /proc/interrupts per IRQ line across CPUs and
// returns the busiest lines plus /proc/softirqs totals.
func InterruptsComponent() Component {
	var f fileReader
	return Component{Name: "interrupts", Collect: func() (any, error) {
		b, err := f.read("/proc/interrupts")
		if err != nil {
			return nil, err
		}
		type irq struct {
			Name  string `json:"name"`
			Total uint64 `json:"total"`
		}
		var out []irq
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		head := true
		for sc.Scan() {
			if head {
				head = false
				continue
			}
			fs := bytes.Fields(sc.Bytes())
			if len(fs) < 2 {
				continue
			}
			var t uint64
			for _, x := range fs[1:] {
				v, err := strconv.ParseUint(string(x), 10, 64)
				if err != nil {
					break
				}
				t += v
			}
			out = append(out, irq{Name: string(bytes.TrimSuffix(fs[0], []byte(":"))), Total: t})
		}
		soft := map[string]uint64{}
		if b, err := f.read("/proc/softirqs"); err == nil {
			for _, line := range bytes.Split(b, []byte("\n"))[1:] {
				fs := bytes.Fields(line)
				if len(fs) < 2 {
					continue
				}
				var t uint64
				for _, x := range fs[1:] {
					t += u64(x)
				}
				soft[string(bytes.TrimSuffix(fs[0], []byte(":")))] = t
			}
		}
		return map[string]any{"irqs": out, "softirqs": soft}, nil
	}}
}

// ---------------------------------------------------------------- file handles & sysctls

var sysctls = []string{
	"kernel/pid_max", "kernel/threads-max", "vm/swappiness", "vm/overcommit_memory", "vm/min_free_kbytes", "vm/dirty_ratio",
	"vm/dirty_background_ratio", "net/core/somaxconn", "net/core/netdev_max_backlog", "net/ipv4/tcp_max_syn_backlog",
	"net/ipv4/ip_local_port_range", "net/ipv4/tcp_fin_timeout", "net/ipv4/tcp_tw_reuse", "net/netfilter/nf_conntrack_max", "fs/file-max",
}

// LimitsComponent: kernel-wide resource usage against limits (file handles,
// conntrack, pids) plus the sysctls that bound them.
func LimitsComponent() Component {
	var f fileReader
	return Component{Name: "limits", Collect: func() (any, error) {
		out := map[string]any{}
		if b, err := f.read("/proc/sys/fs/file-nr"); err == nil {
			fs := bytes.Fields(b)
			if len(fs) >= 3 {
				out["file_handles"] = u64(fs[0])
				out["file_max"] = u64(fs[2])
			}
		}
		if b, err := f.read("/proc/sys/net/netfilter/nf_conntrack_count"); err == nil {
			out["conntrack"] = u64(bytes.TrimSpace(b))
		}
		if b, err := f.read("/proc/loadavg"); err == nil {
			// "0.00 0.01 0.05 1/123 4567": running/total tasks
			fs := bytes.Fields(b)
			if len(fs) >= 4 {
				if i := bytes.IndexByte(fs[3], '/'); i > 0 {
					out["tasks_total"] = u64(fs[3][i+1:])
				}
			}
		}
		sc := map[string]string{}
		for _, k := range sysctls {
			if b, err := f.read("/proc/sys/" + k); err == nil {
				sc[strings.ReplaceAll(k, "/", ".")] = string(bytes.Join(bytes.Fields(b), []byte(" ")))
			}
		}
		out["sysctl"] = sc
		return out, nil
	}}
}

// ---------------------------------------------------------------- filesystems

// FSStat is one mounted block-device filesystem (df-style numbers).
type FSStat struct {
	Mount      string  `json:"mount"`
	Type       string  `json:"type"`
	Dev        string  `json:"dev"`                // major:minor
	DevName    string  `json:"dev_name,omitempty"` // kernel name (sda1, dm-0): what kernel log lines name
	SizeBytes  uint64  `json:"size_bytes"`
	AvailBytes uint64  `json:"avail_bytes"` // available to unprivileged users
	UsedPct    float64 `json:"used_pct"`    // used / (used + avail), as df
	Inodes     uint64  `json:"inodes,omitempty"`
	InodesFree uint64  `json:"inodes_free,omitempty"`
	InodesPct  float64 `json:"inodes_used_pct,omitempty"`
	// superblock read-only. Note: since Linux 6.5 ext4's errors=remount-ro
	// no longer sets SB_RDONLY (measured: mountinfo stays "rw" for 20 s after
	// "Remounting filesystem read-only"), so for ext4 only the kernel log shows it.
	ReadOnly bool `json:"read_only,omitempty"`
}

// diskFS: filesystems that live on a block device. Virtual (proc, sysfs,
// cgroup), memory (tmpfs) and union (overlay: its upper dir is counted on the
// underlying filesystem) types are skipped.
var diskFS = map[string]bool{"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "f2fs": true,
	"vfat": true, "exfat": true, "ntfs3": true, "zfs": true, "jfs": true, "reiserfs": true}

// FSComponent: space and inodes of each block-device filesystem, one
// statfs per distinct device (the shortest mount point represents it).
// Disk-full (ENOSPC) and inode exhaustion are invisible to the I/O signals.
func FSComponent() Component {
	var f fileReader
	return Component{Name: "fs", Collect: func() (any, error) {
		b, err := f.read("/proc/self/mountinfo")
		if err != nil {
			return nil, err
		}
		type m struct {
			mount, typ string
			ro         bool
		}
		byDev := map[string]m{}
		for _, line := range bytes.Split(b, []byte{'\n'}) {
			// id parent major:minor root mount opts [optional...] - fstype source superopts
			fields := bytes.Fields(line)
			sep := -1
			for i, x := range fields {
				if len(x) == 1 && x[0] == '-' {
					sep = i
					break
				}
			}
			if sep < 5 || sep+1 >= len(fields) || !diskFS[string(fields[sep+1])] {
				continue
			}
			dev, mnt := string(fields[2]), unescapeMount(string(fields[4]))
			// super options (after the source): the filesystem's own state, which
			// an emergency remount changes while the per-mount flags stay "rw"
			ro := sep+3 < len(fields) && (bytes.Equal(fields[sep+3], []byte("ro")) || bytes.HasPrefix(fields[sep+3], []byte("ro,")))
			if cur, ok := byDev[dev]; !ok || len(mnt) < len(cur.mount) {
				byDev[dev] = m{mnt, string(fields[sep+1]), ro}
			}
		}
		out := make([]FSStat, 0, len(byDev))
		for dev, x := range byDev {
			var st unix.Statfs_t
			if unix.Statfs(x.mount, &st) != nil {
				continue
			}
			bs := uint64(st.Bsize)
			used := (st.Blocks - st.Bfree) * bs
			avail := st.Bavail * bs
			r := FSStat{Mount: x.mount, Type: x.typ, Dev: dev, SizeBytes: st.Blocks * bs, AvailBytes: avail, ReadOnly: x.ro}
			if l, err := os.Readlink("/sys/dev/block/" + dev); err == nil {
				r.DevName = filepath.Base(l)
			}
			if used+avail > 0 {
				r.UsedPct = round3(100 * float64(used) / float64(used+avail))
			}
			if st.Files > 0 {
				r.Inodes, r.InodesFree = st.Files, st.Ffree
				r.InodesPct = round3(100 * float64(st.Files-st.Ffree) / float64(st.Files))
			}
			out = append(out, r)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Mount < out[j].Mount })
		return out, nil
	}}
}

func unescapeMount(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

// ---------------------------------------------------------------- registry

// Registry lists every known component in a stable order.
// The cgroup component uses the BPF cgroup iterator when the kernel has it
// (6.1+): 2.1 ms vs 141 ms for the cgroup files at 1,141 cgroups (experiment K2).
func Registry() []Component {
	root := os.Getenv("REWIND_CGROUP_ROOT")
	if root == "" {
		root = "/sys/fs/cgroup"
	}
	// Kubernetes container scopes can be more than three levels deep.
	cg := CgroupComponent(root, 64, true)
	cg.Backend = "cgroupfs"
	if it, err := LoadCgroupIter(root); err == nil {
		cg = CgroupIterComponent(it)
		cg.Backend = "bpf_iter"
	}
	list := []Component{
		SchedComponent(), MemoryComponent(), SlabComponent(), DiskComponent(), NetComponent(),
		cg, KmsgComponent(4, 200), InterruptsComponent(), LimitsComponent(), FSComponent(),
	}
	for i := range list {
		if list[i].Backend == "" {
			list[i].Backend = "procfs"
		}
	}
	return list
}

// Timed runs one collection and reports its wall time.
func (c Component) Timed() (any, time.Duration, error) {
	t0 := time.Now()
	v, err := c.Collect()
	return v, time.Since(t0), err
}

// BenchVariants: alternative collectors compared in experiment K2 (not registered).
func BenchVariants() []Component {
	var out []Component
	for _, l := range []string{"full", "nopsi", "core", "cpu"} {
		c := CgroupComponentLevel("/sys/fs/cgroup", 3, l)
		c.Name = "cgroup_" + l
		out = append(out, c)
	}
	if it, err := LoadCgroupIter("/sys/fs/cgroup"); err == nil {
		c := CgroupIterComponent(it)
		c.Name = "cgroup_iter"
		out = append(out, c)
	}
	return out
}
