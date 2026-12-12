// Package capture is the adaptive recorder: it owns the state machine
//
//	NORMAL -> TRIGGERED -> CAPTURING -> PERSISTING -> COOLDOWN -> NORMAL
//
// and wires kernel transport, rolling buffer, sampler, trigger engine,
// governor and bundle persistence together. All state transitions happen on
// one goroutine (Run); the ring-buffer reader goroutine only appends.
package capture

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cilium/ebpf/ringbuf"

	"rewind/internal/analysis"
	"rewind/internal/bundle"
	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/sysinfo"
	"rewind/internal/trigger"
)

type State string

const (
	Normal     State = "NORMAL"
	Triggered  State = "TRIGGERED"
	Capturing  State = "CAPTURING"
	Persisting State = "PERSISTING"
	Cooldown   State = "COOLDOWN"
)

var States = []State{Normal, Triggered, Capturing, Persisting, Cooldown}

type Config struct {
	AgentVersion string
	Policy       Policy
	Rolling      rolling.Config
	Limits       bundle.Limits
	RingBufBytes uint32
	SchedBackend string
	// ContinuousDump, if set, switches to the comparison baseline: record all
	// events continuously to this gzip'd JSONL file (no incidents).
	ContinuousDump string
	// DisableTriggers turns off automatic triggers (manual only).
	DisableTriggers bool
}

type Adaptation struct {
	TsMonoNs uint64 `json:"ts_mono_ns"`
	TsWall   string `json:"ts_wall"`
	Level    int    `json:"level"`
	Reason   string `json:"reason"`
}

type IncidentRecord struct {
	ID              string  `json:"id"`
	TriggerType     string  `json:"trigger_type"`
	TriggerWall     string  `json:"trigger_wall"`
	State           string  `json:"state"` // capturing | persisting | persisted | failed | skipped_low_disk
	Dir             string  `json:"dir,omitempty"`
	Error           string  `json:"error,omitempty"`
	CaptureSeconds  float64 `json:"capture_seconds"`
	PersistSeconds  float64 `json:"persist_seconds"`
	BundleBytes     int64   `json:"bundle_bytes"`
	DetectLatencyS  float64 `json:"detect_latency_s,omitempty"`
}

type incident struct {
	id           string
	trig         trigger.Trigger
	related      []trigger.Trigger
	late         []trigger.Trigger
	pre, post    *rolling.Snapshot
	freezeMono   uint64
	deadline     uint64
	category     string
	rollAtFreeze rolling.Stats
	adaptStart   int
	record       *IncidentRecord
}

type persistResult struct {
	inc   *incident
	dir   string
	man   bundle.Manifest
	err   error
	dur   time.Duration
	bytes int64
}

type manualReq struct {
	note string
	resp chan ManualResult
}

type ManualResult struct {
	Accepted   bool   `json:"accepted"`
	IncidentID string `json:"incident_id,omitempty"`
	TriggerID  string `json:"trigger_id"`
	Reason     string `json:"reason,omitempty"`
}

type Recorder struct {
	cfg   Config
	log   *slog.Logger
	k     *kbpf.Kernel
	buf   *rolling.Buffer
	smp   *sampler.Sampler
	trg   *trigger.Engine
	clock *event.ClockMap
	node  sysinfo.NodeInfo

	mu            sync.Mutex
	state         State
	inc           *incident
	cooldownUntil uint64
	lastDir       string
	govLevel      int
	lowTicks      int
	adaptations   []Adaptation
	history       []*IncidentRecord
	trigCounts    map[string]uint64
	attached      []string
	attachFailed  map[string]string
	startMono     uint64

	received, malformed, queueDropped, dumpWritten atomic.Uint64
	incidentsTotal, persistFailures             atomic.Uint64
	lastCaptureSec, lastPersistSec             atomic.Value
	lastBundleBytes                            atomic.Int64

	manualCh    chan manualReq
	persistDone chan persistResult
	dumpCh      chan []byte
	dumpWG      sync.WaitGroup
}

