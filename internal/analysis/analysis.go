// Package analysis is the rule-based investigation engine (no LLM).
//
// Principles enforced in code:
//   - Inputs are ONLY the bundle files. Experiment ground truth is never read.
//   - Every statement is tagged "fact" (directly measured) or "inference".
//   - Candidates list supporting AND contradicting evidence.
//   - If no candidate is supported by measured evidence, the verdict is "unknown".
//   - Temporal correlation is reported as correlation, never as causation.
//   - Events are streamed and aggregated; memory does not scale with event count
//     beyond fixed-size reservoirs and bounded entity maps.
package analysis

import (
	"regexp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"rewind/internal/bundle"
	"rewind/internal/event"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
)

const EngineVersion = "rewind-rules/v2"

type Evidence struct {
	Kind string `json:"kind"` // fact | inference
	Text string `json:"text"`
	Ref  string `json:"ref,omitempty"`
}

type Entity struct {
	Kind   string         `json:"kind"`
	Key    string         `json:"key"`
	Label  string         `json:"label"`
	Values map[string]any `json:"values"`
}

type Candidate struct {
	ID            string     `json:"id"`
	Title         string     `json:"title"`
	Category      string     `json:"category"`
	Verdict       string     `json:"verdict"` // supported | weak | not_supported
	Score         float64    `json:"score"`
	Supporting    []Evidence `json:"supporting"`
	Contradicting []Evidence `json:"contradicting"`
	Entities      []Entity   `json:"entities"`
	NextSteps     []string   `json:"next_steps"`
}

type Coverage struct {
	PreSeconds          float64  `json:"pre_seconds"`
	PostSeconds         float64  `json:"post_seconds"`
	PreEvents           int      `json:"pre_events"`
	PostEvents          int      `json:"post_events"`
	BaselineSamples     int      `json:"baseline_samples"`
	IncidentSamples     int      `json:"incident_samples"`
	KernelLost          uint64   `json:"kernel_lost"`
	UserspaceDropped    uint64   `json:"userspace_dropped"`
	SampledOutOrFiltered uint64  `json:"sampled_out_or_filtered"`
	Notes               []string `json:"notes"`
}

type Result struct {
	IncidentID    string      `json:"incident_id"`
	EngineVersion string      `json:"engine_version"`
	GeneratedAt   time.Time   `json:"generated_at"`
	DataOrigin    string      `json:"data_origin"`
	Verdict       string      `json:"verdict"` // candidate_identified (top candidate supported) | unknown
	Summary       string      `json:"summary"`
	Candidates    []Candidate `json:"candidates"`
	Facts         []Evidence  `json:"facts"`
	Coverage      Coverage    `json:"coverage"`
	Limitations   []string    `json:"limitations"`
	AdditionalDiagnostics []string `json:"additional_diagnostics"`
	Details       Details     `json:"details"`
}

type Details struct {
	CPU     CPUDetails     `json:"cpu"`
	Disk    DiskDetails    `json:"disk"`
	Network NetDetails     `json:"network"`
	Signals []SignalSeries `json:"signals"`
}

type SignalSeries struct {
	Name     string  `json:"name"`
	Unit     string  `json:"unit"`
	Baseline float64 `json:"baseline_median"`
	Incident float64 `json:"incident_median"`
	Peak     float64 `json:"incident_peak"`
}

type TaskDelay struct {
	PID         uint32  `json:"pid"`
	TaskStartNs uint64  `json:"task_start_ns"`
	Comm        string  `json:"comm"`
	Events      int     `json:"events"`
	MaxDelayMs  float64 `json:"max_delay_ms"`
	MeanDelayMs float64 `json:"mean_delay_ms"`
	Preempt     int     `json:"preempt_events"`
}

type CPUDetails struct {
	DelayedTasks  []TaskDelay      `json:"delayed_tasks"`
	PerCPUEvents  map[uint32]int   `json:"per_cpu_recorded_events"`
	TopCPU        []ProcShare      `json:"top_cpu_processes"`
	TopComm       []CommShare      `json:"top_cpu_by_name"`
	NewConsumers  []CommShare      `json:"new_cpu_consumers"`
	SchedHistPre  []uint64         `json:"sched_hist_baseline"`
	SchedHistInc  []uint64         `json:"sched_hist_incident"`
}

type ProcShare struct {
	PID       int     `json:"pid"`
	Comm      string  `json:"comm"`
	MeanCores float64 `json:"mean_cores"`
	Windows   int     `json:"windows"`
	FirstSeen string  `json:"first_seen_wall,omitempty"`
}

type CommShare struct {
	Comm          string  `json:"comm"`
	MaxProcs      int     `json:"max_procs"`
	MeanCores     float64 `json:"mean_cores"`
	BaselineCores float64 `json:"baseline_mean_cores"`
	FirstSeen     string  `json:"first_seen_wall,omitempty"`
}

type DevStat struct {
	Dev       string  `json:"dev"`
	Events    int     `json:"events"`
	P50Ms     float64 `json:"p50_ms"`
	P99Ms     float64 `json:"p99_ms"`
	MaxMs     float64 `json:"max_ms"`
	Reads     int     `json:"reads"`
	Writes    int     `json:"writes"`
	ReadBytes uint64  `json:"read_bytes"`
	WriteBytes uint64 `json:"write_bytes"`
}

type Issuer struct {
	PID       uint32 `json:"pid"`
	Comm      string `json:"comm"`
	Source    string `json:"issuer_src"`
	Events    int    `json:"events"`
	Bytes     uint64 `json:"bytes"`
}

type DiskDetails struct {
	Devices    []DevStat `json:"devices"`
	Issuers    []Issuer  `json:"issuers"`
	BlockHistPre []uint64 `json:"block_hist_baseline"`
	BlockHistInc []uint64 `json:"block_hist_incident"`
}

