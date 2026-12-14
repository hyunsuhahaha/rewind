package capture

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"rewind/internal/event"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
)

// The sampler's per-process table is keyed by the init-namespace PID: every
// container has its own PID 1, and the analysis merged them by PID.
func TestProcCPUUsesHostPID(t *testing.T) {
	k := &snapshot.Keyframe{Processes: []snapshot.Process{
		{PID: 1, HostPID: 4242, Comm: "nginx", CPUNs: 3e9},
		{PID: 1, HostPID: 5353, Comm: "postgres", CPUNs: 5e9},
		{PID: 77, Comm: "procfs-fallback"}, // HostPID 0: PID is already the host id
	}}
	got := procCPUFromKeyframe(nil, k)
	want := []int{4242, 5353, 77}
	for i, p := range got {
		if p.PID != want[i] {
			t.Fatalf("process %d: pid %d, want %d", i, p.PID, want[i])
		}
	}
}

// The first tick after a state change carries the previous mode's event rate
// (e.g. the incident policy's while already Persisting): the governor must
// not judge it against the new mode's budget.
func TestGovernorSkipsTickAfterStateChange(t *testing.T) {
	r := &Recorder{cfg: Config{Policy: DefaultPolicy()}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), state: Capturing}
	r.setState(Persisting)
	flood := sampler.Sample{IntervalSec: 1, Sources: map[string]sampler.SourceDelta{"sched": {Emitted: 30000}}}
	r.governor(flood) // would step up (30000 > normal budget) and call into the kernel
	if r.govLevel != 0 || len(r.adaptations) != 0 {
		t.Fatalf("governor stepped up on the interval collected under the incident policy: level %d", r.govLevel)
	}
	if r.govSkip {
		t.Fatal("skip not cleared after one tick")
	}
	r.setState(Persisting) // no change: no skip
	if r.govSkip {
		t.Fatal("skip set without a state change")
	}
}

// endCapture waits (bounded) for the reader to catch up with the end.
func TestDrainReaderWaitsForReader(t *testing.T) {
	cfg := rolling.DefaultConfig(event.RecordSize)
	cfg.Retention = time.Hour
	r := &Recorder{buf: rolling.New(cfg)}
	r.buf.Append(make([]byte, event.RecordSize), 10)
	target := uint64(1000)
	go func() {
		time.Sleep(3 * time.Millisecond) // reader still behind when the drain starts
		for i := uint64(1); i <= 10; i++ {
			r.buf.Append(make([]byte, event.RecordSize), 100*i)
			r.received.Add(1)
		}
	}()
	t0 := time.Now()
	r.drainReader(target, 2*time.Second)
	if r.buf.NewestTs() < target {
		t.Fatalf("returned after %v before the reader reached the end (newest %d)", time.Since(t0), r.buf.NewestTs())
	}
	// idle reader: returns after drainIdle, not after the bound
	t0 = time.Now()
	r.drainReader(1<<62, 2*time.Second)
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("idle drain took %v", d)
	}
}
