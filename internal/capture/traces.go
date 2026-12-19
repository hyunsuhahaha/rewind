package capture

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"time"

	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/tracejoin"
)

// Trace join (feature trace_ingest, docs/trace-join.md): spans come in over
// OTLP, are held for the event retention, and are joined with the kernel
// events of the same process and time. With trace_trigger a slow span
// freezes the evidence of its own lifetime, which is still in the ring
// because spans are exported after they end.

var ErrFeatureOff = errors.New("feature trace_ingest is off")

// applyFeatures: caller holds r.mu (effect).
func (r *Recorder) applyFeatures(c Controls) {
	on := c.Features[FeatureTraceIngest]
	if !on && r.traceOn.Load() {
		r.spans.Clear() // off frees the memory and forgets what was held
	}
	r.traceOn.Store(on)
	r.traceTrigOn.Store(on && c.Features[FeatureTraceTrigger])
	r.traceTrigNs.Store(int64(c.TraceTriggerMs) * int64(time.Millisecond))
	waits := on && c.Features[FeatureTraceWaits]
	if r.traceWaits.Swap(waits) && !waits {
		r.syncTraced(nil, time.Now()) // off: the kernel stops at once
	}
}

const (
	tracedIdle  = 60 * time.Second // a process that stopped sending spans is no longer traced
	tracedMinNs = 50_000           // waits shorter than this are noise even for a traced request
)

// syncTraced records the kernel pids of spans just received and pushes the
// set of traced processes to the kernel when it changed (new process, one
// idle for tracedIdle, or trace_waits turned off).
func (r *Recorder) syncTraced(spans []tracejoin.Span, now time.Time) {
	r.tracedMu.Lock()
	defer r.tracedMu.Unlock()
	if r.tracedSeen == nil {
		r.tracedSeen = map[uint32]time.Time{}
	}
	on := r.traceWaits.Load()
	if on {
		for i := range spans {
			if pid := spans[i].KernelPID(); pid != 0 && (spans[i].Host == "" || r.hostname == "" || spans[i].Host == r.hostname) {
				r.tracedSeen[pid] = now
			}
		}
	}
	var set []uint32
	for pid, t := range r.tracedSeen {
		if !on || now.Sub(t) > tracedIdle {
			delete(r.tracedSeen, pid)
			continue
		}
		set = append(set, pid)
	}
	slices.Sort(set)
	if len(set) > kbpf.TracedMax { // keep the most recent senders
		sort.Slice(set, func(a, b int) bool { return r.tracedSeen[set[a]].After(r.tracedSeen[set[b]]) })
		set = set[:kbpf.TracedMax]
		slices.Sort(set)
	}
	if slices.Equal(set, r.tracedSet) || r.k == nil {
		return
	}
	if err := r.k.SetTraced(set, tracedMinNs); err != nil {
		r.log.Warn("trace_waits: set traced processes", "err", err)
		return
	}
	r.tracedSet = set
	r.log.Info("trace_waits: traced processes", "pids", set)
}

func (r *Recorder) tracedPIDs() []uint32 {
	r.tracedMu.Lock()
	defer r.tracedMu.Unlock()
	return slices.Clone(r.tracedSet)
}

// IngestResult tells the OTLP handler what happened to a batch.
type IngestResult struct {
	Accepted  int    `json:"accepted"`
	Triggered string `json:"triggered,omitempty"` // incident id when a span froze the evidence
	TooLate   int    `json:"too_late,omitempty"`  // slow spans older than the retained history
}