type ConnStat struct {
	Conn      string `json:"connection"`
	Family    string `json:"family"`
	Remote    string `json:"remote"`
	Retrans   int    `json:"retransmits"`
	FirstWall string `json:"first_wall"`
	LastWall  string `json:"last_wall"`
	States    map[string]int `json:"states_at_retransmit"`
}

type Endpoint struct {
	Remote      string `json:"remote"`
	Retrans     int    `json:"retransmits"`
	Connections int    `json:"connections"`
}

type NetDetails struct {
	Connections []ConnStat     `json:"connections"`
	Endpoints   []Endpoint     `json:"endpoints"`
	Transitions map[string]int `json:"state_transitions"`
}

// ---------------------------------------------------------------- helpers

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	n := len(c)
	if n%2 == 1 {
		return c[n/2]
	}
	return (c[n/2-1] + c[n/2]) / 2
}

func maxf(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		m = math.Max(m, x)
	}
	return m
}

func r2(f float64) float64 { return math.Round(f*100) / 100 }

func pctl(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	return sorted[i]
}

// reservoir keeps a bounded uniform sample of values.
type reservoir struct {
	vals []float64
	seen int
	cap  int
	rng  uint64
}

func (r *reservoir) add(v float64) {
	r.seen++
	if len(r.vals) < r.cap {
		r.vals = append(r.vals, v)
		return
	}
	r.rng ^= r.rng << 13
	r.rng ^= r.rng >> 7
	r.rng ^= r.rng << 17
	if j := int(r.rng % uint64(r.seen)); j < r.cap {
		r.vals[j] = v
	}
}

const maxEntities = 20000 // bound for per-entity maps

// ---------------------------------------------------------------- analysis

type taskAgg struct {
	comm    string
	n, pre  int
	max     uint64
	sum     uint64
	preempt int
}
type devAgg struct {
	res               reservoir
	n, reads, writes  int
	rb, wb            uint64
	max               float64
}
type connAgg struct {
	family, remote string
	n              int
	first, last    uint64
	states         map[string]int
}

type aggs struct {
	tasks   map[[2]uint64]*taskAgg
	perCPU  map[uint32]int
	devs    map[string]*devAgg
	issuers map[string]*Issuer
	conns   map[string]*connAgg
	trans   map[string]int
	overflow bool
}

func (a *aggs) feed(e event.JSON, pre bool) {
	switch e.Type {
	case "sched_latency":
		k := [2]uint64{uint64(e.PID), e.TaskStartNs}
		t := a.tasks[k]
		if t == nil {
			if len(a.tasks) >= maxEntities {
				a.overflow = true
				return
			}
			t = &taskAgg{comm: e.Comm}
			a.tasks[k] = t
		}
		t.n++
		if pre {
			t.pre++
		}
		t.sum += e.DelayNs
		if e.DelayNs > t.max {
			t.max = e.DelayNs
		}
		if e.SchedKind == "preempt" {
			t.preempt++
		}
		a.perCPU[e.CPU]++
	case "block_latency":
		d := a.devs[e.Dev]
		if d == nil {
			d = &devAgg{res: reservoir{cap: 4096, rng: 88172645463325252}}
			a.devs[e.Dev] = d
		}
		ms := float64(e.LatencyNs) / 1e6
		d.res.add(ms)
		d.n++
		d.max = math.Max(d.max, ms)
		switch e.Op {
		case "read":
			d.reads++
			d.rb += uint64(e.Bytes)
		case "write":
			d.writes++
			d.wb += uint64(e.Bytes)
		}
		ik := fmt.Sprintf("%d/%s/%s", e.PID, e.Comm, e.IssuerSrc)
		is := a.issuers[ik]
		if is == nil {
			if len(a.issuers) >= maxEntities {
				a.overflow = true
				return
			}
			is = &Issuer{PID: e.PID, Comm: e.Comm, Source: e.IssuerSrc}
			a.issuers[ik] = is
		}
		is.Events++
		is.Bytes += uint64(e.Bytes)
	case "tcp_retransmit":
		k := fmt.Sprintf("%s:%d->%s:%d", e.SAddr, e.SPort, e.DAddr, e.DPort)
		c := a.conns[k]
		if c == nil {
			if len(a.conns) >= maxEntities {
				a.overflow = true
				return
			}
			c = &connAgg{family: e.Family, remote: fmt.Sprintf("%s:%d", e.DAddr, e.DPort), first: e.TsMonoNs, states: map[string]int{}}
			a.conns[k] = c
		}
		c.n++
		c.last = e.TsMonoNs
		c.states[e.State]++
	case "tcp_state":
		a.trans[e.State+"->"+e.NewState]++
	}
}

// Dir analyzes a bundle directory.
func Dir(dir string) (Result, error) {
	m, err := bundle.ReadManifest(dir)
	if err != nil {
		return Result{}, err
	}
	met, err := bundle.ReadMetrics(dir)
	if err != nil {
		return Result{}, err
	}
	a := &aggs{tasks: map[[2]uint64]*taskAgg{}, perCPU: map[uint32]int{}, devs: map[string]*devAgg{},
		issuers: map[string]*Issuer{}, conns: map[string]*connAgg{}, trans: map[string]int{}}
	for _, ph := range []struct {
		f   string
		pre bool
	}{{"pre-events.jsonl.gz", true}, {"post-events.jsonl.gz", false}} {
		if err := bundle.ReadEvents(filepath.Join(dir, ph.f), func(e event.JSON) bool { a.feed(e, ph.pre); return true }); err != nil {
			return Result{}, err
		}
	}
	var st *snapshot.Summary
	if b, err := os.ReadFile(filepath.Join(dir, "state-summary.json")); err == nil {
		var s snapshot.Summary
		if json.Unmarshal(b, &s) == nil {
			st = &s
		}
	}
	return analyze(m, met.Samples, a, st), nil
}

