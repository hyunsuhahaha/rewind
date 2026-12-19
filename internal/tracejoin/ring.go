package tracejoin

import "sort"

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

// Ring: a thread's waits, sorted by end time. Full: read straight from a
// kernel ring that has wrapped, so waits before Waits[0] were overwritten.
// Gaps: intervals (monotonic ns) whose waits were lost (the agent's copy
// fell behind the kernel ring, or dropped the oldest to stay bounded).
// MaxLen: longest wait in Waits (0: unknown, every wait is scanned).
type Ring struct {
	Waits  []RingWait
	Full   bool
	Gaps   []Gap
	MaxLen uint32
}

// Gap is [From, To] in monotonic ns.
type Gap struct{ From, To uint64 }

// Add sums the waits of r that overlap [from, to] (monotonic ns) into w.
func (w *Waits) Add(r Ring, from, to uint64) {
	w.Threads++
	if r.Full && len(r.Waits) > 0 {
		first := r.Waits[0]
		if first.EndMono-uint64(first.LenNs) > from {
			w.Truncated = true
		}
	}
	for _, g := range r.Gaps {
		if g.From < to && g.To > from {
			w.Truncated = true
		}
	}
	// waits are sorted by end: start at the first ending after from, stop
	// once even the longest wait would start after to
	lo := sort.Search(len(r.Waits), func(i int) bool { return r.Waits[i].EndMono > from })
	for _, x := range r.Waits[lo:] {
		end, start := x.EndMono, x.EndMono-uint64(x.LenNs)
		if r.MaxLen > 0 && end > to+uint64(r.MaxLen) {
			break
		}
		if start >= to {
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

// WaitStoreStats: the agent's copy of the wait rings (drained every
// second, kept for the event retention).
type WaitStoreStats struct {
	Threads int    `json:"threads"`
	Waits   int    `json:"waits"`
	Bytes   int    `json:"bytes"`
	Drains  uint64 `json:"drains"`
	// Lost: waits a kernel ring overwrote before they were copied (gaps)
	Lost uint64 `json:"lost"`
	// Dropped: oldest waits dropped by the per-thread cap (gaps)
	Dropped   uint64  `json:"dropped"`
	LastDrain float64 `json:"last_drain_us"`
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
