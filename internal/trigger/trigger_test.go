package trigger

import (
	"testing"

	"rewind/internal/sampler"
)

func cpu(v float64) sampler.Sample { return sampler.Sample{CPUSome: v, IntervalSec: 1} }

// fixed absolute threshold 60, 3 consecutive, no baseline learning
func onlyCPU() Policy {
	return Policy{Rules: []Rule{{Name: "cpu_psi", Signal: "psi_cpu_some_pct", Threshold: 60, Unit: "%", Consecutive: 3, ClearRatio: 0.6, Enabled: true}}}
}

func TestConsecutiveDebounce(t *testing.T) {
	e := NewEngine(onlyCPU())
	for _, v := range []float64{90, 90, 10, 90, 90} { // never 3 in a row
		if len(e.Evaluate(cpu(v))) != 0 {
			t.Fatal("fired without 3 consecutive windows")
		}
	}
	if len(e.Evaluate(cpu(90))) != 1 {
		t.Fatal("expected fire on 3rd consecutive window")
	}
}

func TestHysteresis(t *testing.T) {
	e := NewEngine(onlyCPU())
	fired := 0
	for i := 0; i < 20; i++ { // sustained: exactly one fire
		fired += len(e.Evaluate(cpu(90)))
	}
	for i := 0; i < 5; i++ { // below threshold but above clear level (36): stays disarmed
		fired += len(e.Evaluate(cpu(50)))
	}
	for i := 0; i < 5; i++ {
		fired += len(e.Evaluate(cpu(90)))
	}
	if fired != 1 {
		t.Fatalf("fired %d times, want 1", fired)
	}
	for i := 0; i < 3; i++ {
		e.Evaluate(cpu(5))
	}
	for i := 0; i < 3; i++ {
		fired += len(e.Evaluate(cpu(90)))
	}
	if fired != 2 {
		t.Fatalf("fired %d times after clear, want 2", fired)
	}
}

func TestMinCount(t *testing.T) {
	e := NewEngine(Policy{Rules: []Rule{{Name: "sched_latency", Signal: "sched_p99_le_us", Threshold: 1000, Consecutive: 3, ClearRatio: .5, MinCount: 200, Enabled: true}}})
	for i := 0; i < 5; i++ {
		s := sampler.Sample{IntervalSec: 1}
		s.Sched.P99Us, s.Sched.Count = 1e6, 3 // huge p99 from 3 samples: not enough evidence
		if len(e.Evaluate(s)) != 0 {
			t.Fatal("fired on too few samples")
		}
	}
}

func TestStartupGraceAndBaseline(t *testing.T) {
	// MinBaseline covers one period of the host's noise (45..58): after the
	// warm-up, values between the clear level and the threshold can hold the
	// baseline but not raise it, so the warm-up must see the noise range
	p := Policy{Rules: []Rule{{Name: "cpu_psi", Signal: "psi_cpu_some_pct", Threshold: 50, Consecutive: 3, ClearRatio: .7,
		BaselineQuantile: .9, BaselineFactor: 1.2, BaselineWindow: 100, MinBaseline: 14, Enabled: true}}}
	e := NewEngine(p)
	// startup: high values but no baseline yet -> must not fire
	for i := 0; i < 5; i++ {
		if len(e.Evaluate(cpu(95))) != 0 {
			t.Fatal("fired before a baseline existed")
		}
	}
	e = NewEngine(p)
	// noisy host: baseline around 45..58 (p90 ~ 58 -> effective ~70)
	for i := 0; i < 400; i++ {
		e.Evaluate(cpu(45 + float64(i%14)))
	}
	thr, base, n := e.Effective(0)
	if n < 14 || base < 55 || thr < 66 {
		t.Fatalf("baseline not learned: thr=%v base=%v n=%v", thr, base, n)
	}
	// 65 would trip the absolute threshold (50) but is normal for this host
	for i := 0; i < 6; i++ {
		if len(e.Evaluate(cpu(65))) != 0 {
			t.Fatal("fired on host-normal level")
		}
	}
	for i := 0; i < 3; i++ {
		e.Evaluate(cpu(50))
	}
	got := 0
	for i := 0; i < 4; i++ {
		for _, tr := range e.Evaluate(cpu(99)) {
			got++
			if tr.Threshold <= tr.AbsThreshold || tr.BaselineN == 0 {
				t.Fatalf("trigger lacks baseline context: %+v", tr)
			}
		}
	}
	if got != 1 {
		t.Fatalf("got %d triggers, want 1", got)
	}
}

