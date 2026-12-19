package tracejoin

import (
	"sort"

	"rewind/internal/event"
)

// Kernel is what the node's kernel evidence says about one span's time.
type Kernel struct {
	// CPUWaitNs: time the span's process (or thread) was runnable but
	// waiting for a CPU (sched events: run-queue delay), overlapping the span
	CPUWaitNs int64 `json:"cpu_wait_ns"`
	// BlockWaitNs: block I/O issued by the process, in flight during the span
	BlockWaitNs int64 `json:"block_io_ns"`
	SchedEvents int   `json:"sched_events"`
	BlockIOs    int   `json:"block_ios"`
	// IOSleepNs: time the thread slept uninterruptibly during the span
	// (io_sleep events: only for processes the agent traces). Includes I/O
	// that others issued for it (journal commit for an fsync), which
	// BlockWaitNs misses; the two overlap, so I/O wait = max of them.
	IOSleepNs int64 `json:"io_sleep_ns,omitempty"`
	IOSleeps  int   `json:"io_sleeps,omitempty"`
	// Precision: thread (span has thread.id), process (process.pid only:
	// every request the process serves at the time shares these waits), none
	// (no pid, or the span came from another host)
	Precision string `json:"precision"`
	// Explained: (cpu wait + I/O wait) / span duration, capped at 1. Waits
	// overlap (several threads, parallel I/O), so per process this is an
	// upper bound, not a breakdown.
	Explained float64 `json:"explained"`
	// Dominant: cpu_wait | block_io | none (kernel waits < MinExplained of the span)
	Dominant string `json:"dominant"`
	Note     string `json:"note,omitempty"`
}

// IOWaitNs: the span's I/O wait, block I/O and uninterruptible sleep
// overlapping (the thread sleeps while its own request is in flight).
func (k Kernel) IOWaitNs() int64 { return max(k.BlockWaitNs, k.IOSleepNs) }

// kernelPID: the pid kernel events carry for this span's process. Without
// a resolved HostPID the span's own pid is used (same pid namespace).
func (s Span) KernelPID() uint32 {
	if s.HostPID != 0 {
		return s.HostPID
	}
	if s.PIDNote != "" { // resolution was attempted and failed
		return 0
	}
	return s.PID
}

// kernelTID: the tid kernel events carry for the span's thread.id, 0 if it
// cannot be known (namespaced tid that the process table did not map).
func (s Span) KernelTID() uint32 {
	switch {
	case s.HostTID != 0:
		return s.HostTID
	case s.HostPID == 0 || s.HostPID == s.PID:
		return s.TID
	}
	return 0
}

// MinExplained: below this share of the span, the kernel evidence does not
// explain the span (the time went to the application itself, locks, remote
// calls, or waits under the event threshold).
const MinExplained = 0.05

type Joined struct {
	Span
	Kernel Kernel `json:"kernel"`
}

