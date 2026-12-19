package tracejoin

import (
	"sort"
	"sync"
)

// Store keeps every span it receives for a short time, like the kernel
// event ring: a slow request is only known to be slow after it ended, and
// its kernel evidence is still in memory then (retroactive sampling, as in
// Hindsight, NSDI'23). Bounded by count; the oldest spans go first.
type Store struct {
	mu      sync.Mutex
	ring    []Span
	next    int
	full    bool
	dropped uint64 // overwritten before they aged out
	total   uint64
}

func NewStore(capacity int) *Store {
	return &Store{ring: make([]Span, max(capacity, 1))}
}

func (s *Store) Add(spans []Span) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sp := range spans {
		if s.full {
			s.dropped++
		}
		s.ring[s.next] = sp
		s.next++
		if s.next == len(s.ring) {
			s.next, s.full = 0, true
		}
		s.total++
	}
}

func (s *Store) each(fn func(Span)) {
	n := s.next
	if s.full {
		n = len(s.ring)
	}
	for i := 0; i < n; i++ {
		fn(s.ring[i])
	}
}

// Window returns spans that overlap [fromNs, toNs] (unix ns), by start time.
func (s *Store) Window(fromNs, toNs int64) []Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Span
	s.each(func(sp Span) {
		if sp.EndNs >= fromNs && sp.StartNs <= toNs {
			out = append(out, sp)
		}
	})
	sortSpans(out)
	return out
}

// Trace returns the spans of one trace.
func (s *Store) Trace(traceID string) []Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Span
	s.each(func(sp Span) {
		if sp.TraceID == traceID {
			out = append(out, sp)
		}
	})
	sortSpans(out)
	return out
}

// Slowest returns up to n root-or-local spans, longest first.
func (s *Store) Slowest(n int) []Span {
	s.mu.Lock()
	var all []Span
	s.each(func(sp Span) { all = append(all, sp) })
	s.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].DurationNs() > all[j].DurationNs() })
	return all[:min(n, len(all))]
}

func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.ring)
	s.next, s.full = 0, false
}

type StoreStats struct {
	Held     int    `json:"held"`
	Capacity int    `json:"capacity"`
	Received uint64 `json:"received"`
	Dropped  uint64 `json:"dropped"`
	// TracedPIDs: processes whose waits the kernel keeps in full (trace_waits)
	TracedPIDs []uint32 `json:"traced_pids,omitempty"`
	// WaitRings: the kernel's per-thread wait rings (trace_waits, ring mode)
	WaitRings *RingStats `json:"wait_rings,omitempty"`
	// WaitStore: the agent's copy of the rings (drain mode)
	WaitStore *WaitStoreStats `json:"wait_store,omitempty"`
}

func (s *Store) Stats() StoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.next
	if s.full {
		held = len(s.ring)
	}
	return StoreStats{Held: held, Capacity: len(s.ring), Received: s.total, Dropped: s.dropped}
}

func sortSpans(v []Span) {
	sort.Slice(v, func(i, j int) bool {
		if v[i].StartNs != v[j].StartNs {
			return v[i].StartNs < v[j].StartNs
		}
		return v[i].SpanID < v[j].SpanID
	})
}
