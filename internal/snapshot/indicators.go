package snapshot

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// Indicators turn raw component counters into named, comparable values:
// rates between two keyframes and gauges at one keyframe. The incident view
// compares the value at the trigger with the pre-incident baseline and lists
// what changed. Experiment L checks, per fault scenario, whether the
// indicator that names the cause actually fires.

type Indicator struct {
	Component string  `json:"component"`
	Name      string  `json:"name"`
	Unit      string  `json:"unit"`
	Value     float64 `json:"value"`
	Baseline  float64 `json:"baseline"`
	Fired     bool    `json:"fired"`
	Detail    string  `json:"detail,omitempty"`
	// Top: the largest contributors to Value (cgroup path, local port,
	// device, process name), so the incident view and the investigation
	// engine can say *which* workload, not only that a node-level value moved.
	Top []Contrib `json:"top,omitempty"`
	// Trend (gauges only): "rising" when the value kept growing over the
	// keyframes between the baseline end and the trigger - the signature of
	// accumulation (leaks, backlogs) as opposed to a one-off burst.
	Trend string `json:"trend,omitempty"`
}

type Contrib struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
}

// tops collects contributors while computing values at the trigger; nil
// while computing baseline values (no allocation on that path).
type tops map[string][]Contrib

func (t tops) set(key string, c []Contrib) {
	if t != nil && len(c) > 0 {
		t[key] = c
	}
}

const topN = 3

// topOf returns the n largest positive values. With hier, cgroup paths whose
// value is mostly explained (>= 80 %) by a listed descendant are dropped, so
// a hierarchical counter (cpu usage, oom_kill) names the leaf workload rather
// than every ancestor.
func topOf(v map[string]float64, hier bool, n int) []Contrib {
	var c []Contrib
	for k, x := range v {
		if x > 0 {
			c = append(c, Contrib{k, round3(x)})
		}
	}
	sort.Slice(c, func(i, j int) bool {
		if c[i].Value != c[j].Value {
			return c[i].Value > c[j].Value
		}
		return len(c[i].Name) > len(c[j].Name)
	})
	if hier {
		var keep []Contrib
		for _, x := range c {
			explained := false
			for _, y := range c {
				if y.Name != x.Name && strings.HasPrefix(y.Name, strings.TrimSuffix(x.Name, "/")+"/") && y.Value >= 0.8*x.Value {
					explained = true
					break
				}
			}
			if !explained {
				keep = append(keep, x)
			}
		}
		c = keep
	}
	if len(c) > n {
		c = c[:n]
	}
	return c
}

// spec: fired when value >= max(Min, baseline*Factor + Add).
type spec struct {
	comp, name, unit string
	min, factor, add float64
}

var specs = map[string]spec{}

func def(comp, name, unit string, min, factor, add float64) string {
	k := comp + "." + name
	specs[k] = spec{comp, name, unit, min, factor, add}
	return k
}

