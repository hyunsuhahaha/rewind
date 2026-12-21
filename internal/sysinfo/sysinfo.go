// Package sysinfo reads cheap host signals from procfs: PSI, CPU usage,
// TCP SNMP counters, per-process CPU, and the agent's own resource usage.
package sysinfo

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// PSI holds cumulative stall totals (microseconds) and kernel averages.
type PSI struct {
	SomeTotalUs uint64  `json:"some_total_us"`
	FullTotalUs uint64  `json:"full_total_us"`
	SomeAvg10   float64 `json:"some_avg10"`
	FullAvg10   float64 `json:"full_avg10"`
}

// ReadPSI reads /proc/pressure/<res> (res = cpu|io|memory).
func ReadPSI(res string) (PSI, error) {
	var p PSI
	b, err := os.ReadFile("/proc/pressure/" + res)
	if err != nil {
		return p, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		var avg10 float64
		var total uint64
		for _, kv := range f[1:] {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "avg10":
				avg10, _ = strconv.ParseFloat(v, 64)
			case "total":
				total, _ = strconv.ParseUint(v, 10, 64)
			}
		}
		if f[0] == "some" {
			p.SomeAvg10, p.SomeTotalUs = avg10, total
		} else if f[0] == "full" {
			p.FullAvg10, p.FullTotalUs = avg10, total
		}
	}
	return p, nil
}

// CPUTimes is the aggregate line of /proc/stat in clock ticks.
type CPUTimes struct {
	Busy, Total  uint64
	Steal        uint64
	ProcsRunning uint64 // instantaneous runnable tasks (includes the reader itself)
}

func ReadCPUTimes() (CPUTimes, error) {
	var c CPUTimes
	f, err := os.Open("/proc/stat")
	if err != nil {
		return c, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return c, fmt.Errorf("empty /proc/stat")
	}
	fields := strings.Fields(sc.Text())[1:]
	for i, s := range fields {
		v, _ := strconv.ParseUint(s, 10, 64)
		c.Total += v
		// user nice system idle iowait irq softirq steal guest guest_nice
		if i != 3 && i != 4 && i < 8 {
			c.Busy += v
		}
		if i == 7 {
			c.Steal = v
		}
		if i >= 8 { // guest time is already included in user
			c.Total -= v
		}
	}
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "procs_running "); ok {
			c.ProcsRunning, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			break
		}
	}
	return c, nil
}

// TCPCounters from /proc/net/snmp (cumulative).
type TCPCounters struct {
	OutSegs     uint64 `json:"out_segs"`
	RetransSegs uint64 `json:"retrans_segs"`
}

func ReadTCPCounters() (TCPCounters, error) { return ReadTCPCountersAt("/proc") }

// ReadTCPCountersAt reads <proc>/net/snmp: "/proc" for the reader's own
// network namespace, "/proc/<pid>" for the namespace of that process.
func ReadTCPCountersAt(proc string) (TCPCounters, error) {
	var t TCPCounters
	b, err := os.ReadFile(proc + "/net/snmp")
	if err != nil {
		return t, err
	}
	var hdr []string
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "Tcp:") {
			continue
		}
		f := strings.Fields(line)
		if hdr == nil {
			hdr = f
			continue
		}
		for i := 1; i < len(f) && i < len(hdr); i++ {
			v, _ := strconv.ParseUint(f[i], 10, 64)
			switch hdr[i] {
			case "OutSegs":
				t.OutSegs = v
			case "RetransSegs":
				t.RetransSegs = v
			}
		}
		break
	}
	return t, nil
}

// ProcCPU is cumulative utime+stime (ticks) per process.
type ProcCPU struct {
	PID       int
	Comm      string
	Ticks     uint64
	StartTime uint64 // ticks since boot (identity guard against PID reuse)
}

// ScanProcs reads /proc/*/stat. Cost scales with #processes; called at a
// low rate by the sampler.
func ScanProcs(buf []ProcCPU) []ProcCPU {
	buf = buf[:0]
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return buf
	}
	var data [1024]byte
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		f, err := os.Open(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		n, _ := f.Read(data[:])
		f.Close()
		p, ok := parseStat(pid, data[:n])
		if ok {
			buf = append(buf, p)
		}
	}
	return buf
}

func parseStat(pid int, b []byte) (ProcCPU, bool) {
	l := bytes.IndexByte(b, '(')
	r := bytes.LastIndexByte(b, ')')
	if l < 0 || r < l {
		return ProcCPU{}, false
	}
	f := strings.Fields(string(b[r+1:]))
	// after ')' : state(0) ppid(1) ... utime(11) stime(12) ... starttime(19)
	if len(f) < 20 {
		return ProcCPU{}, false
	}
	ut, _ := strconv.ParseUint(f[11], 10, 64)
	st, _ := strconv.ParseUint(f[12], 10, 64)
	start, _ := strconv.ParseUint(f[19], 10, 64)
	return ProcCPU{PID: pid, Comm: string(b[l+1 : r]), Ticks: ut + st, StartTime: start}, true
}

// TopCPU computes per-process CPU (cores) between two scans.
type TopProc struct {
	PID   int     `json:"pid"`
	Comm  string  `json:"comm"`
	Cores float64 `json:"cores"`
}

const ClockTicks = 100 // USER_HZ on Linux x86-64

