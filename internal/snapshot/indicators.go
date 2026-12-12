package snapshot

import (
	"encoding/json"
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

	iThrottle   = def("cgroup", "max_throttled_pct", "% of periods", 20, 2, 10)
	iCgOOM      = def("cgroup", "oom_kill", "kills", 1, 1, 1)
	iCgMemMax   = def("cgroup", "memory_max_events", "events", 1, 1, 1)
	iCgPids     = def("cgroup", "max_pids_pct", "% of pids.max", 90, 1.2, 10)
	iCgMemPress = def("cgroup", "max_memory_pressure_pct", "% stalled", 10, 3, 5)
	iCgIOPress  = def("cgroup", "max_io_pressure_pct", "% stalled", 20, 3, 10)
	iCgCPUPress = def("cgroup", "max_cpu_pressure_pct", "% stalled", 30, 2, 10)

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
func gauges(k *Keyframe) map[string]float64 {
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
		for _, c := range cs {
			if c.PidsMax > 0 && c.PidsMax < 1<<22 {
				mx = math.Max(mx, 100*float64(c.PidsCurrent)/float64(c.PidsMax))
			}
		}
		g[iCgPids] = mx
	}
	if l, ok := comp[map[string]any](k, "limits"); ok {
		fh, _ := l["file_handles"].(float64)
		fm, _ := l["file_max"].(float64)
		if fm > 0 {
			g[iFiles] = 100 * fh / fm
		}
	}
	if len(k.Processes) > 0 {
		var d, z float64
		for _, p := range k.Processes {
			d += float64(p.DThreads)
			if p.State == "Z" {
				z++
			}
		}
		g[iDThreads], g[iZombies], g[iProcs] = d, z, float64(len(k.Processes))
	}
	if len(k.Sockets) > 0 {
		var cw, sr, full float64
		for _, s := range k.Sockets {
			switch s.State {
			case 8: // CLOSE_WAIT
				cw++
			case 3, 12: // SYN_RECV, NEW_SYN_RECV
				sr++
			case 10: // LISTEN: accept queue (recv_q) at its limit (send_q = backlog)
				if s.SendQ > 0 && s.RecvQ >= s.SendQ {
					full++
				}
			}
		}
		g[iCloseWait], g[iSynRecv], g[iListenFul] = cw, sr, full
	}
	return g
}

// rates: values that need two keyframes a (earlier) and b.
func rates(a, b *Keyframe) map[string]float64 {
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
				tot := func(c CPUStat) float64 {
					return float64(c.User + c.Nice + c.System + c.Idle + c.IOWait + c.IRQ + c.SoftIRQ + c.Steal)
				}
				t := tot(y) - tot(x)
				idle := float64(y.Idle-x.Idle) + float64(y.IOWait-x.IOWait)
				busy += t - idle
				total += t
				iow += float64(y.IOWait - x.IOWait)
				wait += float64(y.WaitNs - x.WaitNs)
			}
			if total > 0 {
				r[iCPUUtil] = 100 * busy / total
				r[iIOWait] = 100 * iow / total
			}
			r[iRunWait] = wait / 1e6 / dt / float64(len(sb.PerCPU))
			r[iForks] = float64(sb.Forks-sa.Forks) / dt
			r[iCtx] = float64(sb.Ctxt-sa.Ctxt) / dt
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
			for _, y := range db {
				x, ok := prev[y.Name]
				if !ok {
					continue
				}
				u := float64(y.IOMs-x.IOMs) / (dt * 1000) * 100
				if u > util {
					util = u
					q = float64(y.WeightedMs-x.WeightedMs) / (dt * 1000)
					ios := float64(y.Reads + y.Writes - x.Reads - x.Writes)
					if ios > 0 {
						await = float64(y.ReadMs+y.WriteMs-x.ReadMs-x.WriteMs) / ios
					} else {
						await = 0
					}
				}
			}
			r[iDiskUtil], r[iDiskQueue], r[iDiskAwait] = math.Min(util, 100), q, await
		}
	}
	if na, ok := comp[NetState](a, "netstat"); ok {
		if nb, ok := comp[NetState](b, "netstat"); ok {
			r[iRetrans] = float64(nb.TCP["RetransSegs"]-na.TCP["RetransSegs"]) / dt
			r[iTimeouts] = float64(nb.TCPExt["TCPTimeouts"]-na.TCPExt["TCPTimeouts"]) / dt
			r[iListenOvf] = float64(nb.TCPExt["ListenOverflows"]-na.TCPExt["ListenOverflows"]) + float64(nb.TCPExt["ListenDrops"]-na.TCPExt["ListenDrops"])
			r[iUDPErr] = float64(nb.UDP["RcvbufErrors"] - na.UDP["RcvbufErrors"])
			var drop float64
			for i := range nb.Softnet {
				if i < len(na.Softnet) {
					drop += float64(nb.Softnet[i][1] - na.Softnet[i][1])
				}
			}
			r[iSoftnetDrp] = drop
		}
	}
	if ca, ok := comp[[]CgroupStat](a, "cgroup"); ok {
		if cb, ok := comp[[]CgroupStat](b, "cgroup"); ok {
			prev := map[string]CgroupStat{}
			for _, c := range ca {
				prev[c.Path] = c
			}
			var thr, oom, mmax, mp, ip, cp float64
			for _, y := range cb {
				x, ok := prev[y.Path]
				if !ok {
					continue
				}
				if p := float64(y.NrPeriods - x.NrPeriods); p > 0 {
					if v := 100 * float64(y.NrThrottled-x.NrThrottled) / p; v > thr {
						thr = v
					}
				}
				if y.Path != "/" { // root's oom counters double-count children
					oom += float64(y.OOMKill - x.OOMKill)
					mmax += float64(y.MemMaxEvents - x.MemMaxEvents)
				}
				if v := float64(y.MemPressureUs-x.MemPressureUs) / (dt * 1e6) * 100; v > mp {
					mp = v
				}
				ip = math.Max(ip, float64(y.IOPressureUs-x.IOPressureUs)/(dt*1e6)*100)
				cp = math.Max(cp, float64(y.CPUPressureUs-x.CPUPressureUs)/(dt*1e6)*100)
			}
			r[iThrottle], r[iCgOOM], r[iCgMemMax] = thr, oom, mmax
			r[iCgMemPress], r[iCgIOPress], r[iCgCPUPress] = mp, ip, cp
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
		prev := map[uint64]uint32{}
		for _, s := range a.Sockets {
			prev[s.Sk] = s.Retrans
		}
		var n float64
		for _, s := range b.Sockets {
			if p, ok := prev[s.Sk]; ok && s.Retrans > p {
				n++
			}
		}
		r[iSockRetr] = n
	}
	return r
}