var (
	iCPUUtil      = def("sched", "cpu_busy_pct", "%", 85, 1.5, 10)
	iRunWait      = def("sched", "runqueue_wait_ms_per_s_per_cpu", "ms/s/cpu", 100, 3, 20)
	iIOWait       = def("sched", "iowait_pct", "%", 10, 3, 5)
	iProcsRunning = def("sched", "procs_running_per_cpu", "tasks/cpu", 1.5, 2, 0.5)
	iProcsBlocked = def("sched", "procs_blocked", "tasks", 4, 3, 2)
	iForks        = def("sched", "forks_per_s", "/s", 200, 5, 50)
	iCtx          = def("sched", "ctxsw_per_s", "/s", 50000, 3, 10000)

	iMemAvail   = def("memory", "mem_used_pct", "%", 90, 1.15, 5)
	iMajflt     = def("memory", "pgmajfault_per_s", "/s", 100, 5, 50)
	iScanDirect = def("memory", "pgscan_direct_per_s", "pages/s", 1000, 5, 500)
	iAllocStall = def("memory", "allocstall_per_s", "/s", 1, 5, 1)
	iOOM        = def("memory", "oom_kill", "kills", 1, 1, 1)
	iDirty      = def("memory", "dirty_writeback_mb", "MB", 256, 4, 64)
	iRefault    = def("memory", "workingset_refault_per_s", "pages/s", 1000, 5, 500)

	iSlabMem = def("memory", "slab_growth_mb", "MB", 128, 1, 128)
	iSlab    = def("slab", "top_cache_growth_mb", "MB", 64, 1, 64)

	iDiskUtil  = def("disk", "busiest_util_pct", "%", 80, 2, 20)
	iDiskQueue = def("disk", "busiest_avg_queue", "requests", 4, 4, 2)
	iDiskAwait = def("disk", "busiest_await_ms", "ms", 20, 4, 10)

	iRetrans    = def("netstat", "tcp_retrans_segs_per_s", "/s", 20, 5, 10)
	iTimeouts   = def("netstat", "tcp_timeouts_per_s", "/s", 2, 5, 1)
	iListenOvf  = def("netstat", "listen_overflows", "drops", 1, 1, 1)
	iSoftnetDrp = def("netstat", "softnet_dropped", "packets", 1, 1, 1)
	iUDPErr     = def("netstat", "udp_rcvbuf_errors", "datagrams", 1, 1, 1)

	iThrottle  = def("cgroup", "max_throttled_pct", "% of periods", 20, 2, 10)
	iCgOOM     = def("cgroup", "oom_kill", "kills", 1, 1, 1)
	iCgMemMax  = def("cgroup", "memory_max_events", "events", 1, 1, 1)
	iCgMemHigh = def("cgroup", "memory_high_events", "events/s", 10, 5, 10)
	// not an indicator of its own: the top CPU consumers by cgroup, attached
	// to sched.cpu_busy_pct so a saturated node names its noisy neighbour
	iCgCPUCores = "cgroup._cpu_cores"
	iCgPids     = def("cgroup", "max_pids_pct", "% of pids.max", 90, 1.2, 10)
	iCgMemPress = def("cgroup", "max_memory_pressure_pct", "% stalled", 10, 3, 5)
	iCgIOPress  = def("cgroup", "max_io_pressure_pct", "% stalled", 20, 3, 10)
	iCgCPUPress = def("cgroup", "max_cpu_pressure_pct", "% stalled", 30, 2, 10)
	// cpu.pressure of the most throttled cgroup's own subtree (same scale)
	iThrCPUPress = def("cgroup", "throttled_cpu_pressure_pct", "% stalled", 30, 2, 10)

	iKmsgErr = def("kmsg", "kernel_warnings", "records", 1, 1, 1)

	iIRQ = def("interrupts", "busiest_irq_per_s", "/s", 20000, 4, 5000)

	iFiles = def("limits", "file_handles_pct", "% of file-max", 80, 1.2, 10)

	iDThreads = def("process", "d_state_threads", "threads", 4, 3, 2)
	iZombies  = def("process", "zombies", "processes", 20, 3, 10)
	iProcs    = def("process", "process_count", "processes", 0, 1.2, 200)

	iCloseWait = def("socket", "close_wait", "sockets", 20, 3, 10)
	iSynRecv   = def("socket", "syn_recv", "sockets", 50, 3, 20)
	iListenFul = def("socket", "listen_queue_full", "listeners", 1, 1, 1)
	iSockRetr  = def("socket", "retransmitting_sockets", "sockets", 5, 3, 3)
	iSynSent   = def("socket", "syn_sent", "sockets", 20, 3, 10)

	// Added for experiment N (operational faults); thresholds set before it ran.
	iFDPct     = def("process", "max_fd_pct", "% of RLIMIT_NOFILE", 90, 1.1, 5)
	iRSSGrowth = def("process", "max_rss_growth_mb", "MB", 128, 1, 128)
	iFSUsed    = def("fs", "max_used_pct", "% used", 95, 1, 0.5)
	iFSInodes  = def("fs", "max_inodes_used_pct", "% inodes", 95, 1, 0.5)

	// Added from the failure catalog (docs/failure-catalog.md) before experiment N2 ran.
	// TIME_WAIT: the default local port range holds 28,232 ports per
	// (source ip, destination ip:port); a busy client normally keeps a few
	// thousand. 10,000 = about a third of the range.
	iTimeWait = def("socket", "time_wait", "sockets", 10000, 2, 2000)
	// read-only filesystems that were writable at baseline (emergency remount)
	iFSRO     = def("fs", "read_only_count", "filesystems", 1, 1, 1)
	iFSDevMap = "fs._devices"

	// Added after experiment N2 (thread_leak: threads, not processes, filled
	// pids.max, so the process count never moved). Same spec as process_count.
	iThreads = def("process", "thread_count", "threads", 0, 1.2, 200)
)

func comp[T any](k *Keyframe, name string) (T, bool) {
	var v T
	raw, ok := k.Components[name]
	if !ok {
		return v, false
	}
	return v, json.Unmarshal(raw, &v) == nil
}

