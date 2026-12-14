package capture

import (
	"github.com/prometheus/client_golang/prometheus"

	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/sysinfo"
)

// Observer observability. Values are computed at scrape time from the
// recorder's own counters. No PID / connection labels (bounded cardinality).
type collector struct{ r *Recorder }

func d(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("rewind_"+name, help, labels, nil)
}

var (
	descSeen            = d("kernel_events_seen_total", "Measurements produced by eBPF programs.", "source")
	descFiltered        = d("kernel_events_filtered_total", "Measurements dropped by capture policy (threshold/focus).", "source")
	descSampledOut      = d("kernel_events_sampled_out_total", "Below-threshold measurements dropped by intentional sampling.", "source")
	descEmitted         = d("kernel_events_emitted_total", "Events submitted to the BPF ring buffer.", "source")
	descLost            = d("kernel_events_lost_total", "Events lost because the BPF ring buffer reservation failed.", "source")
	descRecv            = d("userspace_events_received_total", "Events read from the ring buffer by the agent.")
	descQDrop           = d("userspace_queue_dropped_total", "Events dropped by a bounded user-space queue (continuous baseline mode only; the recorder path has no queue).")
	descEvicted         = d("history_events_evicted_total", "Events removed from the rolling buffer by normal ageing.", "reason")
	descUDrop           = d("userspace_buffer_dropped_total", "Events dropped because no buffer chunk was available or the post budget was exhausted.", "reason")
	descRollBytes       = d("rolling_buffer_bytes", "Bytes of history currently held in the rolling ring.")
	descSnapBytes       = d("snapshot_buffer_bytes", "Bytes of chunks owned by incident snapshots (pre + post).")
	descAllocBytes      = d("buffer_allocated_bytes", "Chunk memory allocated so far (bounded by the budget).")
	descOldest          = d("oldest_event_age_seconds", "Age of the oldest event in the rolling ring.")
	descCapDur          = d("incident_capture_duration_seconds", "Duration of the last incident capture.")
	descPersistDur      = d("incident_persist_duration_seconds", "Duration of the last bundle persist.")
	descBundle          = d("incident_bundle_bytes", "Size of the last persisted bundle.")
	descIncidents       = d("incidents_total", "Incidents started.")
	descPersistErr      = d("incident_persist_failures_total", "Bundles that failed or were skipped (e.g. low disk).")
	descTriggers        = d("triggers_total", "Triggers fired (including those folded into an existing incident).", "type")
	descState           = d("recorder_state", "1 for the current recorder state.", "state")
	descGov             = d("governor_level", "Capture coarsening level applied by the overhead governor (0 = policy as configured).")
	descCPU             = d("agent_cpu_seconds_total", "CPU time consumed by the agent process.")
	descRSS             = d("agent_resident_memory_bytes", "Resident memory of the agent process (excludes kernel BPF memory).")
	descMapMem          = d("bpf_map_memlock_bytes", "Kernel memory charged to each BPF map (not part of agent RSS).", "map")
	descDump            = d("continuous_dump_events_total", "Events written by the continuous baseline dumper.")
	descCollectionReady = d("collection_ready", "1 when the last enabled state collectors succeeded.")
	descCollectionError = d("collection_error", "1 when an enabled state collector last failed.", "component")
	descSamplerErr      = d("sampler_read_errors_total", "procfs reads the per-second sampler could not complete; the signal is invalid for that tick.", "source")
)

func (c collector) Describe(ch chan<- *prometheus.Desc) {
	for _, x := range []*prometheus.Desc{descSeen, descFiltered, descSampledOut, descEmitted, descLost, descRecv, descQDrop,
		descEvicted, descUDrop, descRollBytes, descSnapBytes, descAllocBytes, descOldest, descCapDur, descPersistDur, descBundle,
		descIncidents, descPersistErr, descTriggers, descState, descGov, descCPU, descRSS, descMapMem, descDump, descCollectionReady, descCollectionError, descSamplerErr} {
		ch <- x
	}
}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	r := c.r
	cnt := func(desc *prometheus.Desc, v float64, l ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue, v, l...)
	}
	gauge := func(desc *prometheus.Desc, v float64, l ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v, l...)
	}
	st, err := r.k.ReadStats()
	if err == nil {
		for src := 0; src < kbpf.SrcMax; src++ {
			n := kbpf.SrcNames[src]
			cnt(descSeen, float64(st.Get(src, kbpf.StSeen)), n)
			cnt(descFiltered, float64(st.Get(src, kbpf.StFiltered)), n)
			cnt(descSampledOut, float64(st.Get(src, kbpf.StSampledOut)), n)
			cnt(descEmitted, float64(st.Get(src, kbpf.StEmitted)), n)
			cnt(descLost, float64(st.Get(src, kbpf.StLost)), n)
		}
	}
	cnt(descRecv, float64(r.received.Load()))
	cnt(descQDrop, float64(r.queueDropped.Load()))
	cnt(descDump, float64(r.dumpWritten.Load()))
	rs := r.buf.Stats()
	cnt(descEvicted, float64(rs.EvictedByAge), "age")
	cnt(descEvicted, float64(rs.EvictedByBudget), "budget")
	cnt(descUDrop, float64(rs.DroppedNoChunk), "no_chunk")
	cnt(descUDrop, float64(rs.PostDropped), "post_budget")
	gauge(descRollBytes, float64(rs.RingBytes))
	gauge(descSnapBytes, float64(rs.OwnedBytes+rs.PostBytes))
	gauge(descAllocBytes, float64(rs.AllocatedBytes))
	age := 0.0
	if now := event.MonoNow(); rs.OldestTs > 0 && now > rs.OldestTs {
		age = float64(now-rs.OldestTs) / 1e9
	}
	gauge(descOldest, age)
	gauge(descCapDur, r.lastCaptureSec.Load().(float64))
	gauge(descPersistDur, r.lastPersistSec.Load().(float64))
	gauge(descBundle, float64(r.lastBundleBytes.Load()))
	cnt(descIncidents, float64(r.incidentsTotal.Load()))
	cnt(descPersistErr, float64(r.persistFailures.Load()))
	r.mu.Lock()
	for t, v := range r.trigCounts {
		cnt(descTriggers, float64(v), t)
	}
	for _, s := range States {
		v := 0.0
		if s == r.state {
			v = 1
		}
		gauge(descState, v, string(s))
	}
	gauge(descGov, float64(r.govLevel))
	r.mu.Unlock()
	ready := 0.0
	if h := r.Readiness(); h != nil {
		if h.Ready {
			ready = 1
		}
		for name := range h.Backends {
			failed := 0.0
			if _, ok := h.Errors[name]; ok {
				failed = 1
			}
			gauge(descCollectionError, failed, name)
		}
	}
	gauge(descCollectionReady, ready)
	for src, v := range r.smp.ReadErrors() {
		cnt(descSamplerErr, float64(v), src)
	}
	self := sysinfo.ReadSelf()
	cnt(descCPU, self.CPUSeconds)
	gauge(descRSS, float64(self.RSSBytes))
	for m, v := range r.k.MapMemory() {
		gauge(descMapMem, float64(v), m)
	}
}

func (r *Recorder) Collector() prometheus.Collector { return collector{r} }
