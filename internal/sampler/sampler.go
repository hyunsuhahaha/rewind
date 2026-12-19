// Package sampler builds one compact per-second Sample from kernel
// histograms/counters and procfs. Samples are the always-on, low-cost
// baseline evidence: even events that were filtered out in Normal Mode are
// represented in the per-second histograms, so a bundle can show what
// "normal" looked like before the trigger.
package sampler

import (
	"math"
	"sync"

	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/sysinfo"
)

type HistSummary struct {
	Count uint64 `json:"count"`
	// Percentiles are bucket UPPER BOUNDS of a log2(us) histogram, i.e.
	// "p99 <= X us". They are not exact values.
	P50Us   float64  `json:"p50_le_us"`
	P90Us   float64  `json:"p90_le_us"`
	P99Us   float64  `json:"p99_le_us"`
	MaxUs   float64  `json:"max_le_us"`
	MeanUs  float64  `json:"mean_us"`
	Buckets []uint64 `json:"buckets,omitempty"`
}

type SourceDelta struct {
	Seen       uint64 `json:"seen"`
	Filtered   uint64 `json:"filtered"`
	SampledOut uint64 `json:"sampled_out"`
	Emitted    uint64 `json:"emitted"`
	Lost       uint64 `json:"lost"`
	// cumulative kernel counters at this sample (since the programs were
	// loaded): emitted_total <= seen_total holds exactly in every sample
	// (kbpf.ReadStats read order); the interval deltas above can be off by
	// a few events between the two lookups
	SeenTotal    uint64 `json:"seen_total,omitempty"`
	EmittedTotal uint64 `json:"emitted_total,omitempty"`
}

type Sample struct {
	TsMonoNs    uint64  `json:"ts_mono_ns"`
	TsWall      string  `json:"ts_wall"`
	IntervalSec float64 `json:"interval_s"`
	Mode        string  `json:"mode"`

	CPUUtil   float64 `json:"cpu_util"` // fraction of all CPUs busy (0..1)
	CPUSteal  float64 `json:"cpu_steal"`
	// RunnablePerCPU: instantaneous runnable tasks (excluding the sampler) per CPU.
	// >1 means tasks are queueing for CPUs. A point sample, so debounced by rules.
	RunnablePerCPU float64 `json:"runnable_per_cpu"`
	// Busiest whole disk (by average queue depth) over the interval, from /proc/diskstats.
	// Queue depth catches saturation that I/O PSI misses: async I/O (libaio/io_uring)
	// submitters do not sleep in io_schedule, so they never register as I/O stalls.
	DiskQueue  float64 `json:"disk_queue_depth"`
	DiskUtil   float64 `json:"disk_util"`
	DiskIOPS   float64 `json:"disk_iops"`
	DiskDevice string  `json:"disk_device,omitempty"`
	CPUSome   float64 `json:"psi_cpu_some_pct"` // % of interval with >=1 task stalled on CPU
	IOSome    float64 `json:"psi_io_some_pct"`
	IOFull    float64 `json:"psi_io_full_pct"`
	MemSome   float64 `json:"psi_mem_some_pct"`
	CPUAvg10  float64 `json:"psi_cpu_some_avg10"`
	IOAvg10   float64 `json:"psi_io_some_avg10"`

	Sched HistSummary `json:"sched_delay"`
	Block HistSummary `json:"block_latency"`

	TCPRetxEvents  uint64  `json:"tcp_retransmit_events"`
	TCPStateEvents uint64  `json:"tcp_state_events"`
	TCPOutSegs     uint64  `json:"tcp_out_segs"`
	TCPRetransSegs uint64  `json:"tcp_retrans_segs"`
	RetransRatio   float64 `json:"tcp_retrans_ratio"`

	Sources map[string]SourceDelta `json:"kernel_sources"`
	TopCPU  []sysinfo.TopProc      `json:"top_cpu,omitempty"`
	TopComm []sysinfo.CommShare    `json:"top_comm,omitempty"`

	// Invalid lists the procfs sources (Sig*) whose values in this sample
	// are not measurements: the read failed this tick, or there is no
	// successful earlier read to take a delta from. Their fields are 0 and
	// trigger rules treat the window as invalid, not as a reading.
	Invalid []string `json:"invalid_signals,omitempty"`
}

// procfs sources that can be marked invalid in a Sample.
const (
	SigPSICPU  = "psi_cpu"
	SigPSIIO   = "psi_io"
	SigPSIMem  = "psi_memory"
	SigCPUStat = "cpu_stat"
	SigTCPSNMP = "tcp_snmp"
)