// gauges: values readable from one keyframe.
func gauges(k *Keyframe, t tops) map[string]float64 {
	g := map[string]float64{}
	if s, ok := comp[SchedState](k, "sched"); ok && len(s.PerCPU) > 0 {
		g[iProcsRunning] = float64(s.ProcsRunning) / float64(len(s.PerCPU))
		g[iProcsBlocked] = float64(s.ProcsBlocked)
	}
	if m, ok := comp[MemState](k, "memory"); ok && m.Meminfo["MemTotal"] > 0 {
		g[iMemAvail] = 100 * (1 - float64(m.Meminfo["MemAvailable"])/float64(m.Meminfo["MemTotal"]))
		g[iDirty] = float64(m.Meminfo["Dirty"]+m.Meminfo["Writeback"]) / (1 << 20)
		g["_slab"] = float64(m.Meminfo["Slab"]) / (1 << 20)
	}
	if cs, ok := comp[[]CgroupStat](k, "cgroup"); ok {
		mx := 0.0
		per := map[string]float64{}
		for _, c := range cs {
			if c.PidsMax > 0 && c.PidsMax < 1<<22 {
				v := 100 * float64(c.PidsCurrent) / float64(c.PidsMax)
				mx = math.Max(mx, v)
				if t != nil {
					per[c.Path] = v
				}
			}
		}
		g[iCgPids] = mx
		t.set(iCgPids, topOf(per, false, topN))
	}
	if fs, ok := comp[[]FSStat](k, "fs"); ok {
		var used, ino, ro float64
		devMount := map[string]string{}
		ub, ib, rb := map[string]float64{}, map[string]float64{}, map[string]float64{}
		for _, f := range fs {
			if f.ReadOnly {
				ro++
				rb[fmt.Sprintf("%s (%s, dev %s)", f.Mount, f.Type, f.Dev)] = 1
			}
			used, ino = math.Max(used, f.UsedPct), math.Max(ino, f.InodesPct)
			if t != nil {
				ub[fmt.Sprintf("%s (%s, %s free)", f.Mount, f.Type, humanBytes(f.AvailBytes))] = f.UsedPct
				if f.DevName != "" {
					devMount[f.DevName] = f.Mount
				}
				ib[fmt.Sprintf("%s (%s, %d inodes free)", f.Mount, f.Type, f.InodesFree)] = f.InodesPct
			}
		}
		g[iFSUsed], g[iFSInodes], g[iFSRO] = used, ino, ro
		// not an indicator: kernel device name -> mount, so a kernel log line
		// ("I/O error, dev dm-0") can be tied to the filesystem it hits
		if t != nil {
			var m []Contrib
			for d, mnt := range devMount {
				m = append(m, Contrib{Name: d + "=" + mnt})
			}
			sort.Slice(m, func(i, j int) bool { return m[i].Name < m[j].Name })
			t.set(iFSDevMap, m)
		}
		t.set(iFSRO, topOf(rb, false, topN))
		t.set(iFSUsed, topOf(ub, false, topN))
		t.set(iFSInodes, topOf(ib, false, topN))
	}
	if l, ok := comp[map[string]any](k, "limits"); ok {
		fh, _ := l["file_handles"].(float64)
		fm, _ := l["file_max"].(float64)
		if fm > 0 {
			g[iFiles] = 100 * fh / fm
		}
	}
	if len(k.Processes) > 0 {
		var d, z, th float64
		var thBy map[string]float64
		if t != nil {
			thBy = map[string]float64{}
		}
		for _, p := range k.Processes {
			d += float64(p.DThreads)
			th += float64(p.Threads)
			if p.State == "Z" {
				z++
			}
			if thBy != nil {
				thBy[p.Comm] += float64(p.Threads)
			}
		}
		g[iDThreads], g[iZombies], g[iProcs], g[iThreads] = d, z, float64(len(k.Processes)), th
		t.set(iThreads, topOf(thBy, false, topN))
		fdBy := map[string]float64{}
		fdMax := 0.0
		for _, p := range k.Processes {
			if p.NoFile > 0 {
				v := 100 * float64(p.FDNext) / float64(p.NoFile)
				fdMax = math.Max(fdMax, v)
				if t != nil && v > 0 {
					fdBy[fmt.Sprintf("%s (pid %d, %d/%d fds)", p.Comm, p.HostKey(), p.FDNext, p.NoFile)] = v
				}
			}
		}
		g[iFDPct] = fdMax
		t.set(iFDPct, topOf(fdBy, false, topN))
		if t != nil {
			byComm, dBy := map[string]float64{}, map[string]float64{}
			for _, p := range k.Processes {
				byComm[p.Comm]++
				if p.DThreads > 0 {
					dBy[p.Comm] += float64(p.DThreads)
				}
			}
			t.set(iProcs, topOf(byComm, false, topN))
			t.set(iDThreads, topOf(dBy, false, topN))
		}
	}
	if len(k.Sockets) > 0 {
		var cw, sr, full, ss, tw float64
		var cwBy, srBy, fullBy, ssBy, twBy map[string]float64
		if t != nil {
			cwBy, srBy, fullBy, ssBy, twBy = map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}
		}
		// sockets of other namespaces (pods) are labelled with the
		// namespace's owner, so "port 8080" names which pod's 8080.
		// Unlabelled: the agent's own netns (NetNS 0) and the host's (the
		// netns of init, when the agent runs in a pod of its own)
		var hostNS uint32
		owner := map[uint32]string{}
		if t != nil {
			hostNS = hostNetNS(k.Processes)
			for _, r := range NetNamespaces(k.Processes) {
				owner[r.Inode] = r.Comm
			}
		}
		where := func(s Socket) string {
			if s.NetNS == 0 || s.NetNS == hostNS || owner[s.NetNS] == "" {
				return ""
			}
			return " in netns of " + owner[s.NetNS]
		}
		port := func(s Socket) string { return fmt.Sprintf("local port %d%s", s.SPort, where(s)) }
		for _, s := range k.Sockets {
			switch s.State {
			case 2: // SYN_SENT: connect() waiting for the peer; the remote names the upstream
				ss++
				if t != nil {
					ssBy[fmt.Sprintf("remote %s:%d%s", s.Dst, s.DPort, where(s))]++
				}
			case 6: // TIME_WAIT: the local side closed first; ports stay reserved for 60 s per destination
				tw++
				if t != nil {
					twBy[fmt.Sprintf("remote %s:%d%s", s.Dst, s.DPort, where(s))]++
				}
			case 8: // CLOSE_WAIT: the local side has not closed; the local port names the service
				cw++
				if t != nil {
					cwBy[port(s)]++
				}
			case 3, 12: // SYN_RECV, NEW_SYN_RECV
				sr++
				if t != nil {
					srBy[port(s)]++
				}
			case 10: // LISTEN: accept queue (recv_q) over its limit (send_q = backlog)
				// iterator and sock_diag report ack_backlog / max_ack_backlog;
				// the kernel drops when ack_backlog > max_ack_backlog
				// (sk_acceptq_is_full), so a queue *at* the backlog still
				// accepts one more. /proc/net/tcp has no backlog (tx_queue
				// reads 0): those rows cannot be judged, nor can a sock_diag
				// row of a listen(fd, 0) listener (Sk 0, send_q 0).
				if (s.Sk != 0 || s.SendQ > 0) && s.RecvQ > s.SendQ {
					full++
					if t != nil {
						fullBy[fmt.Sprintf("listener port %d (backlog %d)%s", s.SPort, s.SendQ, where(s))] = float64(s.RecvQ)
					}
				}
			}
		}
		g[iCloseWait], g[iSynRecv], g[iListenFul], g[iSynSent], g[iTimeWait] = cw, sr, full, ss, tw
		t.set(iTimeWait, topOf(twBy, false, topN))
		t.set(iSynSent, topOf(ssBy, false, topN))
		t.set(iCloseWait, topOf(cwBy, false, topN))
		t.set(iSynRecv, topOf(srBy, false, topN))
		t.set(iListenFul, topOf(fullBy, false, topN))
	}
	return g
}