func analyze(m bundle.Manifest, samples []sampler.Sample, a *aggs, st *snapshot.Summary) Result {
	sv := newStateView(st)
	res := Result{IncidentID: m.IncidentID, EngineVersion: EngineVersion, GeneratedAt: time.Now().UTC(), DataOrigin: m.DataOrigin}
	cv := event.NewConverter(m.ClockSync)
	trig := m.Trigger.TsMonoNs

	// Baseline: samples ending >= 10s before the trigger (the debounce windows
	// themselves are excluded). Incident: trigger-5s .. end of capture.
	var base, inc []sampler.Sample
	for _, s := range samples {
		switch {
		case s.TsMonoNs+10e9 <= trig:
			base = append(base, s)
		case s.TsMonoNs+5e9 >= trig:
			inc = append(inc, s)
		}
	}
	res.Coverage = Coverage{
		PreSeconds: r2(m.Observation.Pre.Seconds), PostSeconds: r2(m.Observation.Post.Seconds),
		PreEvents: m.Observation.Pre.Events, PostEvents: m.Observation.Post.Events,
		BaselineSamples: len(base), IncidentSamples: len(inc),
		UserspaceDropped: m.Loss.UserspaceDropped + m.Loss.PostBudgetDropped,
	}
	for _, v := range m.Loss.KernelLost {
		res.Coverage.KernelLost += v
	}
	for _, v := range m.Loss.KernelSampledOut {
		res.Coverage.SampledOutOrFiltered += v
	}
	for _, v := range m.Loss.KernelFiltered {
		res.Coverage.SampledOutOrFiltered += v
	}
	cov := &res.Coverage
	if len(base) < 5 {
		cov.Notes = append(cov.Notes, fmt.Sprintf("only %d baseline samples before the trigger: baseline comparisons are weak", len(base)))
	}
	if cov.KernelLost > 0 {
		cov.Notes = append(cov.Notes, fmt.Sprintf("%d events were lost in the kernel ring buffer; recorded event counts are lower bounds", cov.KernelLost))
	}
	if cov.UserspaceDropped > 0 {
		cov.Notes = append(cov.Notes, fmt.Sprintf("%d events dropped in user space (budget); see capture-stats.json", cov.UserspaceDropped))
	}
	if a.overflow {
		cov.Notes = append(cov.Notes, "entity tables hit their bound; per-entity rankings cover only the first entities seen")
	}
	cov.Notes = append(cov.Notes, "Normal Mode records only events above thresholds (plus samples); absence of an event below threshold is NOT evidence of absence. Per-second histograms include all measurements.")

	series := func(name, unit string, f func(s sampler.Sample) (float64, bool)) SignalSeries {
		var bv, iv []float64
		for _, s := range base {
			if v, ok := f(s); ok {
				bv = append(bv, v)
			}
		}
		for _, s := range inc {
			if v, ok := f(s); ok {
				iv = append(iv, v)
			}
		}
		return SignalSeries{Name: name, Unit: unit, Baseline: r2(median(bv)), Incident: r2(median(iv)), Peak: r2(maxf(iv))}
	}
	cpuPSI := series("psi_cpu_some", "%", func(s sampler.Sample) (float64, bool) { return s.CPUSome, s.Valid(sampler.SigPSICPU) == 1 })
	ioPSI := series("psi_io_some", "%", func(s sampler.Sample) (float64, bool) { return s.IOSome, s.Valid(sampler.SigPSIIO) == 1 })
	ioFull := series("psi_io_full", "%", func(s sampler.Sample) (float64, bool) { return s.IOFull, s.Valid(sampler.SigPSIIO) == 1 })
	memPSI := series("psi_mem_some", "%", func(s sampler.Sample) (float64, bool) { return s.MemSome, s.Valid(sampler.SigPSIMem) == 1 })
	util := series("cpu_util", "fraction", func(s sampler.Sample) (float64, bool) { return s.CPUUtil, s.Valid(sampler.SigCPUStat) == 1 })
	steal := series("cpu_steal", "fraction", func(s sampler.Sample) (float64, bool) { return s.CPUSteal, s.Valid(sampler.SigCPUStat) == 1 })
	runq := series("runnable_per_cpu", "tasks", func(s sampler.Sample) (float64, bool) { return s.RunnablePerCPU, s.Valid(sampler.SigCPUStat) == 1 })
	schedP99 := series("sched_delay_p99_le", "us", func(s sampler.Sample) (float64, bool) { return s.Sched.P99Us, s.Sched.Count > 0 })
	blkP99 := series("block_latency_p99_le", "us", func(s sampler.Sample) (float64, bool) { return s.Block.P99Us, s.Block.Count > 0 })
	blkCnt := series("block_requests", "per_s", func(s sampler.Sample) (float64, bool) { return float64(s.Block.Count) / math.Max(s.IntervalSec, 0.001), true })
	dq := series("disk_queue_depth", "requests", func(s sampler.Sample) (float64, bool) { return s.DiskQueue, s.DiskDevice != "" })
	dutil := series("disk_util", "fraction", func(s sampler.Sample) (float64, bool) { return s.DiskUtil, s.DiskDevice != "" })
	retx := series("tcp_retransmits", "per_s", func(s sampler.Sample) (float64, bool) { return float64(s.TCPRetxEvents) / math.Max(s.IntervalSec, 0.001), true })
	retxRatio := series("tcp_retrans_ratio", "fraction", func(s sampler.Sample) (float64, bool) { return s.RetransRatio, s.TCPOutSegs > 0 && s.Valid(sampler.SigTCPSNMP) == 1 })
	res.Details.Signals = []SignalSeries{cpuPSI, runq, ioPSI, ioFull, memPSI, util, steal, schedP99, blkP99, blkCnt, dq, dutil, retx, retxRatio}

	f := func(text, ref string) Evidence { return Evidence{Kind: "fact", Text: text, Ref: ref} }
	inf := func(text, ref string) Evidence { return Evidence{Kind: "inference", Text: text, Ref: ref} }
	cmp := func(s SignalSeries) string {
		return fmt.Sprintf("%s: baseline median %.2f %s -> incident median %.2f (peak %.2f)", s.Name, s.Baseline, s.Unit, s.Incident, s.Peak)
	}
	rose := func(s SignalSeries, factor, floor float64) bool {
		return s.Incident >= floor && s.Incident >= s.Baseline*factor
	}
	res.Facts = append(res.Facts, f(fmt.Sprintf("trigger %q fired: %s observed %.2f %s >= threshold %.2f for %d consecutive windows",
		m.Trigger.Type, m.Trigger.Signal, m.Trigger.Observed, m.Trigger.Unit, m.Trigger.Threshold, m.Trigger.Consecutive), "manifest.json trigger"))
	for _, s := range res.Details.Signals {
		res.Facts = append(res.Facts, f(cmp(s), "metrics.json"))
	}

	// -------- CPU
	cpuDet := &res.Details.CPU
	cpuDet.PerCPUEvents = a.perCPU
	cpuDet.SchedHistPre, cpuDet.SchedHistInc = sumHist(base, true), sumHist(inc, true)
	for k, t := range a.tasks {
		cpuDet.DelayedTasks = append(cpuDet.DelayedTasks, TaskDelay{PID: uint32(k[0]), TaskStartNs: k[1], Comm: t.comm, Events: t.n,
			MaxDelayMs: r2(float64(t.max) / 1e6), MeanDelayMs: r2(float64(t.sum) / float64(t.n) / 1e6), Preempt: t.preempt})
	}
	sort.Slice(cpuDet.DelayedTasks, func(i, j int) bool {
		return cpuDet.DelayedTasks[i].MeanDelayMs*float64(cpuDet.DelayedTasks[i].Events) > cpuDet.DelayedTasks[j].MeanDelayMs*float64(cpuDet.DelayedTasks[j].Events)
	})
	if len(cpuDet.DelayedTasks) > 15 {
		cpuDet.DelayedTasks = cpuDet.DelayedTasks[:15]
	}
	cpuDet.TopCPU = topShares(inc, cv)
	cpuDet.TopComm = commShares(base, inc, cv)
	for _, p := range cpuDet.TopComm {
		if p.MeanCores >= 0.5 && p.MeanCores >= 4*p.BaselineCores {
			cpuDet.NewConsumers = append(cpuDet.NewConsumers, p)
		}
	}
	ncpu := float64(max(1, m.Node.NumCPU))
	{
		c := Candidate{ID: "cpu_contention", Title: "CPU contention (run-queue saturation)", Category: "cpu"}
		score := 0.0
		psiRose := rose(cpuPSI, 1.3, 20) && cpuPSI.Incident-cpuPSI.Baseline >= 15
		runqRose := rose(runq, 2, 1.0)
		switch {
		case psiRose && runqRose:
			score += 2
			c.Supporting = append(c.Supporting, f(cmp(cpuPSI), "metrics.json psi_cpu_some_pct"), f(cmp(runq)+": tasks were queueing for CPUs", "metrics.json runnable_per_cpu"))
		case runqRose:
			score += 2
			c.Supporting = append(c.Supporting, f(cmp(runq)+": tasks were queueing for CPUs", "metrics.json runnable_per_cpu"))
			if cpuPSI.Baseline >= 40 {
				c.Supporting = append(c.Supporting, inf(fmt.Sprintf("CPU PSI barely moved (%s) because its baseline was already %.0f%% on this host; PSI is not discriminative here", cmp(cpuPSI), cpuPSI.Baseline), "metrics.json"))
			} else {
				c.Contradicting = append(c.Contradicting, f("CPU PSI did not rise materially ("+cmp(cpuPSI)+")", "metrics.json"))
			}
		case psiRose:
			score += 1
			c.Supporting = append(c.Supporting, f(cmp(cpuPSI), "metrics.json psi_cpu_some_pct"))
			c.Contradicting = append(c.Contradicting, f("runnable tasks per CPU did not rise ("+cmp(runq)+")", "metrics.json"))
		default:
			c.Contradicting = append(c.Contradicting, f("neither CPU PSI nor runnable tasks per CPU rose materially ("+cmp(cpuPSI)+"; "+cmp(runq)+")", "metrics.json"))
		}
		// x4 = two log2 buckets: a single-bucket move is within normal jitter
		// on a busy host (observed on WSL2: 16 -> 32 ms with no load change).
		if rose(schedP99, 4, 4096) {
			score += 2
			c.Supporting = append(c.Supporting, f(cmp(schedP99)+" (log2 bucket upper bounds)", "metrics.json sched_delay"))
		} else {
			c.Contradicting = append(c.Contradicting, f("run-queue latency p99 did not rise materially ("+cmp(schedP99)+")", "metrics.json"))
		}
		if util.Incident >= 0.85 {
			score += 1
			c.Supporting = append(c.Supporting, f(fmt.Sprintf("CPUs were %.0f%% busy (median) during the incident window", util.Incident*100), "metrics.json cpu_util"))
		} else if score > 0 && util.Incident < 0.5 {
			c.Contradicting = append(c.Contradicting, f(fmt.Sprintf("CPU utilization was only %.0f%% while latency rose: points to throttling, affinity/cpuset limits or a few saturated CPUs rather than node-wide contention", util.Incident*100), "metrics.json cpu_util"))
		}
		if steal.Incident >= 0.1 {
			c.Contradicting = append(c.Contradicting, f(fmt.Sprintf("steal time %.0f%%: hypervisor contention may explain part of the delay", steal.Incident*100), "metrics.json cpu_steal"))
		}
		var sumCores float64
		for _, p := range cpuDet.TopComm {
			sumCores += p.MeanCores
		}
		if len(cpuDet.TopComm) > 0 && score >= 2 {
			c.Supporting = append(c.Supporting, inf(fmt.Sprintf("the top process names during the window used %.1f of %.0f cores; they are correlated with the delay, not proven to cause it", sumCores, ncpu), "metrics.json top_comm"))
		}
		for _, p := range cpuDet.NewConsumers {
			if score < 2 {
				break // a busy new process alone is not evidence of contention
			}
			c.Supporting = append(c.Supporting, inf(fmt.Sprintf("%q (up to %d processes) used %.2f cores on average during the incident vs %.2f in the baseline (first seen %s)", p.Comm, p.MaxProcs, p.MeanCores, p.BaselineCores, p.FirstSeen), "metrics.json top_comm"))
			c.Entities = append(c.Entities, Entity{Kind: "process_name", Key: "comm:" + p.Comm, Label: p.Comm, Values: map[string]any{"mean_cores": p.MeanCores, "baseline_cores": p.BaselineCores, "procs": p.MaxProcs, "role": "new_cpu_consumer"}})
		}
		for i, t := range cpuDet.DelayedTasks {
			if i >= 5 {
				break
			}
			c.Entities = append(c.Entities, Entity{Kind: "process", Key: fmt.Sprintf("pid:%d", t.PID), Label: t.Comm, Values: map[string]any{"role": "delayed_task", "events": t.Events, "max_delay_ms": t.MaxDelayMs}})
		}
		if busy, ok := sv.get("sched.cpu_busy_pct"); ok && busy.Fired && score >= 2 {
			for i, t := range busy.Top {
				if i == 0 {
					c.Supporting = append(c.Supporting, inf(fmt.Sprintf("largest CPU consumers by cgroup at the trigger: %s", indTop(busy)), refState))
				}
				c.Entities = append(c.Entities, Entity{Kind: "cgroup", Key: "cgroup:" + t.Name, Label: t.Name, Values: map[string]any{"role": "top_cpu_consumer", "cores": t.Value}})
			}
		}
		if thr, ok := sv.get("cgroup.max_throttled_pct"); ok && thr.Fired && util.Incident < 0.85 {
			c.Contradicting = append(c.Contradicting, inf(fmt.Sprintf("a cgroup was CPU-throttled (%s) while the node had idle CPU: delay is more likely the cgroup's quota than contention", indText(thr)), refState))
		}
		c.NextSteps = []string{
			"check cgroup cpu.stat (nr_throttled, throttled_usec) of the delayed tasks' cgroups to separate CFS throttling from contention",
			"compare per-CPU distribution: delay concentrated on few CPUs suggests affinity/IRQ imbalance",
			"if a new CPU consumer appeared, check its deployment/cron history around the trigger time",
		}
		c.Score = score
		res.Candidates = append(res.Candidates, c)
	}

	// -------- Disk
	dd := &res.Details.Disk
	dd.BlockHistPre, dd.BlockHistInc = sumHist(base, false), sumHist(inc, false)
	for dev, d := range a.devs {
		sorted := append([]float64(nil), d.res.vals...)
		sort.Float64s(sorted)
		dd.Devices = append(dd.Devices, DevStat{Dev: dev, Events: d.n, P50Ms: r2(pctl(sorted, .5)), P99Ms: r2(pctl(sorted, .99)), MaxMs: r2(d.max),
			Reads: d.reads, Writes: d.writes, ReadBytes: d.rb, WriteBytes: d.wb})
	}
	sort.Slice(dd.Devices, func(i, j int) bool { return dd.Devices[i].Events > dd.Devices[j].Events })
	for _, is := range a.issuers {
		dd.Issuers = append(dd.Issuers, *is)
	}
	sort.Slice(dd.Issuers, func(i, j int) bool { return dd.Issuers[i].Bytes > dd.Issuers[j].Bytes })
	if len(dd.Issuers) > 15 {
		dd.Issuers = dd.Issuers[:15]
	}
	{
		c := Candidate{ID: "disk_saturation", Title: "Block device saturation / slow I/O", Category: "disk"}
		score := 0.0
		if rose(ioPSI, 2, 15) {
			score += 2
			c.Supporting = append(c.Supporting, f(cmp(ioPSI), "metrics.json psi_io_some_pct"))
			if ioFull.Incident >= 5 {
				c.Supporting = append(c.Supporting, f(cmp(ioFull)+": all non-idle tasks were stalled on I/O at times", "metrics.json psi_io_full_pct"))
			}
		} else {
			c.Contradicting = append(c.Contradicting, f("I/O PSI did not rise materially ("+cmp(ioPSI)+")", "metrics.json"))
		}
		psiUp := rose(ioPSI, 2, 15)
		queueUp := rose(dq, 4, 4) && dutil.Incident >= 0.7
		if queueUp {
			score += 2
			c.Supporting = append(c.Supporting, f(fmt.Sprintf("%s; device busy %.0f%% of the time (median) vs %.0f%% in the baseline", cmp(dq), dutil.Incident*100, dutil.Baseline*100), "metrics.json disk_queue_depth, disk_util"))
			if !psiUp {
				c.Supporting = append(c.Supporting, inf("I/O PSI stayed low while the device queue was deep. Asynchronous submitters (libaio, io_uring) and background writeback do not sleep in io_schedule, so they never register as I/O stalls; PSI cannot show this kind of saturation. Whether foreground workloads were slowed is not established by this evidence", "metrics.json psi_io_some_pct"))
			}
		} else {
			c.Contradicting = append(c.Contradicting, f("device queue depth did not rise materially ("+cmp(dq)+")", "metrics.json disk_queue_depth"))
		}
		if rose(blkP99, 4, 16384) || (queueUp && rose(blkP99, 2, 8192)) {
			if psiUp || queueUp {
				score += 2
				c.Supporting = append(c.Supporting, f(cmp(blkP99)+" (block request issue->complete, log2 upper bounds)", "metrics.json block_latency"))
			} else {
				score += 1
				c.Supporting = append(c.Supporting, f(cmp(blkP99)+" (block request issue->complete, log2 upper bounds)", "metrics.json block_latency"))
				c.Contradicting = append(c.Contradicting, inf("device latency rose but no task was measurably stalled on I/O (I/O PSI stayed low): the slowdown did not reach workloads", "metrics.json psi_io_some_pct"))
			}
		} else {
			c.Contradicting = append(c.Contradicting, f("block request latency p99 did not rise materially ("+cmp(blkP99)+")", "metrics.json"))
		}
		if psiUp && !rose(blkP99, 4, 16384) {
			c.Contradicting = append(c.Contradicting, inf("tasks stalled on I/O while device latency stayed normal: contention may be above the block layer (filesystem locks, writeback throttling, page cache / reclaim)", ""))
		}
		// Synchronous writers (fsync per write) keep the queue at about one
		// request per writer, so queue depth stays low while the device is
		// busy all the time. Device busy time from /proc/diskstats is a
		// second source next to PSI. Added after experiment N (fsync_storm:
		// util 94.7%, queue 1.95, PSI 15.9%), disclosed in docs/investigation.md.
		if u, ok := sv.get("disk.busiest_util_pct"); ok && u.Fired && psiUp && !queueUp {
			score += 2
			c.Supporting = append(c.Supporting, Evidence{Kind: "fact", Text: indText(u), Ref: refState},
				inf("the device was busy most of the time with a short queue: synchronous I/O (fsync per write) serialised on the device", refState))
		}
		if blkCnt.Incident > 0 && blkCnt.Incident >= blkCnt.Baseline*3 && score >= 2 {
			c.Supporting = append(c.Supporting, f(cmp(blkCnt), "metrics.json block_latency.count"))
		}
		if len(dd.Devices) > 0 && score >= 2 {
			d := dd.Devices[0]
			c.Supporting = append(c.Supporting, f(fmt.Sprintf("device %s: %d recorded requests, p99 %.2f ms, max %.2f ms, %d reads / %d writes", d.Dev, d.Events, d.P99Ms, d.MaxMs, d.Reads, d.Writes), "pre/post-events block_latency"))
			c.Entities = append(c.Entities, Entity{Kind: "device", Key: "dev:" + d.Dev, Label: d.Dev, Values: map[string]any{"p99_ms": d.P99Ms, "events": d.Events}})
		}
		for i, is := range dd.Issuers {
			if i >= 3 || score < 2 {
				break
			}
			c.Supporting = append(c.Supporting, inf(fmt.Sprintf("%s (pid %d) is associated with %d recorded requests / %d bytes (seen at rq_%s; %s)", is.Comm, is.PID, is.Events, is.Bytes, is.Source,
				map[string]string{"insert": "usually the submitting context", "issue": "may be a kworker/flusher rather than the originating process"}[is.Source]), "pre/post-events block_latency"))
			c.Entities = append(c.Entities, Entity{Kind: "process", Key: fmt.Sprintf("pid:%d", is.PID), Label: is.Comm, Values: map[string]any{"role": "observed_issuer", "bytes": is.Bytes, "issuer_src": is.Source}})
		}
		c.NextSteps = []string{
			"inspect per-cgroup io.stat / io.pressure to attribute I/O to workloads (block-layer PIDs are not reliable owners)",
			"check device queue depth and scheduler (/sys/block/<dev>/queue) and dirty page writeback settings",
		}
		c.Score = score
		res.Candidates = append(res.Candidates, c)
	}

	// -------- Network
	nd := &res.Details.Network
	nd.Transitions = a.trans
	eps := map[string]*Endpoint{}
	for k, c := range a.conns {
		nd.Connections = append(nd.Connections, ConnStat{Conn: k, Family: c.family, Remote: c.remote, Retrans: c.n,
			FirstWall: cv.WallString(c.first), LastWall: cv.WallString(c.last), States: c.states})
		e := eps[c.remote]
		if e == nil {
			e = &Endpoint{Remote: c.remote}
			eps[c.remote] = e
		}
		e.Retrans += c.n
		e.Connections++
	}
	sort.Slice(nd.Connections, func(i, j int) bool { return nd.Connections[i].Retrans > nd.Connections[j].Retrans })
	if len(nd.Connections) > 20 {
		nd.Connections = nd.Connections[:20]
	}
	for _, e := range eps {
		nd.Endpoints = append(nd.Endpoints, *e)
	}
	sort.Slice(nd.Endpoints, func(i, j int) bool { return nd.Endpoints[i].Retrans > nd.Endpoints[j].Retrans })
	{
		c := Candidate{ID: "tcp_loss", Title: "TCP packet loss / retransmissions on specific paths", Category: "network"}
		score := 0.0
		var totalRetx int
		for _, e := range nd.Endpoints {
			totalRetx += e.Retrans
		}
		if rose(retx, 3, 5) {
			score += 2
			c.Supporting = append(c.Supporting, f(cmp(retx), "metrics.json tcp_retransmit_events"))
		} else {
			c.Contradicting = append(c.Contradicting, f("TCP retransmissions did not rise materially ("+cmp(retx)+")", "metrics.json"))
		}
		if retxRatio.Incident >= 0.02 {
			score += 2
			c.Supporting = append(c.Supporting, f(fmt.Sprintf("retransmitted segments were %.1f%% of sent segments (median, /proc/net/snmp)", retxRatio.Incident*100), "metrics.json tcp_retrans_ratio"))
		} else if retxRatio.Incident >= 0.01 {
			score += 1
			c.Supporting = append(c.Supporting, f(fmt.Sprintf("retransmitted segments were %.1f%% of sent segments (median, /proc/net/snmp)", retxRatio.Incident*100), "metrics.json tcp_retrans_ratio"))
		} else if score > 0 {
			c.Contradicting = append(c.Contradicting, f(fmt.Sprintf("retransmit ratio stayed at %.2f%% of sent segments", retxRatio.Incident*100), "metrics.json"))
		}
		if len(nd.Endpoints) > 0 && totalRetx > 0 && score >= 2 {
			top := nd.Endpoints[0]
			share := float64(top.Retrans) / float64(totalRetx)
			c.Supporting = append(c.Supporting, f(fmt.Sprintf("%d of %d recorded retransmits (%.0f%%) were toward %s over %d connection(s)", top.Retrans, totalRetx, share*100, top.Remote, top.Connections), "pre/post-events tcp_retransmit"))
			if share >= 0.8 {
				c.Supporting = append(c.Supporting, inf("retransmits are concentrated on one remote endpoint: loss is likely on the path to/at that endpoint; the location (local qdisc, NIC, network, remote host) cannot be determined from retransmits alone", ""))
			} else {
				c.Supporting = append(c.Supporting, inf("retransmits are spread across endpoints: a local cause (egress queue, NIC, host network stack) is more plausible than a single remote path", ""))
			}
			for i, e := range nd.Endpoints {
				if i >= 5 {
					break
				}
				c.Entities = append(c.Entities, Entity{Kind: "endpoint", Key: e.Remote, Label: e.Remote, Values: map[string]any{"retransmits": e.Retrans, "connections": e.Connections}})
			}
		}
		c.NextSteps = []string{
			"check qdisc and NIC drop counters (tc -s qdisc, ip -s link, ethtool -S) on the egress interface",
			"correlate with the remote side or a packet capture filtered to the affected 4-tuples (headers only)",
		}
		c.Score = score
		res.Candidates = append(res.Candidates, c)
	}

	res.Candidates = append(res.Candidates, stateCandidates(sv, rose(memPSI, 2, 10))...)
	explainRetransmitsByListenOverflow(res.Candidates)
	if sv.empty() {
		cov.Notes = append(cov.Notes, "no state keyframe indicators in this bundle: memory, cgroup-limit, socket-leak and process-limit causes cannot be evaluated")
	}

	// verdicts
	for i := range res.Candidates {
		c := &res.Candidates[i]
		switch {
		case c.Score >= 4:
			c.Verdict = "supported"
		case c.Score >= 2:
			c.Verdict = "weak"
		default:
			c.Verdict = "not_supported"
		}
		if c.Supporting == nil {
			c.Supporting = []Evidence{}
		}
		if c.Contradicting == nil {
			c.Contradicting = []Evidence{}
		}
		if c.Entities == nil {
			c.Entities = []Entity{}
		}
		if c.NextSteps == nil {
			c.NextSteps = []string{}
		}
	}
	sort.SliceStable(res.Candidates, func(i, j int) bool { return res.Candidates[i].Score > res.Candidates[j].Score })
	if sv.empty() && memPSI.Incident >= 10 && rose(memPSI, 2, 10) {
		res.Facts = append(res.Facts, f("memory pressure also rose ("+cmp(memPSI)+"); without state keyframes memory causes are not evaluated", "metrics.json"))
	}
	for _, i := range st.FiredChanges() {
		res.Facts = append(res.Facts, f(indText(i), refState))
	}

	top := res.Candidates[0]
	switch top.Verdict {
	case "not_supported":
		res.Verdict = "unknown"
		res.Summary = "Unknown: no candidate is supported by the recorded evidence. The trigger fired, but neither the per-second signals nor the node state indicators in this bundle explain it."
	case "weak":
		// one signal moved, nothing independent agrees: not enough to name a
		// cause. The candidate stays listed (verdict weak) as a hypothesis.
		res.Verdict = "unknown"
		res.Summary = fmt.Sprintf("Unknown: no candidate is supported by two independent observations. Hypothesis to check: %s (weak, score %.0f): one observation points to it and no independent one confirms it.", top.Title, top.Score)
	default:
		res.Verdict = "candidate_identified"
		res.Summary = fmt.Sprintf("Most supported candidate: %s (%s, score %.0f). This is a ranked hypothesis based on correlated evidence, not a confirmed root cause.", top.Title, top.Verdict, top.Score)
		if len(res.Candidates) > 1 && res.Candidates[1].Verdict != "not_supported" {
			res.Summary += fmt.Sprintf(" Also plausible: %s (%s).", res.Candidates[1].Title, res.Candidates[1].Verdict)
		}
	}
	res.Limitations = []string{
		"Run-queue latency covers wakeup->run and preempt->run waits; it does not include time blocked on locks or I/O.",
		"Block latency is request issue->completion at the block layer, not end-to-end application I/O wait. Merged requests are measured once; partial completions end the measurement at the first completion.",
		"Block-layer PIDs reflect the context at rq_insert/rq_issue and may be kworkers/flushers, not the originating process.",
		"TCP retransmit events fire in timer/softirq context; the recorded pid/comm is the interrupted task, NOT the socket owner.",
		"A TCP retransmit does not identify where packets were lost (local qdisc/NIC, network, or remote host) nor imply a firewall issue.",
		"Pre-incident events exist only for what Normal Mode recorded (thresholded + sampled); per-second histograms cover everything else at reduced resolution.",
		"Percentiles from kernel histograms are log2 bucket upper bounds.",
		"Timestamps are CLOCK_MONOTONIC; wall-clock rendering uses periodic clock pairs and may shift if the wall clock was stepped.",
	}
	res.AdditionalDiagnostics = []string{
		"per-cgroup cpu.stat / io.stat / memory.pressure for the entities listed above",
		"application-level latency and error logs for the same wall-clock window",
	}
	return res
}

