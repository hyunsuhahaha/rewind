package capture

import (
	"io"
	"log/slog"
	"testing"

	"rewind/internal/sampler"
	"rewind/internal/trigger"
)

// A different fault that fires while the node is busy with an incident gets
// its rule re-armed when cooldown ends, so it is captured if it persists.
// Signals of the same fault are not deferred.
func TestDeferredRulesRearmAfterCooldown(t *testing.T) {
	p := trigger.Policy{Rules: []trigger.Rule{
		{Name: "disk_queue", Signal: "disk_queue_depth", Threshold: 8, Consecutive: 2, ClearRatio: .5, Enabled: true},
	}}
	r := &Recorder{trg: trigger.NewEngine(p), log: slog.New(slog.NewTextHandler(io.Discard, nil)), curTrigType: "cpu_saturation"}
	disk := sampler.Sample{DiskQueue: 50, IntervalSec: 1}
	var fired []trigger.Trigger
	for i := 0; i < 5; i++ {
		fired = append(fired, r.trg.Evaluate(disk)...)
	}
	if len(fired) != 1 {
		t.Fatalf("fired %d, want 1", len(fired))
	}
	r.deferTrigger(fired[0])                                // node was in cooldown: not accepted
	r.deferTrigger(trigger.Trigger{Type: "cpu_psi"})        // same category as the incident
	r.deferTrigger(trigger.Trigger{Type: "cpu_saturation"}) // same rule
	if len(r.deferredRules) != 1 || !r.deferredRules["disk_queue"] {
		t.Fatalf("deferred %v, want only disk_queue", r.deferredRules)
	}
	if len(r.trg.Evaluate(disk)) != 0 {
		t.Fatal("rule fired again before re-arm")
	}
	r.rearmDeferred()
	if len(r.trg.Evaluate(disk)) != 1 {
		t.Fatal("deferred rule did not fire after cooldown with the fault still present")
	}
	if r.deferredRules != nil {
		t.Fatal("deferred set not cleared")
	}
}
