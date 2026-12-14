package trigger

import (
	"testing"

	"rewind/internal/sampler"
)

// Scattered dips below the clear level must not re-arm a rule: the windows
// below clear have to be consecutive (onlyCPU: threshold 60, clear 36, 3 windows).
func TestRearmNeedsConsecutiveWindowsBelowClear(t *testing.T) {
	e := NewEngine(onlyCPU())
	fired := 0
	for i := 0; i < 5; i++ {
		fired += len(e.Evaluate(cpu(90)))
	}
	for i := 0; i < 30; i++ { // dip, dip, back into the band: never 3 in a row
		v := 10.0
		if i%3 == 2 {
			v = 50
		}
		fired += len(e.Evaluate(cpu(v)))
	}
	for i := 0; i < 5; i++ {
		fired += len(e.Evaluate(cpu(90)))
	}
	if fired != 1 {
		t.Fatalf("fired %d, want 1 (re-armed by scattered dips)", fired)
	}
	for i := 0; i < 3; i++ {
		e.Evaluate(cpu(10))
	}
	for i := 0; i < 3; i++ {
		fired += len(e.Evaluate(cpu(90)))
	}
	if fired != 2 {
		t.Fatalf("fired %d after 3 consecutive windows below clear, want 2", fired)
	}
}

// Invalid windows (too few samples: block completions stop during a stall)
// are no evidence that the signal cleared.
func TestInvalidWindowsDoNotRearm(t *testing.T) {
	e := NewEngine(Policy{Rules: []Rule{{Name: "block_latency", Signal: "block_p99_le_us", Threshold: 1000, Consecutive: 3, ClearRatio: .5, MinCount: 20, Enabled: true}}})
	blk := func(p99 float64, n uint64) sampler.Sample {
		s := sampler.Sample{IntervalSec: 1}
		s.Block.P99Us, s.Block.Count = p99, n
		return s
	}
	fired := 0
	for i := 0; i < 3; i++ {
		fired += len(e.Evaluate(blk(1e5, 100)))
	}
	for i := 0; i < 10; i++ { // stall: no completions
		fired += len(e.Evaluate(blk(0, 0)))
	}
	for i := 0; i < 3; i++ {
		fired += len(e.Evaluate(blk(1e5, 100)))
	}
	if fired != 1 {
		t.Fatalf("fired %d, want 1 (re-armed by invalid windows)", fired)
	}
	// valid low windows re-arm even with invalid ones between them (idle device)
	for _, n := range []uint64{100, 0, 100, 0, 100} {
		e.Evaluate(blk(100, n))
	}
	for i := 0; i < 3; i++ {
		fired += len(e.Evaluate(blk(1e5, 100)))
	}
	if fired != 2 {
		t.Fatalf("fired %d, want 2 after 3 valid windows below clear", fired)
	}
}

// A signal parked just below the threshold must not raise the baseline: the
// old "+2% per learned value" cap compounded (~4% per minute), so any onset
// slower than that was never detected.
func TestBaselineDoesNotCreepInBand(t *testing.T) {
	p := Policy{Rules: []Rule{{Name: "cpu_psi", Signal: "psi_cpu_some_pct", Threshold: 10, Consecutive: 3, ClearRatio: .6,
		BaselineQuantile: .9, BaselineFactor: 1.2, BaselineWindow: 300, MinBaseline: 30, Enabled: true}}}
	e := NewEngine(p)
	for i := 0; i < 300; i++ {
		e.Evaluate(cpu(20 + float64(i%5)))
	}
	thr0, _, _ := e.Effective(0)
	for i := 0; i < 3600; i++ { // an hour just under the threshold
		if len(e.Evaluate(cpu(thr0*0.97))) > 0 {
			t.Fatal("fired below threshold")
		}
	}
	if thr, _, _ := e.Effective(0); thr > thr0+1e-9 {
		t.Fatalf("threshold crept from %.2f to %.2f", thr0, thr)
	}
	// a very slow onset (+1% of the threshold per minute) is detected
	for i := 0; i < 3600; i++ {
		if len(e.Evaluate(cpu(thr0*(0.97+0.01*float64(i)/60)))) > 0 {
			return
		}
	}
	t.Fatal("slow onset never fired")
}

// Below the clear level the baseline still learns: a lower normal level
// lowers the threshold.
func TestBaselineLearnsBelowClear(t *testing.T) {
	p := Policy{Rules: []Rule{{Name: "cpu_psi", Signal: "psi_cpu_some_pct", Threshold: 5, Consecutive: 3, ClearRatio: .6,
		BaselineQuantile: .9, BaselineFactor: 1.2, BaselineWindow: 100, MinBaseline: 30, Enabled: true}}}
	e := NewEngine(p)
	for i := 0; i < 100; i++ {
		e.Evaluate(cpu(40))
	}
	for i := 0; i < 100; i++ {
		e.Evaluate(cpu(20)) // below clear (0.6*48)
	}
	if _, base, _ := e.Effective(0); base != 20 {
		t.Fatalf("baseline %v, want 20", base)
	}
}