// Valid returns 1 if source sig was measured in this sample, else 0 (an
// evidence count, as used by the trigger rules).
func (s Sample) Valid(sig string) uint64 {
	for _, x := range s.Invalid {
		if x == sig {
			return 0
		}
	}
	return 1
}

// Readers of cumulative procfs counters (replaced in tests).
var (
	readPSI      = sysinfo.ReadPSI
	readTCP      = sysinfo.ReadTCPCounters
	readCPUTimes = sysinfo.ReadCPUTimes
)

type KernelReader interface {
	ReadStats() (kbpf.Stats, error)
	ReadHists() (kbpf.Hists, error)
}

type Sampler struct {
	k      KernelReader
	ncpu   int
	clock  *event.ClockMap
	mu     sync.Mutex
	ring   []Sample
	max    int

	prevMono   uint64
	prevStats  kbpf.Stats
	prevHists  kbpf.Hists
	prevCPU    sysinfo.CPUTimes
	prevDisk   map[string]sysinfo.DiskStat
	prevPSI    [3]sysinfo.PSI
	prevPSIAt  [3]uint64 // time of the last successful read (0 = none yet)
	prevTCP    sysinfo.TCPCounters
	prevTCPOK  bool
	prevCPUOK  bool
	prevNSTCP  map[uint32]sysinfo.TCPCounters
	prevProcs  []sysinfo.ProcCPU
	prevProcAt uint64
	curProcs   []sysinfo.ProcCPU
	ticks      int
	init       bool

	// Last full kernel stats (cumulative) for metrics export.
	LastStats kbpf.Stats
	// procfs read failures per source (guarded by mu): a failed read keeps
	// the previous cumulative value and marks the signal invalid for the tick
	readErrors map[string]uint64

	// ProcSource supplies the per-process CPU table on scan ticks. Default:
	// a /proc walk. The recorder replaces it with the latest state keyframe
	// so processes are read once per tick, by the cheaper method.
	ProcSource func(buf []sysinfo.ProcCPU) []sysinfo.ProcCPU
	// NetNSProcs: netns inode -> /proc/<pid> of a process in it, for every
	// network namespace other than the agent's (nil: own netns only)
	NetNSProcs func() map[uint32]string
}

func New(k KernelReader, ncpu, keep int, clock *event.ClockMap) *Sampler {
	return &Sampler{k: k, ncpu: ncpu, max: keep, clock: clock, ProcSource: sysinfo.ScanProcs}
}

var psiRes = [3]string{"cpu", "io", "memory"}
var psiSig = [3]string{SigPSICPU, SigPSIIO, SigPSIMem}

func (s *Sampler) readError(sig string) {
	s.mu.Lock()
	if s.readErrors == nil {
		s.readErrors = map[string]uint64{}
	}
	s.readErrors[sig]++
	s.mu.Unlock()
}

// ReadErrors returns the cumulative procfs read failures per source.
func (s *Sampler) ReadErrors() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(s.readErrors))
	for k, v := range s.readErrors {
		out[k] = v
	}
	return out
}

func pct(deltaUs uint64, sec float64) float64 {
	if sec <= 0 {
		return 0
	}
	v := float64(deltaUs) / 1e6 / sec * 100
	return math.Min(100, round2(v))
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// Summarize turns a per-interval log2(us) histogram into a summary.
func Summarize(b [kbpf.HistSlots]uint64, sumNs uint64, keepBuckets bool) HistSummary {
	var h HistSummary
	for _, v := range b {
		h.Count += v
	}
	if h.Count == 0 {
		return h
	}
	upper := func(slot int) float64 {
		if slot == 0 {
			return 1
		}
		return math.Pow(2, float64(slot))
	}
	q := func(p float64) float64 {
		target := uint64(math.Ceil(p * float64(h.Count)))
		var acc uint64
		for i, v := range b {
			acc += v
			if acc >= target {
				return upper(i)
			}
		}
		return upper(len(b) - 1)
	}
	h.P50Us, h.P90Us, h.P99Us = q(0.50), q(0.90), q(0.99)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] > 0 {
			h.MaxUs = upper(i)
			break
		}
	}
	h.MeanUs = round2(float64(sumNs) / float64(h.Count) / 1000)
	if keepBuckets {
		h.Buckets = append([]uint64(nil), b[:]...)
	}
	return h
}

