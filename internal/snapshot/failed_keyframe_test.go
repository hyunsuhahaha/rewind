package snapshot

import "testing"

// A section that could not be read keeps the previous table instead of
// looking like every row was deleted.
func TestStoreCarriesFailedSection(t *testing.T) {
	s := NewStore(60e9, 1<<30)
	ps := []Process{{PID: 1, Comm: "init"}, {PID: 2, Comm: "kthreadd"}}
	s.Add(kf(0, 1000, ps, nil))
	bad := &Keyframe{Reason: "periodic", SockStart: 1990, SockEnd: 2000, ProcFailed: true, Error: "processes: ENOMEM"}
	s.Add(bad)
	if len(bad.Processes) != 2 || bad.ProcEnd != 995 {
		t.Fatalf("failed process section not carried: %d rows, end %d", len(bad.Processes), bad.ProcEnd)
	}
	w := s.Window(1500, 3000)
	if got := w[len(w)-1]; len(got.Processes) != 2 {
		t.Fatalf("materialised keyframe has %d processes, want 2", len(got.Processes))
	}
}

// A keyframe with nothing read and nothing to carry must not enter the ring:
// a zero timestamp made the age check evict the whole history.
func TestStoreKeepsHistoryOnTotalFailure(t *testing.T) {
	s := NewStore(60e9, 1<<30)
	bad := &Keyframe{Reason: "periodic", ProcFailed: true, SockFailed: true}
	s.Add(bad)
	if s.Failed != 1 || len(s.ring) != 0 {
		t.Fatalf("empty failed keyframe stored: failed=%d ring=%d", s.Failed, len(s.ring))
	}
	for i := uint64(1); i <= 5; i++ {
		s.Add(kf(0, i*1e9, []Process{{PID: 1}}, nil))
	}
	s.Add(&Keyframe{Reason: "periodic", ProcFailed: true, SockFailed: true})
	if len(s.ring) != 6 || s.Evicted != 0 {
		t.Fatalf("history lost after a failed keyframe: ring=%d evicted=%d", len(s.ring), s.Evicted)
	}
}

// Every accept-queue overflow increments both ListenOverflows and
// ListenDrops; counting both doubled the indicator.
func TestListenDropsCountedOnce(t *testing.T) {
	a := map[string]uint64{"ListenOverflows": 10, "ListenDrops": 10}
	b := map[string]uint64{"ListenOverflows": 15, "ListenDrops": 17} // 5 overflows + 2 other drops
	if got := listenDrops(a, b); got != 7 {
		t.Fatalf("listenDrops = %v, want 7", got)
	}
	if got := listenDrops(map[string]uint64{"ListenOverflows": 1}, map[string]uint64{"ListenOverflows": 4}); got != 3 {
		t.Fatalf("without ListenDrops = %v, want 3", got)
	}
}