// rates: values that need two keyframes a (earlier) and b.
func rates(a, b *Keyframe, t tops) map[string]float64 {
	r := map[string]float64{}
	dt := float64(int64(b.Ts())-int64(a.Ts())) / 1e9
	if dt <= 0 {
		return r
	}
	if sa, ok := comp[SchedState](a, "sched"); ok {
		if sb, ok := comp[SchedState](b, "sched"); ok && len(sa.PerCPU) == len(sb.PerCPU) && len(sb.PerCPU) > 0 {
			var busy, total, iow, wait float64
			for i := range sb.PerCPU {
				x, y := sa.PerCPU[i], sb.PerCPU[i]
				tot := func(c CPUStat) uint64 {
					return c.User + c.Nice + c.System + c.Idle + c.IOWait + c.IRQ + c.SoftIRQ + c.Steal
				}
				// iowait may go backwards (proc(5)); idle+iowait together
				// do not, so busy is derived from the sum and iowait is capped by it
				t := ud(tot(x), tot(y))
				idle := math.Min(ud(x.Idle+x.IOWait, y.Idle+y.IOWait), t)
				busy += t - idle
				total += t
				iow += math.Min(ud(x.IOWait, y.IOWait), idle)
				wait += ud(x.WaitNs, y.WaitNs)
			}
			if total > 0 {
				r[iCPUUtil] = 100 * busy / total
				r[iIOWait] = 100 * iow / total
			}
			r[iRunWait] = wait / 1e6 / dt / float64(len(sb.PerCPU))
			r[iForks] = ud(sa.Forks, sb.Forks) / dt
			r[iCtx] = ud(sa.Ctxt, sb.Ctxt) / dt
		}
	}
	if ma, ok := comp[MemState](a, "memory"); ok {
		if mb, ok := comp[MemState](b, "memory"); ok {
			d := func(k string) float64 { return float64(mb.Vmstat[k]) - float64(ma.Vmstat[k]) }
			r[iMajflt] = d("pgmajfault") / dt
			r[iScanDirect] = d("pgscan_direct") / dt
			r[iAllocStall] = (d("allocstall_normal") + d("allocstall_movable")) / dt
			r[iRefault] = (d("workingset_refault_anon") + d("workingset_refault_file")) / dt
		}
	}
	if da, ok := comp[[]DiskDev](a, "disk"); ok {
		if db, ok := comp[[]DiskDev](b, "disk"); ok {
			prev := map[string]DiskDev{}
			for _, d := range da {
				prev[d.Name] = d
			}
			var util, q, await float64
			busiest := ""
			for _, y := range db {
				x, ok := prev[y.Name]
				if !ok {
					continue
				}
				u := ud(x.IOMs, y.IOMs) / (dt * 1000) * 100
				if u > util {
					util, busiest = u, y.Name
					q = ud(x.WeightedMs, y.WeightedMs) / (dt * 1000)
					ios := ud(x.Reads+x.Writes, y.Reads+y.Writes)
					if ios > 0 {
						await = ud(x.ReadMs+x.WriteMs, y.ReadMs+y.WriteMs) / ios
					} else {
						await = 0
					}
				}
			}
			r[iDiskUtil], r[iDiskQueue], r[iDiskAwait] = math.Min(util, 100), q, await
			if busiest != "" {
				for _, k := range []string{iDiskUtil, iDiskQueue, iDiskAwait} {
					t.set(k, []Contrib{{busiest, round3(r[k])}})
				}
			}
		}
	}
	if na, ok := comp[NetState](a, "netstat"); ok {
		if nb, ok := comp[NetState](b, "netstat"); ok {
			// node total = the agent's netns + every other netns present in
			// both keyframes; per-netns deltas, so a pod that disappears
			// cannot make the total go backwards
			retr := cdelta(na.TCP, nb.TCP, "RetransSegs")
			tmo := cdelta(na.TCPExt, nb.TCPExt, "TCPTimeouts")
			lo := listenDrops(na.TCPExt, nb.TCPExt)
			var loBy, retrBy map[string]float64
			hostNS := hostNetNS(b.Processes)
			if t != nil {
				loBy, retrBy = map[string]float64{}, map[string]float64{}
				if lo > 0 {
					loBy["agent netns"] = lo
				}
				if retr > 0 {
					retrBy["agent netns"] = retr / dt
				}
			}
			prevNS := make(map[uint32]NSCounters, len(na.NS))
			for _, c := range na.NS {
				prevNS[c.Inode] = c
			}
			for _, c := range nb.NS {
				p, ok := prevNS[c.Inode]
				if !ok {
					continue
				}
				dr := cdelta(p.TCP, c.TCP, "RetransSegs")
				dl := listenDrops(p.TCPExt, c.TCPExt)
				retr += dr
				tmo += cdelta(p.TCPExt, c.TCPExt, "TCPTimeouts")
				lo += dl
				if t != nil {
					label := fmt.Sprintf("netns of %s (pid %d)", c.Owner, c.PID)
					if c.Inode == hostNS {
						label = "host netns"
					}
					if dl > 0 {
						loBy[label] += dl
					}
					if dr > 0 {
						retrBy[label] += dr / dt
					}
				}
			}
			r[iRetrans] = retr / dt
			r[iTimeouts] = tmo / dt
			r[iListenOvf] = lo
			t.set(iListenOvf, topOf(loBy, false, topN))
			t.set(iRetrans, topOf(retrBy, false, topN))
			r[iUDPErr] = cdelta(na.UDP, nb.UDP, "RcvbufErrors")
			// softnet_stat has one row per online CPU: rows shift when a CPU
			// goes offline, so rows are only compared when the count matches
			if len(na.Softnet) == len(nb.Softnet) {
				var drop float64
				for i := range nb.Softnet {
					drop += ud(na.Softnet[i][1], nb.Softnet[i][1])
				}
				r[iSoftnetDrp] = drop
			}
		}
	}
	if ca, ok := comp[[]CgroupStat](a, "cgroup"); ok {
		if cb, ok := comp[[]CgroupStat](b, "cgroup"); ok {
			prev := map[string]CgroupStat{}
			for _, c := range ca {
				prev[c.Path] = c
			}
			var thr, oom, mmax, mhigh, mp, ip, cp float64
			throttle, cpuPress := map[string]float64{}, map[string]float64{}
			var by map[string]map[string]float64
			if t != nil {
				by = map[string]map[string]float64{}
				for _, k := range []string{iThrottle, iCgOOM, iCgMemMax, iCgMemHigh, iCgMemPress, iCgIOPress, iCgCPUPress, iCgCPUCores} {
					by[k] = map[string]float64{}
				}
			}
			put := func(k, path string, v float64) {
				if by != nil && v > 0 {
					by[k][path] = v
				}
			}
			for _, y := range cb {
				x, ok := prev[y.Path]
				if !ok || cgroupRecreated(x, y) {
					// a recreated cgroup (pod restart under the same path)
					// restarts its counters from zero: a delta against the old
					// incarnation would wrap uint64 and read as a flood of
					// OOM kills / throttling
					continue
				}
				// at least minThrottlePeriods enforcement periods: an idle pod
				// with a limit runs 1 period and, if throttled in it, reads 100%
				if p := float64(y.NrPeriods - x.NrPeriods); p >= minThrottlePeriods {
					v := 100 * float64(y.NrThrottled-x.NrThrottled) / p
					thr = math.Max(thr, v)
					put(iThrottle, y.Path, v)
					throttle[y.Path] = v
				}
				if y.Path != "/" { // root's oom counters double-count children
					oom += float64(y.OOMKill - x.OOMKill)
					mmax += float64(y.MemMaxEvents - x.MemMaxEvents)
					mhigh += float64(y.MemHighEvents-x.MemHighEvents) / dt
					put(iCgOOM, y.Path, float64(y.OOMKill-x.OOMKill))
					put(iCgMemMax, y.Path, float64(y.MemMaxEvents-x.MemMaxEvents))
					put(iCgMemHigh, y.Path, float64(y.MemHighEvents-x.MemHighEvents)/dt)
					put(iCgCPUCores, y.Path, float64(y.CPUUsageUs-x.CPUUsageUs)/(dt*1e6))
				}
				v := float64(y.MemPressureUs-x.MemPressureUs) / (dt * 1e6) * 100
				mp = math.Max(mp, v)
				put(iCgMemPress, y.Path, v)
				v = float64(y.IOPressureUs-x.IOPressureUs) / (dt * 1e6) * 100
				ip = math.Max(ip, v)
				put(iCgIOPress, y.Path, v)
				v = float64(y.CPUPressureUs-x.CPUPressureUs) / (dt * 1e6) * 100
				cp = math.Max(cp, v)
				put(iCgCPUPress, y.Path, v)
				cpuPress[y.Path] = v
			}
			r[iThrottle], r[iCgOOM], r[iCgMemMax], r[iCgMemHigh] = thr, oom, mmax, mhigh
			r[iCgMemPress], r[iCgIOPress], r[iCgCPUPress] = mp, ip, cp
			// CPU stall of the throttled cgroup itself (or its children),
			// looked up directly: the node-wide maximum is almost always
			// the root or a slice, which would "agree" with any throttling
			if path, v, ok := throttledStall(throttle, cpuPress); ok {
				r[iThrCPUPress] = v
				if t != nil {
					t.set(iThrCPUPress, []Contrib{{Name: path, Value: round3(v)}})
				}
			}
			if by != nil {
				// hierarchical counters name the leaf; per-cgroup ratios are not hierarchical
				hier := map[string]bool{iCgOOM: true, iCgMemMax: true, iCgMemHigh: true, iCgCPUCores: true}
				for k, m := range by {
					t.set(k, topOf(m, hier[k], topN))
				}
			}
		}
	}
	if ia, ok := comp[map[string]json.RawMessage](a, "interrupts"); ok {
		if ib, ok := comp[map[string]json.RawMessage](b, "interrupts"); ok {
			type irq struct {
				Name  string `json:"name"`
				Total uint64 `json:"total"`
			}
			var xa, xb []irq
			json.Unmarshal(ia["irqs"], &xa)
			json.Unmarshal(ib["irqs"], &xb)
			prev := map[string]uint64{}
			for _, x := range xa {
				prev[x.Name] = x.Total
			}
			mx := 0.0
			for _, y := range xb {
				if p, ok := prev[y.Name]; ok && y.Total >= p {
					mx = math.Max(mx, float64(y.Total-p)/dt)
				}
			}
			r[iIRQ] = mx
		}
	}
	// OOM kills are visible as a vmstat counter even without the cgroup component
	if ma, ok := comp[MemState](a, "memory"); ok {
		if mb, ok := comp[MemState](b, "memory"); ok {
			r[iOOM] = float64(mb.Vmstat["oom_kill"] - ma.Vmstat["oom_kill"])
		}
	}
	if len(a.Sockets) > 0 && len(b.Sockets) > 0 {
		// identity = (netns, kernel address). Rows without a kernel address
		// (procfs fallback: no total_retrans either) cannot be followed across
		// keyframes and are left out, not merged under one zero key.
		type sid struct {
			ns uint32
			sk uint64
		}
		prev := map[sid]uint32{}
		for _, s := range a.Sockets {
			if s.Sk != 0 {
				prev[sid{s.NetNS, s.Sk}] = s.Retrans
			}
		}
		var n float64
		var by map[string]float64
		if t != nil {
			by = map[string]float64{}
		}
		for _, s := range b.Sockets {
			if s.Sk == 0 {
				continue
			}
			if p, ok := prev[sid{s.NetNS, s.Sk}]; ok && s.Retrans > p {
				n++
				if by != nil {
					by[fmt.Sprintf("remote %s:%d", s.Dst, s.DPort)]++
				}
			}
		}
		r[iSockRetr] = n
		if by != nil {
			t.set(iSockRetr, topOf(by, false, topN))
		}
	}
	// CPU by cgroup from the process table when the cgroup backend has no
	// usage counter (the BPF cgroup iterator reads no CPU usage: it would
	// need an rstat flush). Each process's CPU delta between the two
	// keyframes is charged to its leaf cgroup. Found after experiment N:
	// noisy_neighbor named the processes but never the cgroup.
	if t != nil && t[iCgCPUCores] == nil && len(a.Processes) > 0 && len(b.Processes) > 0 {
		if cg, ok := comp[[]CgroupStat](b, "cgroup"); ok {
			path := make(map[uint64]string, len(cg))
			for _, c := range cg {
				if c.ID != 0 {
					path[c.ID] = c.Path
				}
			}
			prev := make(map[procKey]uint64, len(a.Processes))
			for _, p := range a.Processes {
				prev[p.key()] = p.CPUNs
			}
			by := map[string]float64{}
			for _, p := range b.Processes {
				c0, ok := prev[p.key()]
				if !ok || p.CPUNs <= c0 {
					continue
				}
				if pth, ok := path[p.CgroupID]; ok {
					by[pth] += float64(p.CPUNs-c0) / (dt * 1e9)
				}
			}
			t.set(iCgCPUCores, topOf(by, false, topN))
		}
	}
	return r
}

