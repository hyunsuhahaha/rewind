package rolling

import (
	"testing"
	"time"
)

// Records stamped before the capture end but appended after EndCaptureAt
// (still in the kernel ring buffer) are counted, not silently moved to history.
func TestLateArrivalsAfterEndCaptureCounted(t *testing.T) {
	cfg := DefaultConfig(16)
	cfg.Retention = time.Hour
	b := New(cfg)
	rec := make([]byte, 16)
	b.Append(rec, 100)
	b.Freeze()
	b.Append(rec, 200)
	post, end := b.EndCaptureAt(func() uint64 { return 300 })
	if end != 300 || post.Events != 1 {
		t.Fatalf("end %d post events %d", end, post.Events)
	}
	b.Append(rec, 250) // in flight at the end
	b.Append(rec, 300)
	b.Append(rec, 301) // after the end: ordinary history
	if n := b.LateSinceEnd(); n != 2 {
		t.Fatalf("late %d, want 2", n)
	}
	if b.Stats().LateAfterEnd != 2 || b.NewestTs() != 301 {
		t.Fatalf("stats %+v newest %d", b.Stats(), b.NewestTs())
	}
	b.Freeze() // next incident: the counter restarts
	if b.LateSinceEnd() != 0 {
		t.Fatal("late count not reset by the next capture")
	}
}