// Tick takes one sample. scanProcs controls the (more expensive) process scan.
func (s *Sampler) Tick(mode string, scanProcs bool) (Sample, bool) {
	now := event.MonoNow()
	st, err1 := s.k.ReadStats()
	hs, err2 := s.k.ReadHists()
	if err1 != nil || err2 != nil {
		return Sample{}, false
	}
	s.LastStats = st
	// A failed read keeps the previous cumulative value: a zero would wrap
	// the uint64 delta (PSI read as 100% for this tick and the next).
	cpu, err := readCPUTimes()
	cpuOK := err == nil
	if !cpuOK {
		s.readError(SigCPUStat)
		cpu = s.prevCPU
	}
	var psi [3]sysinfo.PSI
	var psiOK [3]bool
	for i, r := range psiRes {
		p, err := readPSI(r)
		if err != nil {
			s.readError(psiSig[i])
			psi[i] = s.prevPSI[i]
			continue
		}
		psi[i], psiOK[i] = p, true
	}
	tcp, err := readTCP()
	tcpOK := err == nil
	if !tcpOK {
		s.readError(SigTCPSNMP)
		tcp = s.prevTCP
	}
	// other network namespaces (pods): /proc/net/snmp shows only the
	// agent's own, so the retransmit ratio was blind to pod traffic
	var nsTCP map[uint32]sysinfo.TCPCounters
	if s.NetNSProcs != nil {
		procs := s.NetNSProcs()
		nsTCP = make(map[uint32]sysinfo.TCPCounters, len(procs))
		for ino, p := range procs {
			if c, err := sysinfo.ReadTCPCountersAt(p); err == nil {
				nsTCP[ino] = c
			}
		}
	}
	disks, _ := sysinfo.ReadDiskStats()
	if scanProcs {
		s.curProcs = s.ProcSource(s.curProcs)
	}

	defer func() {
		s.prevMono, s.prevStats, s.prevHists, s.prevCPU, s.prevPSI, s.prevTCP = now, st, hs, cpu, psi, tcp
		s.prevCPUOK = s.prevCPUOK || cpuOK
		s.prevTCPOK = s.prevTCPOK || tcpOK
		for i := range psiOK {
			if psiOK[i] {
				s.prevPSIAt[i] = now
			}
		}
		s.prevNSTCP = nsTCP
		s.prevDisk = make(map[string]sysinfo.DiskStat, len(disks))
		for _, d := range disks {
			s.prevDisk[d.Name] = d
		}
		if scanProcs {
			s.prevProcs, s.curProcs = s.curProcs, s.prevProcs
			s.prevProcAt = now
		}
		s.init = true
	}()
	if !s.init {
		return Sample{}, false
	}
	sec := float64(now-s.prevMono) / 1e9
	smp := Sample{TsMonoNs: now, IntervalSec: round2(sec), Mode: mode, Sources: map[string]SourceDelta{}}
	if s.clock != nil {
		cp := event.Observe()
		s.clock.Add(cp)
		smp.TsWall = cp.Wall.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	}
	// counters only: a backwards step (iowait may decrease, proc(5)) reads as 0, not a uint64 wrap
	if cpuOK && s.prevCPUOK && cpu.Total > s.prevCPU.Total {
		dt := float64(cpu.Total - s.prevCPU.Total)
		smp.CPUUtil = round2(min(cdelta(s.prevCPU.Busy, cpu.Busy)/dt, 1))
		smp.CPUSteal = round2(min(cdelta(s.prevCPU.Steal, cpu.Steal)/dt, 1))
	}
	for _, d := range disks {
		p, ok := s.prevDisk[d.Name]
		if !ok || d.QueueTimeMs < p.QueueTimeMs || d.IOTicksMs < p.IOTicksMs {
			continue
		}
		q := float64(d.QueueTimeMs-p.QueueTimeMs) / (sec * 1000)
		if q > smp.DiskQueue || smp.DiskDevice == "" {
			smp.DiskQueue, smp.DiskDevice = round2(q), d.Name
			smp.DiskUtil = round2(min(1, float64(d.IOTicksMs-p.IOTicksMs)/(sec*1000)))
			smp.DiskIOPS = round2(float64(d.IOs-p.IOs) / sec)
		}
	}
	if !cpuOK {
		smp.Invalid = append(smp.Invalid, SigCPUStat)
	} else if cpu.ProcsRunning > 0 {
		smp.RunnablePerCPU = round2(float64(cpu.ProcsRunning-1) / float64(max(1, s.ncpu)))
	}
	// PSI: each resource over the time since its own last successful read
	// (a delta spanning a failed tick must not be divided by one interval)
	var psiPct [3][2]float64
	for i := range psi {
		p, at := s.prevPSI[i], s.prevPSIAt[i]
		if !psiOK[i] || at == 0 || psi[i].SomeTotalUs < p.SomeTotalUs || psi[i].FullTotalUs < p.FullTotalUs {
			smp.Invalid = append(smp.Invalid, psiSig[i])
			continue
		}
		el := float64(now-at) / 1e9
		psiPct[i] = [2]float64{pct(psi[i].SomeTotalUs-p.SomeTotalUs, el), pct(psi[i].FullTotalUs-p.FullTotalUs, el)}
	}
	smp.CPUSome, smp.IOSome, smp.IOFull, smp.MemSome = psiPct[0][0], psiPct[1][0], psiPct[1][1], psiPct[2][0]
	if psiOK[0] {
		smp.CPUAvg10 = psi[0].SomeAvg10
	}
	if psiOK[1] {
		smp.IOAvg10 = psi[1].SomeAvg10
	}

	var d [2][kbpf.HistSlots]uint64
	for k := 0; k < 2; k++ {
		for i := range d[k] {
			d[k][i] = hs[k][i] - s.prevHists[k][i]
		}
	}
	smp.Sched = Summarize(d[0], st[kbpf.StSchedDelaySum]-s.prevStats[kbpf.StSchedDelaySum], true)
	smp.Block = Summarize(d[1], st[kbpf.StBlockLatSum]-s.prevStats[kbpf.StBlockLatSum], true)

	for src := 0; src < kbpf.SrcMax; src++ {
		g := func(kind int) uint64 { return st.Get(src, kind) - s.prevStats.Get(src, kind) }
		smp.Sources[kbpf.SrcNames[src]] = SourceDelta{Seen: g(kbpf.StSeen), Filtered: g(kbpf.StFiltered),
			SampledOut: g(kbpf.StSampledOut), Emitted: g(kbpf.StEmitted), Lost: g(kbpf.StLost),
			SeenTotal: st.Get(src, kbpf.StSeen), EmittedTotal: st.Get(src, kbpf.StEmitted)}
	}
	smp.TCPRetxEvents = st.Get(kbpf.SrcTCPRetx, kbpf.StSeen) - s.prevStats.Get(kbpf.SrcTCPRetx, kbpf.StSeen)
	smp.TCPStateEvents = st.Get(kbpf.SrcTCPState, kbpf.StSeen) - s.prevStats.Get(kbpf.SrcTCPState, kbpf.StSeen)
	if tcpOK && s.prevTCPOK && tcp.OutSegs >= s.prevTCP.OutSegs && tcp.RetransSegs >= s.prevTCP.RetransSegs {
		smp.TCPOutSegs = tcp.OutSegs - s.prevTCP.OutSegs
		smp.TCPRetransSegs = tcp.RetransSegs - s.prevTCP.RetransSegs
	} else {
		smp.Invalid = append(smp.Invalid, SigTCPSNMP)
	}
	for ino, c := range nsTCP { // per-netns deltas: a pod that comes or goes adds nothing
		if p, ok := s.prevNSTCP[ino]; ok && c.OutSegs >= p.OutSegs && c.RetransSegs >= p.RetransSegs {
			smp.TCPOutSegs += c.OutSegs - p.OutSegs
			smp.TCPRetransSegs += c.RetransSegs - p.RetransSegs
		}
	}
	if smp.TCPOutSegs > 0 {
		smp.RetransRatio = math.Round(float64(smp.TCPRetransSegs)/float64(smp.TCPOutSegs)*1e4) / 1e4
	}
	if scanProcs && s.prevProcAt != 0 {
		el := float64(now-s.prevProcAt) / 1e9
		smp.TopCPU = sysinfo.TopCPU(s.prevProcs, s.curProcs, el, 8)
		smp.TopComm = sysinfo.TopComm(s.prevProcs, s.curProcs, el, 8)
	}

	s.mu.Lock()
	s.ring = append(s.ring, smp)
	if len(s.ring) > s.max {
		s.ring = append(s.ring[:0], s.ring[len(s.ring)-s.max:]...)
	}
	s.mu.Unlock()
	return smp, true
}

// Range returns samples with from <= ts <= to.
func (s *Sampler) Range(from, to uint64) []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Sample
	for _, x := range s.ring {
		if x.TsMonoNs >= from && x.TsMonoNs <= to {
			out = append(out, x)
		}
	}
	return out
}

func (s *Sampler) Last() (Sample, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ring) == 0 {
		return Sample{}, false
	}
	return s.ring[len(s.ring)-1], true
}

func cdelta(a, b uint64) float64 {
	if b < a {
		return 0
	}
	return float64(b - a)
}