var kmsgCause = regexp.MustCompile(`(?i)out of memory|oom-kill|killed process|hung_task|blocked for more than|soft lockup|hard lockup|rcu.*stall|i/o error|blk_update_request|ext4-fs error|xfs.*error|remounting filesystem read-only|journal (aborted|has aborted)|nfs.*not responding|link is down|nf_conntrack: table full|possible syn flooding|too many open files|cgroup out of memory|fork rejected by pids controller`)

func kmsgCount(kfs []*Keyframe) (n float64, lines []string) {
	for _, k := range kfs {
		if s, ok := comp[KmsgState](k, "kmsg"); ok {
			for _, r := range s.Records {
				if r.Prio <= 3 || kmsgCause.MatchString(r.Message) {
					n++
					if len(lines) < 5 {
						lines = append(lines, r.Message)
					}
				}
			}
		}
	}
	return
}

// Compare computes every indicator at `at` (the trigger keyframe and the one
// before it) against the baseline (median over the keyframe pairs that end
// before baseEnd). Counter-style indicators (windowCounters) take the sum
// over the whole fault window (last baseline keyframe .. at); their baseline,
// a median count per keyframe pair, is scaled to the window's length so a
// steady background rate does not fire just because the window is long.
func Compare(kfs []*Keyframe, baseEnd uint64, at *Keyframe) []Indicator {
	result, _ := CompareSource(Frames(kfs), baseEnd, at)
	return result
}