// Join attributes kernel events to spans. each iterates the events (any
// order); wall converts an event's monotonic timestamp to unix ns. host is
// this node's hostname: spans that name another host are not joined.
//
// Only events REWIND keeps are seen: in normal mode sched waits >= 5 ms and
// block I/O >= 10 ms plus a 1-in-N sample of the rest (policy), so shorter
// waits are missing and the result is a lower bound.
func Join(spans []Span, host string, each func(func(event.Record)), wall func(mono uint64) int64) []Joined {
	out := make([]Joined, len(spans))
	byPID := map[uint32][]int{}
	maxDur := map[uint32]int64{}
	tids := make([]uint32, len(spans))
	for i, sp := range spans {
		out[i] = Joined{Span: sp}
		k := &out[i].Kernel
		pid := sp.KernelPID()
		switch {
		case sp.Host != "" && host != "" && sp.Host != host:
			k.Precision, k.Note = "none", "span from another host"
			continue
		case pid == 0:
			k.Precision, k.Note = "none", "no process.pid, or it could not be mapped to a kernel pid: "+sp.PIDNote
			continue
		case sp.TID != 0 && sp.KernelTID() != 0:
			k.Precision, tids[i] = "thread", sp.KernelTID()
		case sp.TID != 0:
			k.Precision, k.Note = "process", "thread.id is in the app's pid namespace and cannot be mapped to a kernel tid: joined per process"
		default:
			k.Precision = "process"
		}
		byPID[pid] = append(byPID[pid], i)
		maxDur[pid] = max(maxDur[pid], sp.DurationNs())
	}
	for pid, idx := range byPID {
		sort.Slice(idx, func(a, b int) bool { return spans[idx[a]].StartNs < spans[idx[b]].StartNs })
		byPID[pid] = idx
	}
	if len(byPID) > 0 {
		each(func(r event.Record) {
			idx, ok := byPID[r.PID()]
			if !ok {
				return
			}
			var length int64
			switch r.Type() {
			case event.TypeSched, event.TypeIOSleep:
				length = int64(r.SchedDelayNs())
			case event.TypeBlock:
				length = int64(r.BlockLatencyNs())
			default:
				return
			}
			end := wall(r.Ts())
			start := end - length
			// candidates: spans that start before the wait ends and could
			// still be running when it starts
			lo := sort.Search(len(idx), func(k int) bool { return spans[idx[k]].StartNs >= start-maxDur[r.PID()] })
			for k := lo; k < len(idx) && spans[idx[k]].StartNs <= end; k++ {
				j := idx[k]
				sp := spans[j]
				if tids[j] != 0 && tids[j] != r.TID() {
					continue
				}
				if sp.Waits != nil && r.Type() != event.TypeBlock {
					continue // counted from the wait ring
				}
				ov := min(end, sp.EndNs) - max(start, sp.StartNs)
				if ov <= 0 {
					continue
				}
				switch r.Type() {
				case event.TypeSched:
					out[j].Kernel.CPUWaitNs += ov
					out[j].Kernel.SchedEvents++
				case event.TypeIOSleep:
					out[j].Kernel.IOSleepNs += ov
					out[j].Kernel.IOSleeps++
				default:
					out[j].Kernel.BlockWaitNs += ov
					out[j].Kernel.BlockIOs++
				}
			}
		})
	}
	for i := range out {
		k := &out[i].Kernel
		if w := out[i].Waits; w != nil && k.Precision != "none" {
			k.CPUWaitNs, k.SchedEvents = w.CPUWaitNs, w.RunQWaits
			k.IOSleepNs, k.IOSleeps = w.IOSleepNs, w.IOSleeps
		}
		if k.Precision == "none" {
			k.Dominant = "none"
			continue
		}
		d := out[i].DurationNs()
		io := k.IOWaitNs()
		if d > 0 {
			k.Explained = min(1, float64(k.CPUWaitNs+io)/float64(d))
		}
		switch {
		case k.Explained < MinExplained:
			k.Dominant = "none"
		case k.CPUWaitNs >= io:
			k.Dominant = "cpu_wait"
		default:
			k.Dominant = "block_io"
		}
	}
	return out
}

// Records adapts event slices to Join's iterator.
func Records(sets ...[]event.Record) func(func(event.Record)) {
	return func(fn func(event.Record)) {
		for _, s := range sets {
			for _, r := range s {
				fn(r)
			}
		}
	}
}

// Summary for a set of joined spans (the bundle's traces.json header).
type Summary struct {
	Spans      int            `json:"spans"`
	Joined     int            `json:"joined"` // precision thread or process
	ByDominant map[string]int `json:"by_dominant"`
	Note       string         `json:"note"`
}

func Summarize(j []Joined) Summary {
	s := Summary{Spans: len(j), ByDominant: map[string]int{},
		Note: "kernel waits overlapping each span, from the events REWIND kept (thresholded: a lower bound, except for processes traced with trace_waits: run-queue waits >= 50 us and uninterruptible sleeps). precision=process means all concurrent requests of the process share the waits"}
	for _, x := range j {
		if x.Kernel.Precision != "none" {
			s.Joined++
		}
		s.ByDominant[x.Kernel.Dominant]++
	}
	return s
}

// Proc is one process of the node's process table (a state keyframe).
// Threads maps the process's thread ids as it sees them to the kernel's.
type Proc struct {
	NSPID, HostPID uint32
	Comm           string
	Threads        map[uint32]uint32
}

// ResolvePIDs maps each span's process.pid (as the app sees it, in its own
// pid namespace) to the kernel's pid using the latest process table, which
// records both (BPF task iterator). A pid that several processes share is
// narrowed by process.executable.name; still ambiguous or not found, the
// span is not joined and PIDNote says why. procs == nil (no process table):
// pids are used as they are.
func ResolvePIDs(spans []Span, procs []Proc) {
	if procs == nil {
		return
	}
	by := map[uint32][]Proc{}
	for _, p := range procs {
		by[p.NSPID] = append(by[p.NSPID], p)
	}
	for i := range spans {
		sp := &spans[i]
		if sp.PID == 0 {
			continue
		}
		c := by[sp.PID]
		if len(c) > 1 && sp.Exe != "" {
			var f []Proc
			for _, p := range c {
				if p.Comm == sp.Exe || (len(sp.Exe) > 15 && p.Comm == sp.Exe[:15]) {
					f = append(f, p)
				}
			}
			c = f
		}
		switch len(c) {
		case 1:
			sp.HostPID = c[0].HostPID
			if sp.HostPID != sp.PID {
				sp.PIDNote = "namespaced pid mapped to kernel pid"
			}
			if sp.TID != 0 {
				sp.HostTID = c[0].Threads[sp.TID] // 0: thread not (yet) in the table
			}
		case 0:
			sp.PIDNote = "pid not in the process table"
		default:
			sp.PIDNote = "pid shared by several processes (set process.executable.name)"
		}
	}
}