func TopCPU(prev, cur []ProcCPU, seconds float64, n int) []TopProc {
	type key struct {
		pid   int
		start uint64
	}
	pm := make(map[key]uint64, len(prev))
	for _, p := range prev {
		pm[key{p.PID, p.StartTime}] = p.Ticks
	}
	var out []TopProc
	for _, c := range cur {
		old, ok := pm[key{c.PID, c.StartTime}]
		if !ok || c.Ticks < old {
			continue
		}
		cores := float64(c.Ticks-old) / ClockTicks / seconds
		if cores >= 0.01 {
			out = append(out, TopProc{PID: c.PID, Comm: c.Comm, Cores: round3(cores)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cores > out[j].Cores })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// CommShare aggregates CPU by process name: many short-lived or forked
// workers (e.g. 24 stress workers at 0.5 core each) would otherwise be
// invisible in a per-PID top-N.
type CommShare struct {
	Comm  string  `json:"comm"`
	Procs int     `json:"procs"`
	Cores float64 `json:"cores"`
}

func TopComm(prev, cur []ProcCPU, seconds float64, n int) []CommShare {
	type key struct {
		pid   int
		start uint64
	}
	pm := make(map[key]uint64, len(prev))
	for _, p := range prev {
		pm[key{p.PID, p.StartTime}] = p.Ticks
	}
	agg := map[string]*CommShare{}
	for _, c := range cur {
		old, ok := pm[key{c.PID, c.StartTime}]
		if !ok || c.Ticks <= old {
			continue
		}
		a := agg[c.Comm]
		if a == nil {
			a = &CommShare{Comm: c.Comm}
			agg[c.Comm] = a
		}
		a.Procs++
		a.Cores += float64(c.Ticks-old) / ClockTicks / seconds
	}
	out := make([]CommShare, 0, len(agg))
	for _, a := range agg {
		if a.Cores >= 0.01 {
			a.Cores = round3(a.Cores)
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cores > out[j].Cores })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// DiskStat holds cumulative counters of one whole block device.
type DiskStat struct {
	Name        string
	IOs         uint64 // reads + writes completed
	IOTicksMs   uint64 // time the device had I/O in flight
	QueueTimeMs uint64 // weighted time in queue (sum of in-flight * time)
}

// ReadDiskStats reads /proc/diskstats for whole disks only (not partitions,
// loop or ram devices). Only counters are read: no I/O content.
func ReadDiskStats() ([]DiskStat, error) {
	b, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return nil, err
	}
	var out []DiskStat
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 14 {
			continue
		}
		name := f[2]
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
			continue
		}
		if _, err := os.Stat("/sys/block/" + name); err != nil {
			continue // partition
		}
		u := func(i int) uint64 { v, _ := strconv.ParseUint(f[i], 10, 64); return v }
		out = append(out, DiskStat{Name: name, IOs: u(3) + u(7), IOTicksMs: u(12), QueueTimeMs: u(13)})
	}
	return out, nil
}

func round3(f float64) float64 { return float64(int64(f*1000+0.5)) / 1000 }

// SelfUsage is the agent's own resource usage.
type SelfUsage struct {
	CPUSeconds float64
	RSSBytes   uint64
	WriteBytes uint64 // /proc/self/io write_bytes (actual storage writes)
}

func ReadSelf() SelfUsage {
	var s SelfUsage
	var ru unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &ru) == nil {
		s.CPUSeconds = float64(ru.Utime.Sec+ru.Stime.Sec) + float64(ru.Utime.Usec+ru.Stime.Usec)/1e6
	}
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		f := strings.Fields(string(b))
		if len(f) > 1 {
			v, _ := strconv.ParseUint(f[1], 10, 64)
			s.RSSBytes = v * uint64(os.Getpagesize())
		}
	}
	if b, err := os.ReadFile("/proc/self/io"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "write_bytes: "); ok {
				s.WriteBytes, _ = strconv.ParseUint(v, 10, 64)
			}
		}
	}
	return s
}

// Node identity.
type NodeInfo struct {
	NodeID        string `json:"node_id"`
	Hostname      string `json:"hostname"`
	KernelRelease string `json:"kernel_release"`
	KernelVersion string `json:"kernel_version"`
	BootID        string `json:"boot_id"`
	NumCPU        int    `json:"num_cpu"`
}

func ReadNode(numCPU int) NodeInfo {
	var u unix.Utsname
	_ = unix.Uname(&u)
	n := NodeInfo{
		KernelRelease: unix.ByteSliceToString(u.Release[:]),
		KernelVersion: unix.ByteSliceToString(u.Version[:]),
		NumCPU:        numCPU,
	}
	n.Hostname, _ = os.Hostname()
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		n.BootID = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/etc/machine-id"); err == nil {
		n.NodeID = strings.TrimSpace(string(b))
	}
	if v := os.Getenv("REWIND_NODE_ID"); v != "" {
		n.NodeID = v
	}
	if n.NodeID == "" {
		n.NodeID = n.Hostname
	}
	return n
}

// DiskFree returns free and total bytes of the filesystem holding path.
func DiskFree(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err = unix.Statfs(path, &st); err != nil {
		return
	}
	return st.Bavail * uint64(st.Bsize), st.Blocks * uint64(st.Bsize), nil
}

// MemTotalBytes is MemTotal from /proc/meminfo (0 if unreadable).
func MemTotalBytes() uint64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.ParseUint(f[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}