// IngestSpans buffers spans; with trace_trigger it freezes the evidence for
// the slowest span over the threshold (one incident per batch at most; the
// recorder itself turns triggers during an incident into related signals).
func (r *Recorder) IngestSpans(spans []tracejoin.Span) (IngestResult, error) {
	if !r.traceOn.Load() {
		return IngestResult{}, ErrFeatureOff
	}
	tracejoin.ResolvePIDs(spans, r.procTable())
	if r.traceWaits.Load() {
		r.syncTraced(spans, time.Now())
	}
	r.spans.Add(spans)
	res := IngestResult{Accepted: len(spans)}
	if !r.traceTrigOn.Load() {
		return res, nil
	}
	thr := r.traceTrigNs.Load()
	now := time.Now().UnixNano()
	retention := int64(r.cfg.Rolling.Retention)
	var worst *tracejoin.Span
	for i := range spans {
		sp := &spans[i]
		if sp.DurationNs() < thr || (sp.Host != "" && r.hostname != "" && sp.Host != r.hostname) {
			continue
		}
		if retention > 0 && now-sp.StartNs > retention {
			res.TooLate++ // its start is no longer in the ring
			continue
		}
		if worst == nil || sp.DurationNs() > worst.DurationNs() {
			worst = sp
		}
	}
	if worst != nil {
		note := fmt.Sprintf("trace_slow trace=%s span=%s name=%q service=%s duration_ms=%d", worst.TraceID, worst.SpanID, worst.Name, worst.Service, worst.DurationNs()/1e6)
		mr := r.ManualTrigger(note)
		if mr.Accepted {
			res.Triggered = mr.IncidentID
		}
		r.log.Info("trace trigger", "trace", worst.TraceID, "duration_ms", worst.DurationNs()/1e6, "accepted", mr.Accepted, "incident", mr.IncidentID, "reason", mr.Reason)
	}
	return res, nil
}

// wallToMono maps a unix-ns time to the monotonic clock with a fresh pair
// (the history is 2 minutes long; NTP slew over that span is negligible).
func wallToMono(unixNs int64) uint64 {
	p := event.Observe()
	m := int64(p.MonoNs) + (unixNs - p.Wall.UnixNano())
	return uint64(max(m, 0))
}

// TraceKernel joins one trace (or, with an empty id, the slowest n spans)
// with the events still in the rolling buffer.
func (r *Recorder) TraceKernel(traceID string, n int) ([]tracejoin.Joined, error) {
	if !r.traceOn.Load() {
		return nil, ErrFeatureOff
	}
	var spans []tracejoin.Span
	if traceID != "" {
		spans = r.spans.Trace(traceID)
	} else {
		spans = r.spans.Slowest(n)
	}
	if len(spans) == 0 {
		return nil, nil
	}
	from := spans[0].StartNs
	for _, s := range spans {
		from = min(from, s.StartNs)
	}
	since := wallToMono(from) - min(wallToMono(from), 10e9) // events end after the wait; 10 s margin covers long waits
	p := event.Observe()
	wall := func(m uint64) int64 { return p.Wall.UnixNano() + int64(m) - int64(p.MonoNs) }
	return tracejoin.Join(spans, r.hostname, func(fn func(event.Record)) {
		r.buf.Recent(since, func(b []byte) { fn(event.Record(b)) })
	}, wall), nil
}

// TraceStats for /api/status.
func (r *Recorder) TraceStats() *tracejoin.StoreStats {
	if !r.traceOn.Load() {
		return nil
	}
	s := r.spans.Stats()
	s.TracedPIDs = r.tracedPIDs()
	return &s
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

// procTable: the latest keyframe's processes with both pid views, for
// mapping an app's own (namespaced) pid and thread ids to the kernel's. nil
// without keyframes, or under the procfs fallback (no namespaced ids): pids
// are then joined as reported.
func (r *Recorder) procTable() []tracejoin.Proc {
	r.mu.Lock()
	st := r.kfStore
	r.mu.Unlock()
	if st == nil {
		return nil
	}
	k := st.Latest()
	if k == nil || len(k.Processes) == 0 || k.Processes[0].HostPID == 0 {
		return nil
	}
	var tids map[uint32]map[uint32]uint32
	if p := r.kfTIDs.Load(); p != nil {
		tids = *p
	}
	out := make([]tracejoin.Proc, len(k.Processes))
	for i, p := range k.Processes {
		out[i] = tracejoin.Proc{NSPID: p.PID, HostPID: p.HostPID, Comm: p.Comm, Threads: tids[p.HostPID]}
	}
	return out
}
