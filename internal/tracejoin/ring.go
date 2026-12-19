package tracejoin

// Waits of one span summed in the agent from its thread's wait ring, kept
// in the kernel (trace_waits, ring mode): the kernel does not send these
// waits as events, the agent reads the ring once per span batch.
type Waits struct {
	CPUWaitNs int64 `json:"cpu_wait_ns"`
	IOSleepNs int64 `json:"io_sleep_ns"`
	RunQWaits int   `json:"runq_waits"`
	IOSleeps  int   `json:"io_sleeps"`
	// Truncated: the ring had already overwritten waits from the span's
	// start (more waits than the ring holds since then): a lower bound.
	Truncated bool `json:"truncated,omitempty"`
	// Threads: rings summed (1 for a thread span; every thread of the
	// process for a process span)
	Threads int `json:"threads"`
}

// RingWait is one wait of a ring, in monotonic ns.
type RingWait struct {
	EndMono uint64
	LenNs   uint32
	Kind    uint32 // 1 run queue, 2 iowait sleep, 3 other uninterruptible sleep
}

// Ring: a thread's waits, oldest first. Full: the ring has wrapped, so
// waits before Ring[0] were overwritten.
type Ring struct {
	Waits []RingWait
	Full  bool
}

// Add sums the waits of r that overlap [from, to] (monotonic ns) into w.
func (w *Waits) Add(r Ring, from, to uint64) {
	w.Threads++
	if r.Full && len(r.Waits) > 0 {
		first := r.Waits[0]
		if first.EndMono-uint64(first.LenNs) > from {
			w.Truncated = true
		}
	}
	for _, x := range r.Waits {
		end, start := x.EndMono, x.EndMono-uint64(x.LenNs)
		if end <= from || start >= to {
			continue
		}
		ov := int64(min(end, to) - max(start, from))
		if x.Kind == 1 {
			w.CPUWaitNs += ov
			w.RunQWaits++
		} else {
			w.IOSleepNs += ov
			w.IOSleeps++
		}
	}
}

// RingStats: how far back the per-thread wait rings reach. A span whose
// start is older than its thread's history comes out truncated, so
// HistoryMinS should stay above the apps' span export delay.
type RingStats struct {
	Threads int `json:"threads"`
	// Full: rings that have wrapped (older waits overwritten)
	Full int `json:"full"`
	// history of the wrapped rings: now - start of the oldest kept wait
	HistoryMinS    float64 `json:"history_min_s,omitempty"`
	HistoryMedianS float64 `json:"history_median_s,omitempty"`
}