// explainRetransmitsByListenOverflow: when a local listener's accept queue
// overflowed, the kernel drops the handshakes and the clients retransmit
// their SYNs. Those retransmits are a consequence, not packet loss. If the
// retransmits concentrate on the overflowing listener's port, tcp_loss loses
// its primary evidence (-2). Added after experiment M, where listen_overflow
// ranked second behind tcp_loss in both runs (docs/investigation.md).
//
// The same holds for connect() calls left in SYN_SENT toward that listener
// (upstream_unreachable): the "unreachable upstream" is this node's own
// overloaded server. Added after experiment M2, where upstream_unreachable
// ranked first in both listen_overflow runs.
func explainRetransmitsByListenOverflow(cs []Candidate) {
	var lo *Candidate
	var victims []*Candidate
	for i := range cs {
		switch cs[i].ID {
		case "listen_overflow":
			lo = &cs[i]
		case "tcp_loss", "upstream_unreachable":
			victims = append(victims, &cs[i])
		}
	}
	if lo == nil || lo.Score < 4 {
		return
	}
	for _, v := range victims {
		explainByListener(lo, v)
	}
}

func explainByListener(lo, tl *Candidate) {
	if tl.Score <= 0 {
		return
	}
	// port and network namespace: two pods can each listen on 8080
	ports := map[string]bool{}
	for _, e := range lo.Entities {
		var p int
		if _, err := fmt.Sscanf(e.Label, "listener port %d", &p); err == nil {
			ports[fmt.Sprint(p)+"|"+netnsOf(e.Label)] = true
		}
	}
	for _, e := range tl.Entities {
		if m := remotePortRe.FindStringSubmatch(e.Label); m != nil && ports[m[1]+"|"+netnsOf(e.Label)] {
			tl.Score -= 2
			tl.Contradicting = append(tl.Contradicting, Evidence{Kind: "inference", Ref: refState,
				Text: fmt.Sprintf("%s is a local listener whose accept queue overflowed: the retransmitted or unanswered handshakes are clients whose SYNs it dropped, explained by the overflow rather than by the network or a remote upstream", e.Label)})
			return
		}
	}
}