func TestCeilingAndInsensitive(t *testing.T) {
	p := Policy{Rules: []Rule{{Name: "cpu_psi", Signal: "psi_cpu_some_pct", Threshold: 60, Consecutive: 3, ClearRatio: .7,
		BaselineQuantile: .9, BaselineFactor: 1.2, BaselineWindow: 100, MinBaseline: 10, Ceiling: 95, Enabled: true}}}
	e := NewEngine(p)
	for i := 0; i < 30; i++ { // host-normal PSI around 80..89
		e.Evaluate(cpu(80 + float64(i%10)))
	}
	thr, _, _ := e.Effective(0)
	if thr != 95 {
		t.Fatalf("effective threshold %v, want ceiling 95", thr)
	}
	if !e.Insensitive(0) || !e.Status()[0].Insensitive {
		t.Fatal("rule should be reported insensitive")
	}
}

func TestSetRuleDisableAndRearm(t *testing.T) {
	e := NewEngine(DefaultPolicy())
	if err := e.SetRule("cpu_psi", false, 0); err != nil {
		t.Fatal(err)
	}
	if e.Policy().Rules[0].Enabled {
		t.Fatal("rule still enabled")
	}
	e.state[0].above, e.state[0].armed = 3, false
	if err := e.SetRule("cpu_psi", true, 70); err != nil {
		t.Fatal(err)
	}
	r := e.Policy().Rules[0]
	if !r.Enabled || r.Threshold != 70 || e.state[0].above != 0 || !e.state[0].armed {
		t.Fatalf("not re-armed: %+v %+v", r, e.state[0])
	}
	if e.SetRule("nope", true, 0) == nil {
		t.Fatal("unknown rule accepted")
	}
}

// A signal creeping up steadily: the old learner absorbed every value under
// the threshold, so the baseline p90 trailed the signal by ~10% of the window
// and threshold = 1.2*p90 stayed above it forever. It must fire.
func TestBaselineDoesNotRatchetWithSlowOnset(t *testing.T) {
	p := Policy{Rules: []Rule{{Name: "cpu_saturation", Signal: "psi_cpu_some_pct", Threshold: 10, Consecutive: 3, ClearRatio: .6,
		BaselineQuantile: .9, BaselineFactor: 1.2, BaselineWindow: 300, MinBaseline: 30, Enabled: true}}}
	e := NewEngine(p)
	for i := 0; i < 300; i++ {
		e.Evaluate(cpu(20 + float64(i%5))) // normal 20..24, threshold ~29
	}
	thr0, _, _ := e.Effective(0)
	for i := 0; i < 1200; i++ {
		v := 22 + 0.05*float64(i) // +3 per minute at 1 s windows
		if len(e.Evaluate(cpu(v))) > 0 {
			if v > 2*thr0 {
				t.Fatalf("fired only at %.1f (initial threshold %.1f)", v, thr0)
			}
			return
		}
	}
	thr, _, _ := e.Effective(0)
	t.Fatalf("slow onset never fired: threshold %.1f -> %.1f", thr0, thr)
}

// A rule whose trigger the recorder could not accept is re-armed and fires
// again while its signal is still above threshold.
func TestRearmFiresSustainedSignal(t *testing.T) {
	e := NewEngine(onlyCPU())
	fired := 0
	for i := 0; i < 10; i++ {
		fired += len(e.Evaluate(cpu(90)))
	}
	if fired != 1 {
		t.Fatalf("fired %d, want 1", fired)
	}
	e.Rearm("cpu_psi")
	if len(e.Evaluate(cpu(90))) != 1 {
		t.Fatal("re-armed rule with a sustained signal did not fire")
	}
}