// CompareSource retains scalar baseline series and a few anchor tables, rather
// than a full table for every sample. It uses the same windows and thresholds
// as Compare; sources must replay immutable frames in timestamp order.
func CompareSource(source FrameSource, baseEnd uint64, at *Keyframe) ([]Indicator, error) {
	if at == nil {
		return nil, nil
	}
	var first, lastBase, previousBase, previous, prevAt *Keyframe
	baseCount, afterCount := 0, 0
	baseVals := map[string][]float64{}
	series := map[string][]float64{}
	var pairNs []float64
	was := map[procKey]uint64{}
	var kn, kb float64
	var klines []string
	stop := errors.New("past comparison instant")
	err := source(func(k *Keyframe) error {
		if k.Ts() > at.Ts() {
			return stop
		}
		// Defer this test by one row: the original comparison excludes the
		// final row when choosing a preceding rate window.
		if previous != nil && at.Ts()-previous.Ts() >= MinRateWindow {
			prevAt = previous
		}
		previous = k
		if k.Ts() <= baseEnd {
			baseCount++
			if first == nil {
				first = k
			}
			for n, v := range gauges(k, nil) {
				baseVals[n] = append(baseVals[n], v)
			}
			if previousBase != nil {
				for n, v := range rates(previousBase, k, nil) {
					baseVals[n] = append(baseVals[n], v)
				}
				pairNs = append(pairNs, float64(k.Ts())-float64(previousBase.Ts()))
				count, _ := kmsgCount([]*Keyframe{k})
				kb += count
			}
			for _, p := range k.Processes {
				if _, ok := was[p.key()]; !ok {
					was[p.key()] = p.RSSBytes
				}
			}
			previousBase, lastBase = k, k
		} else {
			if afterCount == 0 && lastBase != nil {
				for n, v := range gauges(lastBase, nil) {
					series[n] = append(series[n], v)
				}
			}
			afterCount++
			for n, v := range gauges(k, nil) {
				series[n] = append(series[n], v)
			}
			count, lines := kmsgCount([]*Keyframe{k})
			kn += count
			if remaining := 5 - len(klines); remaining > 0 {
				if len(lines) > remaining {
					lines = lines[:remaining]
				}
				klines = append(klines, lines...)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, stop) {
		return nil, err
	}
	if baseCount < 2 || afterCount == 0 {
		return nil, nil
	}
	if prevAt == nil {
		prevAt = first
	}
	top := tops{}
	cur := gauges(at, top)
	for k, v := range rates(prevAt, at, top) {
		cur[k] = v
	}
	// cumulative counters since the fault window started
	sinceTop := tops{}
	since := rates(lastBase, at, sinceTop)
	for _, k := range windowCounters {
		if v, ok := since[k]; ok {
			cur[k] = v
			if c, ok := sinceTop[k]; ok {
				top[k] = c
			}
		}
	}
	if c, ok := top[iCgCPUCores]; ok {
		top[iCPUUtil] = c
	}
	// window counters: baseline count per pair -> expected count over the window
	if p := median(pairNs); p > 0 {
		scale := (float64(at.Ts()) - float64(lastBase.Ts())) / p
		for _, k := range windowCounters {
			if v, ok := baseVals[k]; ok {
				baseVals[k] = []float64{median(v) * scale}
			}
		}
	}
	// resident memory growth per process since the baseline started (leaks)
	if len(first.Processes) > 0 && len(at.Processes) > 0 {
		// growth from the first keyframe each process appears in: a process
		// started after the baseline began (a rollout) is not all growth,
		// and one seen only at the trigger has no growth to measure
		grow := map[string]float64{}
		for _, p := range at.Processes {
			w, ok := was[p.key()]
			if !ok {
				continue
			}
			g := float64(p.RSSBytes) - float64(w)
			if g > 0 {
				grow[fmt.Sprintf("%s (pid %d)", p.Comm, p.HostKey())] = g / (1 << 20)
			}
		}
		gt := topOf(grow, false, topN)
		top.set(iMemAvail, gt)
		top.set(iRSSGrowth, gt)
		if len(gt) > 0 {
			cur[iRSSGrowth] = gt[0].Value
		} else {
			cur[iRSSGrowth] = 0
		}
		baseVals[iRSSGrowth] = []float64{0}
	}
	if sb, ok := cur["_slab"]; ok && len(baseVals["_slab"]) > 0 {
		cur[iSlabMem] = sb - median(baseVals["_slab"])
		baseVals[iSlabMem] = []float64{0}
	}
	slabDetail := ""
	if sa, ok := comp[[]SlabCache](first, "slab"); ok {
		if sb, ok := comp[[]SlabCache](at, "slab"); ok {
			prev := map[string]uint64{}
			for _, c := range sa {
				prev[c.Name] = c.Bytes
			}
			mx := 0.0
			for _, c := range sb {
				if g := (float64(c.Bytes) - float64(prev[c.Name])) / (1 << 20); g > mx {
					mx, slabDetail = g, c.Name
				}
			}
			cur[iSlab] = mx
			baseVals[iSlab] = []float64{0}
		}
	}
	// trend of gauges across the fault window (last baseline keyframe .. at)
	trend := map[string]string{}
	{
		for n, v := range series {
			sp, ok := specs[n]
			if !ok || len(v) < 3 {
				continue
			}
			up := 0
			for i := 1; i < len(v); i++ {
				if v[i] >= v[i-1] {
					up++
				}
			}
			switch {
			case v[len(v)-1]-v[0] >= math.Max(sp.add, 1) && float64(up) >= 0.7*float64(len(v)-1):
				trend[n] = "rising"
			case v[0]-v[len(v)-1] >= math.Max(sp.add, 1):
				trend[n] = "falling"
			default:
				trend[n] = "flat"
			}
		}
	}
	cur[iKmsgErr] = kn
	baseVals[iKmsgErr] = []float64{kb}
	// tie kernel log lines to filesystems: "dev dm-0", "(dm-0)", "device dm-0"
	if dm := top[iFSDevMap]; len(dm) > 0 && len(klines) > 0 {
		hits := map[string]float64{}
		for _, l := range klines {
			for _, d := range dm {
				dev, mnt, _ := strings.Cut(d.Name, "=")
				if kmsgNamesDev(l, dev) {
					hits[fmt.Sprintf("%s on %s", dev, mnt)]++
				}
			}
		}
		top[iKmsgErr] = topOf(hits, false, topN)
	}

	untracked := 0
	for _, s := range at.Sockets {
		if s.Sk == 0 {
			untracked++
		}
	}
	var out []Indicator
	for key, v := range cur {
		sp, ok := specs[key]
		if !ok {
			continue
		}
		b := median(baseVals[key])
		ind := Indicator{Component: sp.comp, Name: sp.name, Unit: sp.unit, Value: round3(v), Baseline: round3(b)}
		ind.Fired = v >= math.Max(sp.min, b*sp.factor+sp.add)
		if key == iKmsgErr && len(klines) > 0 {
			ind.Detail = strings.Join(klines, " | ")
		}
		if key == iSlab {
			ind.Detail = slabDetail
		}
		if (key == iSockRetr || key == iListenFul) && untracked > 0 {
			ind.Detail = fmt.Sprintf("%d of %d sockets were read without kernel identity (procfs fallback, e.g. pod netns without CAP_SYS_ADMIN): retransmit counters and listen backlogs are unknown for them, so this value is a lower bound", untracked, len(at.Sockets))
		}
		ind.Top = top[key]
		ind.Trend = trend[key]
		out = append(out, ind)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Fired != out[j].Fired {
			return out[i].Fired
		}
		if out[i].Component != out[j].Component {
			return out[i].Component < out[j].Component
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// windowCounters: event counts summed over the fault window by Compare.
var windowCounters = []string{iOOM, iCgOOM, iCgMemMax, iListenOvf, iSoftnetDrp, iUDPErr}

// procKey identifies a process within one node across keyframes.
type procKey struct {
	pid   uint32
	start uint64
}

func (p *Process) key() procKey { return procKey{p.HostKey(), p.StartNs} }

// MinRateWindow: shortest keyframe pair used for rates at the trigger.
const MinRateWindow = 1900 * 1e6

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[len(s)/2]
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

func humanBytes(b uint64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	default:
		return fmt.Sprintf("%d KiB", b>>10)
	}
}

// String is a compact one-liner for logs and experiment output.
func (i Indicator) String() string {
	f := " "
	if i.Fired {
		f = "!"
	}
	return fmt.Sprintf("%s %s.%s = %.3g %s (baseline %.3g)", f, i.Component, i.Name, i.Value, i.Unit, i.Baseline)
}

// kmsgNamesDev: does a kernel log line name block device dev as a whole word
// ("dev dm-0,", "(dm-0)", "device dm-0", "on dm-0")?
func kmsgNamesDev(line, dev string) bool {
	for i := strings.Index(line, dev); i >= 0; {
		end := i + len(dev)
		before := i == 0 || !isDevChar(line[i-1])
		after := end == len(line) || !isDevChar(line[end])
		if before && after {
			return true
		}
		j := strings.Index(line[end:], dev)
		if j < 0 {
			break
		}
		i = end + j
	}
	return false
}

func isDevChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// cdelta: counter increase b-a, 0 when the counter went backwards (reset,
// namespace recreated) instead of wrapping around.
// throttledStall picks the most throttled cgroup (the deepest one on ties: a
// container scope throttles its pod slice too) and returns the largest
// cpu.pressure within its own subtree. The root never qualifies.
func throttledStall(throttle, cpuPress map[string]float64) (string, float64, bool) {
	best, bestV := "", 0.0
	for p, v := range throttle {
		if p == "/" || p == "" || v <= 0 {
			continue
		}
		if v > bestV || (v == bestV && (len(p) > len(best) || (len(p) == len(best) && p < best))) {
			best, bestV = p, v
		}
	}
	if best == "" {
		return "", 0, false
	}
	prefix := strings.TrimSuffix(best, "/") + "/"
	stall := 0.0
	for p, v := range cpuPress {
		if p == best || strings.HasPrefix(p, prefix) {
			stall = math.Max(stall, v)
		}
	}
	return best, stall, true
}

// cgroupRecreated reports whether y is a different incarnation of the cgroup
// at x's path: a changed kernfs id, or any cumulative counter going backwards
// (the cgroupfs fallback may not know the id).
func cgroupRecreated(x, y CgroupStat) bool {
	if x.ID != 0 && y.ID != 0 && x.ID != y.ID {
		return true
	}
	return y.CPUUsageUs < x.CPUUsageUs || y.NrPeriods < x.NrPeriods || y.NrThrottled < x.NrThrottled ||
		y.OOMKill < x.OOMKill || y.MemMaxEvents < x.MemMaxEvents || y.MemHighEvents < x.MemHighEvents ||
		y.CPUPressureUs < x.CPUPressureUs || y.MemPressureUs < x.MemPressureUs || y.IOPressureUs < x.IOPressureUs
}

// minThrottlePeriods: fewest CFS periods (100 ms by default) between two
// keyframes for a throttled share to count.
const minThrottlePeriods = 5

// ud: delta of a cumulative counter, 0 if it went backwards (reset, wrap)
func ud(a, b uint64) float64 {
	if b < a {
		return 0
	}
	return float64(b - a)
}

// listenDrops: SYNs/ACKs dropped at a listener between two TcpExt reads.
// The kernel counts every accept-queue overflow in BOTH ListenOverflows and
// ListenDrops (tcp_listendrop() runs on the overflow path too), so their sum
// counts each overflow twice. ListenDrops alone is the superset; the max only
// covers a kernel that does not report it.
func listenDrops(a, b map[string]uint64) float64 {
	return max(cdelta(a, b, "ListenDrops"), cdelta(a, b, "ListenOverflows"))
}

func cdelta(a, b map[string]uint64, k string) float64 {
	if b[k] < a[k] {
		return 0
	}
	return float64(b[k] - a[k])
}