// remotePortRe: the port of "remote 10.0.0.5:8080 in netns of app" or "10.0.0.5:8080"
var remotePortRe = regexp.MustCompile(`:(\d+)(?:\s|$)`)

// netnsOf: the " in netns of <owner>" suffix of an entity label ("" = host netns)
func netnsOf(label string) string {
	if i := strings.Index(label, " in netns of "); i >= 0 {
		return label[i:]
	}
	return ""
}

func indTop(i snapshot.Indicator) string {
	var p []string
	for _, c := range i.Top {
		p = append(p, fmt.Sprintf("%s %s", c.Name, num(c.Value)))
	}
	return strings.Join(p, ", ")
}

func sumHist(ss []sampler.Sample, sched bool) []uint64 {
	out := make([]uint64, 32)
	for _, s := range ss {
		b := s.Block.Buckets
		if sched {
			b = s.Sched.Buckets
		}
		for i := 0; i < len(b) && i < 32; i++ {
			out[i] += b[i]
		}
	}
	return out
}

func commShares(base, inc []sampler.Sample, cv *event.Converter) []CommShare {
	mean := func(ss []sampler.Sample) (map[string]float64, map[string]int, map[string]uint64) {
		sum, procs, first := map[string]float64{}, map[string]int{}, map[string]uint64{}
		w := 0
		for _, s := range ss {
			if s.TopComm == nil {
				continue
			}
			w++
			for _, p := range s.TopComm {
				sum[p.Comm] += p.Cores
				procs[p.Comm] = max(procs[p.Comm], p.Procs)
				if _, ok := first[p.Comm]; !ok {
					first[p.Comm] = s.TsMonoNs
				}
			}
		}
		for k := range sum {
			sum[k] /= float64(max(1, w))
		}
		return sum, procs, first
	}
	bm, _, _ := mean(base)
	im, ip, first := mean(inc)
	var out []CommShare
	for k, v := range im {
		out = append(out, CommShare{Comm: k, MaxProcs: ip[k], MeanCores: r2(v), BaselineCores: r2(bm[k]), FirstSeen: cv.WallString(first[k])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MeanCores > out[j].MeanCores })
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

// topShares averages the sampler's per-window top CPU processes, keyed on the
// pid the sampler reports (it must be node-unique: the host pid). A pid seen
// under several names (exec, or reuse within the window) is named after the
// one that used the most CPU, with the others listed, instead of silently
// taking the first name.
func topShares(ss []sampler.Sample, cv *event.Converter) []ProcShare {
	type agg struct {
		byComm map[string]float64
		sum    float64
		n      int
		first  uint64
	}
	m := map[int]*agg{}
	windows := 0
	for _, s := range ss {
		if s.TopCPU == nil {
			continue
		}
		windows++
		for _, p := range s.TopCPU {
			a := m[p.PID]
			if a == nil {
				a = &agg{byComm: map[string]float64{}, first: s.TsMonoNs}
				m[p.PID] = a
			}
			a.byComm[p.Comm] += p.Cores
			a.sum += p.Cores
			a.n++
		}
	}
	var out []ProcShare
	for pid, a := range m {
		names := make([]string, 0, len(a.byComm))
		for c := range a.byComm {
			names = append(names, c)
		}
		sort.Slice(names, func(i, j int) bool {
			if a.byComm[names[i]] != a.byComm[names[j]] {
				return a.byComm[names[i]] > a.byComm[names[j]]
			}
			return names[i] < names[j]
		})
		comm := names[0]
		if len(names) > 1 {
			comm += " (pid also seen as " + strings.Join(names[1:], ", ") + ")"
		}
		out = append(out, ProcShare{PID: pid, Comm: comm, MeanCores: r2(a.sum / float64(max(1, windows))), Windows: a.n, FirstSeen: cv.WallString(a.first)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MeanCores != out[j].MeanCores {
			return out[i].MeanCores > out[j].MeanCores
		}
		return out[i].PID < out[j].PID
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}