func New(cfg Config, log *slog.Logger) (*Recorder, error) {
	k, err := kbpf.Load(kbpf.Options{RingBufBytes: cfg.RingBufBytes, SchedBackend: cfg.SchedBackend})
	if err != nil {
		return nil, err
	}
	r := &Recorder{cfg: cfg, log: log, k: k, state: Normal, trigCounts: map[string]uint64{},
		manualCh: make(chan manualReq), persistDone: make(chan persistResult, 1), attachFailed: map[string]string{}}
	r.clock = event.NewClockMap(4096)
	r.clock.Add(event.Observe())
	r.buf = rolling.New(cfg.Rolling)
	ncpu := 1
	if n, err := os.ReadFile("/sys/devices/system/cpu/online"); err == nil {
		ncpu = countCPUs(string(n))
	}
	r.node = sysinfo.ReadNode(ncpu)
	r.smp = sampler.New(k, ncpu, 3600, r.clock)
	r.trg = trigger.NewEngine(cfg.Policy.Trigger)
	r.lastCaptureSec.Store(0.0)
	r.lastPersistSec.Store(0.0)
	if err := r.applyConfig(); err != nil {
		k.Close()
		return nil, err
	}
	att, failed := k.Attach()
	r.attached = att
	for n, e := range failed {
		r.attachFailed[n] = e.Error()
		log.Warn("hook not attached (unsupported on this kernel?)", "hook", n, "err", e)
	}
	if len(att) == 0 {
		k.Close()
		return nil, errors.New("no eBPF program could be attached")
	}
	if rec := bundle.RecoverPartial(cfg.Limits.Dir); len(rec) > 0 {
		log.Warn("marked partially written bundles as incomplete", "bundles", rec)
	}
	r.startMono = event.MonoNow()
	return r, nil
}

