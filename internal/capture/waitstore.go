package capture

import (
	"slices"
	"sync"
	"time"

	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/tracejoin"
)

// waitStore (trace_waits, ring mode with drain): the agent copies what the
// kernel's per-thread wait rings gained since the last copy, every second,
// and keeps it for the event retention. The kernel ring then only has to
// hold one drain interval; spans can arrive as late as the retention and
// still be summed in full. A ring that gained more than its size between
// two copies leaves a gap, and a span overlapping a gap is truncated.
type waitStore struct {
	mu      sync.Mutex
	th      map[uint32]*thrWaits // kernel tid
	total   int
	drains  uint64
	lost    uint64 // waits overwritten in the kernel before being copied
	dropped uint64 // waits dropped by the per-thread cap
	lastUs  float64
}

type thrWaits struct {
	tgid   uint32
	head   uint32 // kernel ring head at the last copy
	waits  []tracejoin.RingWait
	gaps   []tracejoin.Gap
	maxLen uint32
}

// per thread: 2^18 waits (4 MiB); beyond, the oldest are dropped (a gap)
const waitStoreThreadCap = 1 << 18

// drain copies new waits from every kernel ring and forgets what is older
// than keep. Safe to call from several goroutines.
func (s *waitStore) drain(k *kbpf.Kernel, keep time.Duration) error {
	t0 := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.th == nil {
		s.th = map[uint32]*thrWaits{}
	}
	err := k.WaitRings(func(tid uint32, wr *kbpf.WaitRing) {
		t := s.th[tid]
		if t == nil || t.tgid != wr.Tgid || wr.Head < t.head { // new, or the tid was reused
			if t != nil {
				s.total -= len(t.waits)
			}
			t = &thrWaits{tgid: wr.Tgid}
			s.th[tid] = t
		}
		from := t.head
		if n := wr.Head - t.head; n > kbpf.WringLen {
			from = wr.Head - kbpf.WringLen
			s.lost += uint64(n - kbpf.WringLen)
			o := wr.W[from%kbpf.WringLen]
			g := tracejoin.Gap{To: o.EndNs - uint64(o.LenNs)}
			if len(t.waits) > 0 {
				g.From = t.waits[len(t.waits)-1].EndMono
			}
			t.gaps = append(t.gaps, g)
		}
		old := len(t.waits)
		for i := from; i != wr.Head; i++ {
			x := wr.W[i%kbpf.WringLen]
			if x.EndNs == 0 {
				continue
			}
			t.waits = append(t.waits, tracejoin.RingWait{EndMono: x.EndNs, LenNs: x.LenNs, Kind: x.Kind})
			t.maxLen = max(t.maxLen, x.LenNs)
		}
		s.total += len(t.waits) - old
		t.head = wr.Head
		// a thread's waits end one after another; keep them sorted anyway
		if old > 0 && old < len(t.waits) && t.waits[old].EndMono < t.waits[old-1].EndMono ||
			!slices.IsSortedFunc(t.waits[old:], cmpEnd) {
			slices.SortFunc(t.waits, cmpEnd)
		}
		if over := len(t.waits) - waitStoreThreadCap; over > 0 {
			t.gaps = append(t.gaps, tracejoin.Gap{From: t.waits[0].EndMono - uint64(t.waits[0].LenNs), To: t.waits[over].EndMono})
			t.waits = slices.Delete(t.waits, 0, over)
			s.total -= over
			s.dropped += uint64(over)
		}
	})
	// forget what the retention no longer covers
	now := event.MonoNow()
	cut := now - min(now, uint64(keep))
	for _, t := range s.th {
		i := 0
		for i < len(t.waits) && t.waits[i].EndMono < cut {
			i++
		}
		if i > 0 {
			t.waits = slices.Delete(t.waits, 0, i)
			s.total -= i
		}
		t.gaps = slices.DeleteFunc(t.gaps, func(g tracejoin.Gap) bool { return g.To < cut })
	}
	s.drains++
	s.lastUs = float64(time.Since(t0).Microseconds())
	return err
}

func cmpEnd(a, b tracejoin.RingWait) int {
	switch {
	case a.EndMono < b.EndMono:
		return -1
	case a.EndMono > b.EndMono:
		return 1
	}
	return 0
}

// forget drops threads of processes that are no longer traced.
func (s *waitStore) forget(keepTgid map[uint32]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tid, t := range s.th {
		if !keepTgid[t.tgid] {
			s.total -= len(t.waits)
			delete(s.th, tid)
		}
	}
}

// clear forgets everything (trace_waits off).
func (s *waitStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.th, s.total = nil, 0
}

// view returns copy-free views for the threads of the given processes;
// the caller must hold s.mu while using them.
func (s *waitStore) view(need map[uint32]bool) (map[uint32]tracejoin.Ring, map[uint32][]uint32) {
	rings := map[uint32]tracejoin.Ring{}
	threads := map[uint32][]uint32{}
	for tid, t := range s.th {
		if need[t.tgid] {
			rings[tid] = tracejoin.Ring{Waits: t.waits, Gaps: t.gaps, MaxLen: t.maxLen}
			threads[t.tgid] = append(threads[t.tgid], tid)
		}
	}
	return rings, threads
}

func (s *waitStore) stats() *tracejoin.WaitStoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &tracejoin.WaitStoreStats{Threads: len(s.th), Waits: s.total, Bytes: s.total * 16, Drains: s.drains,
		Lost: s.lost, Dropped: s.dropped, LastDrain: s.lastUs}
}
