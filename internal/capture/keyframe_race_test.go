package capture

import (
	"io"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"

	"rewind/internal/sampler"
)

// Enabling keyframes at runtime (Run goroutine) must not race with API
// goroutines reading keyframe status under r.mu. Run with -race.
func TestEnableKeyframesAtRuntimeIsRaceFree(t *testing.T) {
	r := &Recorder{log: slog.New(slog.NewTextHandler(io.Discard, nil)), smp: &sampler.Sampler{}}
	r.cfg.Keyframes = KeyframeConfig{Method: "procfs", EveryNormal: 2}
	var reads atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				r.mu.Lock()
				_ = r.keyframeStatus(1)
				r.mu.Unlock()
				reads.Add(1)
			}
		}
	}()
	for reads.Load() == 0 {
		runtime.Gosched()
	}
	err := r.enableKeyframes()
	// keep reading after the store is published
	for after := reads.Load() + 100; reads.Load() < after; {
		runtime.Gosched()
	}
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	ks := r.keyframeStatus(1)
	r.mu.Unlock()
	if ks == nil || ks.Method != "procfs+sock_diag" {
		t.Fatalf("keyframes not published: %+v", ks)
	}
	if err := r.enableKeyframes(); err != nil { // idempotent
		t.Fatal(err)
	}
}