func countCPUs(s string) int {
	n := 0
	var a, b int
	for _, part := range splitComma(s) {
		if c, _ := fmt.Sscanf(part, "%d-%d", &a, &b); c == 2 {
			n += b - a + 1
		} else if c, _ := fmt.Sscanf(part, "%d", &a); c == 1 {
			n++
		}
	}
	return max(n, 1)
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, c := range s {
		if c == ',' || c == '\n' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func (r *Recorder) modeConfig() (string, ModeConfig) {
	if r.cfg.ContinuousDump != "" {
		return "continuous", r.cfg.Policy.Continuous
	}
	if (r.state == Capturing || r.state == Triggered) && r.inc != nil {
		if mc, ok := r.cfg.Policy.Incident[r.inc.category]; ok {
			return "incident:" + r.inc.category, mc
		}
	}
	return "normal", r.cfg.Policy.Normal
}

func (r *Recorder) applyConfig() error {
	_, mc := r.modeConfig()
	level := r.govLevel
	if r.cfg.ContinuousDump != "" {
		level = 0 // the baseline must not adapt, by definition
	}
	return r.k.SetConfig(r.cfg.Policy.Kernel(mc, level))
}

// Run blocks until ctx is cancelled.
func (r *Recorder) Run(ctx context.Context) error {
	rd, err := r.k.NewReader()
	if err != nil {
		return err
	}
	if r.cfg.ContinuousDump != "" {
		if err := r.startDump(); err != nil {
			return err
		}
	}
	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() { defer readerWG.Done(); r.readLoop(rd) }()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	n := 0
	for {
		select {
		case <-ctx.Done():
			r.shutdown()
			rd.Close()
			readerWG.Wait()
			r.stopDump()
			r.k.Close()
			return nil
		case <-tick.C:
			n++
			r.onTick(n)
		case req := <-r.manualCh:
			req.resp <- r.handleTrigger(r.trg.Manual(req.note))
		case pr := <-r.persistDone:
			r.finishPersist(pr)
		}
	}
}

func (r *Recorder) readLoop(rd *ringbuf.Reader) {
	var rec ringbuf.Record
	for {
		if err := rd.ReadInto(&rec); err != nil {
			if errors.Is(err, ringbuf.ErrClosed) {
				return
			}
			continue
		}
		raw := rec.RawSample
		if len(raw) != event.RecordSize {
			r.malformed.Add(1)
			continue
		}
		r.received.Add(1)
		if r.dumpCh != nil {
			b := make([]byte, event.RecordSize) // baseline mode: per-event copy by design
			copy(b, raw)
			select {
			case r.dumpCh <- b:
			default:
				r.queueDropped.Add(1)
			}
			continue
		}
		r.buf.Append(raw, event.Record(raw).Ts())
	}
}

func (r *Recorder) onTick(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mode, _ := r.modeConfig()
	scan := r.state == Capturing || n%2 == 0
	s, ok := r.smp.Tick(mode, scan)
	now := event.MonoNow()
	r.buf.Trim(now)
	if !ok {
		return
	}
	r.governor(s)
	if r.cfg.ContinuousDump == "" && !r.cfg.DisableTriggers {
		for _, t := range r.trg.Evaluate(s) {
			r.handleTriggerLocked(t)
		}
	}
	switch r.state {
	case Capturing:
		if full, _ := r.buf.PostFull(); full {
			r.endCapture("post_buffer_budget_reached")
		} else if now >= r.inc.deadline {
			r.endCapture("capture_duration_elapsed")
		}
	case Cooldown:
		if now >= r.cooldownUntil {
			r.setState(Normal)
		}
	}
}

func (r *Recorder) governor(s sampler.Sample) {
	var emitted, lost uint64
	for _, d := range s.Sources {
		emitted += d.Emitted
		lost += d.Lost
	}
	if r.cfg.ContinuousDump != "" {
		return
	}
	limit := r.cfg.Policy.MaxEventsPerSecNormal
	if r.state == Capturing {
		limit = r.cfg.Policy.MaxEventsPerSecIncident
	}
	rate := float64(emitted) / max(s.IntervalSec, 0.001)
	if (lost > 0 || rate > float64(limit)) && r.govLevel < 8 {
		r.govLevel++
		r.lowTicks = 0
		reason := fmt.Sprintf("emitted %.0f ev/s > budget %d", rate, limit)
		if lost > 0 {
			reason = fmt.Sprintf("kernel ring buffer lost %d events", lost)
		}
		r.addAdaptation(reason)
		return
	}
	if r.govLevel > 0 && rate < float64(limit)/4 {
		r.lowTicks++
		if r.lowTicks >= 10 {
			r.govLevel--
			r.lowTicks = 0
			r.addAdaptation(fmt.Sprintf("load fell to %.0f ev/s; relaxing one level", rate))
		}
	} else {
		r.lowTicks = 0
	}
}

func (r *Recorder) addAdaptation(reason string) {
	cp := event.Observe()
	r.adaptations = append(r.adaptations, Adaptation{TsMonoNs: cp.MonoNs, TsWall: cp.Wall.UTC().Format(time.RFC3339Nano), Level: r.govLevel, Reason: reason})
	if len(r.adaptations) > 1000 {
		r.adaptations = r.adaptations[len(r.adaptations)-1000:]
	}
	if err := r.applyConfig(); err != nil {
		r.log.Error("apply config", "err", err)
	}
	r.log.Info("governor", "level", r.govLevel, "reason", reason)
}

func (r *Recorder) setState(s State) {
	r.log.Info("state", "from", r.state, "to", s)
	r.state = s
}

// ManualTrigger requests an operator-initiated incident.
func (r *Recorder) ManualTrigger(note string) ManualResult {
	resp := make(chan ManualResult, 1)
	select {
	case r.manualCh <- manualReq{note: note, resp: resp}:
		return <-resp
	case <-time.After(5 * time.Second):
		return ManualResult{Reason: "recorder loop not responding"}
	}
}

func (r *Recorder) handleTrigger(t trigger.Trigger) ManualResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handleTriggerLocked(t)
}

func (r *Recorder) handleTriggerLocked(t trigger.Trigger) ManualResult {
	r.trigCounts[t.Type]++
	res := ManualResult{TriggerID: t.ID}
	if r.cfg.ContinuousDump != "" {
		res.Reason = "continuous baseline mode does not create incidents"
		return res
	}
	switch r.state {
	case Normal:
		r.startIncident(t)
		res.Accepted, res.IncidentID = true, r.inc.id
	case Capturing, Triggered:
		r.inc.related = append(r.inc.related, t)
		res.IncidentID = r.inc.id
		res.Reason = "incident already capturing on this node; recorded as related signal"
	case Persisting:
		r.inc.late = append(r.inc.late, t)
		res.IncidentID = r.inc.id
		res.Reason = "incident is being persisted; recorded as late related signal"
	case Cooldown:
		r.appendLate(r.lastDir, t)
		res.Reason = "node is in cooldown; recorded as late related signal of the previous incident"
	}
	r.log.Info("trigger", "type", t.Type, "observed", t.Observed, "threshold", t.Threshold, "accepted", res.Accepted, "reason", res.Reason)
	return res
}

func (r *Recorder) startIncident(t trigger.Trigger) {
	r.setState(Triggered)
	since := t.TsMonoNs - min(t.TsMonoNs, 5e9)
	t.Scope = trigger.ComputeScope(t.Type, func(fn func(event.Record)) {
		r.buf.Recent(since, func(b []byte) {
			if rec := event.Record(b); rec.Ts() >= since {
				fn(rec)
			}
		})
	})
	rollStats := r.buf.Stats()
	snap := r.buf.Freeze() // ownership transfer: new events cannot overwrite it
	now := event.MonoNow()
	inc := &incident{id: trigger.NewID(), trig: t, pre: snap, freezeMono: now, category: Category(t.Type),
		deadline: now + uint64(r.cfg.Policy.CaptureDuration.Duration), rollAtFreeze: rollStats, adaptStart: len(r.adaptations)}
	inc.record = &IncidentRecord{ID: inc.id, TriggerType: t.Type, TriggerWall: t.TsWall, State: "capturing"}
	r.history = append(r.history, inc.record)
	if len(r.history) > 100 {
		r.history = r.history[1:]
	}
	r.inc = inc
	r.incidentsTotal.Add(1)
	r.setState(Capturing)
	if err := r.applyConfig(); err != nil {
		r.log.Error("apply incident config", "err", err)
	}
	r.log.Info("incident started", "id", inc.id, "trigger", t.Type, "pre_events", snap.Events,
		"pre_seconds", float64(snap.LastTs-snap.FirstTs)/1e9, "category", inc.category)
}

type CaptureStats struct {
	IncidentID         string                         `json:"incident_id"`
	EndReason          string                         `json:"end_reason"`
	CaptureSeconds     float64                        `json:"capture_seconds"`
	RollingAtFreeze    rolling.Stats                  `json:"rolling_at_freeze"`
	RollingAtEnd       rolling.Stats                  `json:"rolling_at_end"`
	KernelWindowDeltas map[string]sampler.SourceDelta `json:"kernel_window_deltas"`
	KernelAnomalies    map[string]uint64              `json:"kernel_anomalies_cumulative"`
	UserspaceReceived  uint64                         `json:"userspace_received_cumulative"`
	UserspaceMalformed uint64                         `json:"userspace_malformed_cumulative"`
	GovernorLevelEnd   int                            `json:"governor_level_at_end"`
	Adaptations        []Adaptation                   `json:"adaptations_during_incident"`
	KernelPolicy       map[string]kbpf.Config         `json:"kernel_policy_applied"`
	MapMemoryBytes     map[string]uint64              `json:"bpf_map_memlock_bytes"`
	AgentRSSBytes      uint64                         `json:"agent_rss_bytes"`
	AgentCPUSeconds    float64                        `json:"agent_cpu_seconds_cumulative"`
	AttachedHooks      []string                       `json:"attached_hooks"`
	FailedHooks        map[string]string              `json:"failed_hooks"`
}

func (r *Recorder) endCapture(reason string) {
	inc := r.inc
	inc.post = r.buf.EndCapture()
	end := event.MonoNow()
	r.setState(Persisting)
	if err := r.applyConfig(); err != nil {
		r.log.Error("restore normal config", "err", err)
	}
	inc.record.State = "persisting"
	inc.record.CaptureSeconds = float64(end-inc.freezeMono) / 1e9
	r.lastCaptureSec.Store(inc.record.CaptureSeconds)

	from := inc.freezeMono - min(inc.freezeMono, uint64(r.cfg.Rolling.Retention))
	if inc.pre.FirstTs != 0 && inc.pre.FirstTs < from {
		from = inc.pre.FirstTs
	}
	samples := r.smp.Range(from, end+1)
	deltas := map[string]sampler.SourceDelta{}
	var loss bundle.Loss
	loss.KernelLost, loss.KernelFiltered, loss.KernelSampledOut = map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
	evFrom := inc.pre.FirstTs
	if evFrom == 0 {
		evFrom = inc.freezeMono
	}
	for _, s := range samples {
		if s.TsMonoNs+uint64(s.IntervalSec*1e9) < evFrom { // only intervals overlapping the event windows
			continue
		}
		for name, d := range s.Sources {
			x := deltas[name]
			x.Seen += d.Seen
			x.Filtered += d.Filtered
			x.SampledOut += d.SampledOut
			x.Emitted += d.Emitted
			x.Lost += d.Lost
			deltas[name] = x
		}
	}
	for n, d := range deltas {
		loss.KernelLost[n], loss.KernelFiltered[n], loss.KernelSampledOut[n] = d.Lost, d.Filtered, d.SampledOut
	}
	rollEnd := r.buf.Stats()
	loss.UserspaceDropped = rollEnd.DroppedNoChunk - inc.rollAtFreeze.DroppedNoChunk
	loss.PostBudgetDropped = rollEnd.PostDropped - inc.rollAtFreeze.PostDropped
	loss.EvictedBeforeFreeze = inc.rollAtFreeze.EvictedEvents
	loss.Notes = []string{
		"kernel counters are summed over per-second samples overlapping the event windows (+-1s granularity)",
		"history_evicted_before_freeze is cumulative since agent start: normal ageing of the ring; the pre window starts at the oldest kept event",
		"filtered/sampled_out are intentional policy decisions, not failures",
	}
	if reason == "post_buffer_budget_reached" {
		loss.Notes = append(loss.Notes, "capture ended early because the post-incident buffer budget was reached")
	}
	st := r.smp.LastStats
	self := sysinfo.ReadSelf()
	kp := map[string]kbpf.Config{"normal": r.cfg.Policy.Kernel(r.cfg.Policy.Normal, 0)}
	if mc, ok := r.cfg.Policy.Incident[inc.category]; ok {
		kp["incident:"+inc.category] = r.cfg.Policy.Kernel(mc, 0)
	}
	cs := CaptureStats{
		IncidentID: inc.id, EndReason: reason, CaptureSeconds: inc.record.CaptureSeconds,
		RollingAtFreeze: inc.rollAtFreeze, RollingAtEnd: rollEnd, KernelWindowDeltas: deltas,
		KernelAnomalies:   map[string]uint64{"sched_delay_over_10s_discarded": st[kbpf.StSchedAnomaly], "block_complete_without_issue": st[kbpf.StBlockNoIssue]},
		UserspaceReceived: r.received.Load(), UserspaceMalformed: r.malformed.Load(), GovernorLevelEnd: r.govLevel,
		Adaptations: append([]Adaptation{}, r.adaptations[min(inc.adaptStart, len(r.adaptations)):]...),
		KernelPolicy: kp, MapMemoryBytes: r.k.MapMemory(), AgentRSSBytes: self.RSSBytes, AgentCPUSeconds: self.CPUSeconds,
		AttachedHooks: r.attached, FailedHooks: r.attachFailed,
	}
	in := bundle.Input{
		ID: inc.id, DataOrigin: bundle.OriginLive, Node: r.node, AgentVersion: r.cfg.AgentVersion,
		Trigger: inc.trig, Related: inc.related, Pre: inc.pre, Post: inc.post,
		FreezeMono: inc.freezeMono, EndMono: end, EndReason: reason, Samples: samples,
		Clock: r.clock.Snapshot(from, end+1), Policy: map[string]any{"capture": r.cfg.Policy, "category": inc.category, "kernel": kp},
		CaptureStats: cs, Loss: loss,
	}
	lim := r.cfg.Limits
	go func() {
		t0 := time.Now()
		dir, man, err := bundle.Write(lim, in, func(d string) (any, string, error) {
			res, err := analysis.Dir(d)
			return res, res.Verdict, err
		})
		var bytes int64
		for _, f := range man.Files {
			bytes += f.Bytes
		}
		r.persistDone <- persistResult{inc: inc, dir: dir, man: man, err: err, dur: time.Since(t0), bytes: bytes}
	}()
}

func (r *Recorder) finishPersist(pr persistResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf.Release(pr.inc.pre)
	r.buf.Release(pr.inc.post)
	rec := pr.inc.record
	rec.PersistSeconds = pr.dur.Seconds()
	rec.Dir = pr.dir
	rec.BundleBytes = pr.bytes
	r.lastPersistSec.Store(rec.PersistSeconds)
	r.lastBundleBytes.Store(pr.bytes)
	switch {
	case errors.Is(pr.err, bundle.ErrLowDisk):
		rec.State, rec.Error = "skipped_low_disk", pr.err.Error()
		r.persistFailures.Add(1)
	case pr.err != nil:
		rec.State, rec.Error = "failed", pr.err.Error()
		r.persistFailures.Add(1)
	default:
		rec.State = "persisted"
	}
	r.log.Info("incident persisted", "id", rec.ID, "state", rec.State, "dir", pr.dir, "bytes", pr.bytes, "seconds", rec.PersistSeconds, "err", pr.err)
	if pr.dir != "" {
		r.lastDir = pr.dir
		for _, t := range pr.inc.late {
			r.appendLate(pr.dir, t)
		}
	}
	r.inc = nil
	r.cooldownUntil = event.MonoNow() + uint64(r.cfg.Policy.Cooldown.Duration)
	r.setState(Cooldown)
}

// appendLate records signals that arrived after the bundle was sealed. The
// file is outside the manifest checksums by design (bundle stays immutable).
func (r *Recorder) appendLate(dir string, t trigger.Trigger) {
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "late-signals.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(t)
}

func (r *Recorder) shutdown() {
	r.mu.Lock()
	capturing := r.state == Capturing
	if capturing {
		r.endCapture("agent_shutdown")
	}
	persisting := r.state == Persisting
	r.mu.Unlock()
	if persisting {
		select {
		case pr := <-r.persistDone:
			r.finishPersist(pr)
		case <-time.After(60 * time.Second):
			r.log.Error("persist did not finish before shutdown; bundle will be marked incomplete on next start")
		}
	}
}

// ---------------------------------------------------------------- continuous baseline

func (r *Recorder) startDump() error {
	f, err := os.Create(r.cfg.ContinuousDump)
	if err != nil {
		return err
	}
	r.dumpCh = make(chan []byte, 65536)
	r.dumpWG.Add(1)
	go func() {
		defer r.dumpWG.Done()
		defer f.Close()
		gz, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
		bw := bufio.NewWriterSize(gz, 1<<20)
		enc := json.NewEncoder(bw)
		var seq uint64
		lastPair := time.Now()
		cv := event.NewConverter([]event.ClockPair{event.Observe()})
		for b := range r.dumpCh {
			if time.Since(lastPair) > time.Second {
				cv = event.NewConverter([]event.ClockPair{event.Observe()})
				lastPair = time.Now()
			}
			rec := event.Record(b)
			_ = enc.Encode(event.Decode(rec, seq, cv.WallString(rec.Ts())))
			seq++
			r.dumpWritten.Add(1)
		}
		bw.Flush()
		gz.Close()
	}()
	return nil
}

func (r *Recorder) stopDump() {
	if r.dumpCh != nil {
		close(r.dumpCh)
		r.dumpWG.Wait()
	}
}

// Samples returns the most recent n per-second samples (live view).
func (r *Recorder) Samples(n int) []sampler.Sample {
	now := event.MonoNow()
	return r.smp.Range(now-min(now, uint64(n)*1e9), now+1)
}

// ---------------------------------------------------------------- status

type Status struct {
	State          State             `json:"state"`
	Mode           string            `json:"mode"`
	IncidentID     string            `json:"incident_id,omitempty"`
	GovernorLevel  int               `json:"governor_level"`
	UptimeSeconds  float64           `json:"uptime_seconds"`
	Node           sysinfo.NodeInfo  `json:"node"`
	Rolling        rolling.Stats     `json:"rolling"`
	OldestAgeSec   float64           `json:"oldest_event_age_seconds"`
	LastSample     *sampler.Sample   `json:"last_sample,omitempty"`
	History        []IncidentRecord  `json:"incidents"`
	Adaptations    []Adaptation      `json:"recent_adaptations"`
	TriggerCounts  map[string]uint64 `json:"trigger_counts"`
	AttachedHooks  []string          `json:"attached_hooks"`
	FailedHooks    map[string]string `json:"failed_hooks"`
	MapMemory      map[string]uint64 `json:"bpf_map_memlock_bytes"`
	Received       uint64            `json:"userspace_events_received"`
	QueueDropped   uint64            `json:"userspace_queue_dropped"`
	Policy         Policy            `json:"policy"`
	TriggerRules   []trigger.RuleStatus `json:"trigger_rules"`
	SchedBackend   string            `json:"sched_backend"`
	SchedBackendNote string          `json:"sched_backend_note,omitempty"`
}

func (r *Recorder) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	mode, _ := r.modeConfig()
	s := Status{State: r.state, Mode: mode, GovernorLevel: r.govLevel, Node: r.node, Rolling: r.buf.Stats(),
		TriggerCounts: map[string]uint64{}, AttachedHooks: r.attached, FailedHooks: r.attachFailed,
		SchedBackend: r.k.Backend, SchedBackendNote: r.k.BackendNote,
		MapMemory: r.k.MapMemory(), Received: r.received.Load(), QueueDropped: r.queueDropped.Load(), Policy: r.cfg.Policy,
		TriggerRules: r.trg.Status()}
	now := event.MonoNow()
	s.UptimeSeconds = float64(now-r.startMono) / 1e9
	if s.Rolling.OldestTs > 0 && now > s.Rolling.OldestTs {
		s.OldestAgeSec = float64(now-s.Rolling.OldestTs) / 1e9
	}
	if r.inc != nil {
		s.IncidentID = r.inc.id
	}
	if ls, ok := r.smp.Last(); ok {
		s.LastSample = &ls
	}
	for i := len(r.history) - 1; i >= 0; i-- {
		s.History = append(s.History, *r.history[i])
	}
	n := len(r.adaptations)
	s.Adaptations = append([]Adaptation{}, r.adaptations[max(0, n-20):]...)
	for k, v := range r.trigCounts {
		s.TriggerCounts[k] = v
	}
	return s
}