var kmsgCause = regexp.MustCompile(`(?i)out of memory|oom-kill|killed process|hung_task|blocked for more than|soft lockup|hard lockup|rcu.*stall|i/o error|blk_update_request|ext4-fs error|xfs.*error|nfs.*not responding|link is down|nf_conntrack: table full|possible syn flooding|too many open files|cgroup out of memory`)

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
// before baseEnd). Counter-style indicators (oom, overflows, kmsg) compare
// the sum since baseEnd with zero-baseline expectations.
func Compare(kfs []*Keyframe, baseEnd uint64, at *Keyframe) []Indicator {
	if at == nil || len(kfs) < 2 {
		return nil
	}
	var base, after []*Keyframe
	for _, k := range kfs {
		if k.Ts() <= baseEnd {
			base = append(base, k)
		} else if k.Ts() <= at.Ts() {
			after = append(after, k)
		}
	}
	if len(base) < 2 || len(after) == 0 {
		return nil
	}
	// value at trigger: rate over the newest pair ending at `at` that spans at
	// least MinRateWindow. The trigger keyframe can follow a periodic one by
	// ~100 ms; kernel counters aggregated periodically (PSI totals: every 2 s)
	// would turn into impossible rates (>100 %) over such a short pair.
	all := append(append([]*Keyframe(nil), base...), after...)
	prevAt := base[0]
	for i := len(all) - 2; i >= 0; i-- {
		if at.Ts()-all[i].Ts() >= MinRateWindow {
			prevAt = all[i]
			break
		}
	}
	cur := gauges(at)
	for k, v := range rates(prevAt, at) {
		cur[k] = v
	}
	// cumulative counters since the fault window started
	since := rates(base[len(base)-1], at)
	for _, k := range []string{iOOM, iCgOOM, iCgMemMax, iListenOvf, iSoftnetDrp, iUDPErr} {
		if v, ok := since[k]; ok {
			cur[k] = v
		}
	}
	baseVals := map[string][]float64{}
	for i, k := range base {
		for n, v := range gauges(k) {
			baseVals[n] = append(baseVals[n], v)
		}
		if i > 0 {
			for n, v := range rates(base[i-1], k) {
				baseVals[n] = append(baseVals[n], v)
			}
		}
	}
	if sb, ok := cur["_slab"]; ok && len(baseVals["_slab"]) > 0 {
		cur[iSlabMem] = sb - median(baseVals["_slab"])
		baseVals[iSlabMem] = []float64{0}
	}
	slabDetail := ""
	if sa, ok := comp[[]SlabCache](base[0], "slab"); ok {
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
	kn, klines := kmsgCount(after)
	kb, _ := kmsgCount(base[1:])
	cur[iKmsgErr] = kn
	baseVals[iKmsgErr] = []float64{kb}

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
	return out
}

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

// String is a compact one-liner for logs and experiment output.
func (i Indicator) String() string {
	f := " "
	if i.Fired {
		f = "!"
	}
	return fmt.Sprintf("%s %s.%s = %.3g %s (baseline %.3g)", f, i.Component, i.Name, i.Value, i.Unit, i.Baseline)
}
