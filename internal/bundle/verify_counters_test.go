package bundle

import (
	"testing"

	"rewind/internal/sampler"
)

func smpl(seen, emitted, seenTot, emTot uint64) sampler.Sample {
	return sampler.Sample{Sources: map[string]sampler.SourceDelta{
		"sched": {Seen: seen, Emitted: emitted, SeenTotal: seenTot, EmittedTotal: emTot},
	}}
}

// Interval deltas from separate map lookups swing by a few events (measured
// +-8 at ~60k events/s, everything emitted); a window cut out of that series
// can show emitted > seen by a few. Cumulative totals read emitted-first are
// exact.
func TestEmittedWithinSeen(t *testing.T) {
	// new bundle: deltas skewed (+3, -1 => window +2) but totals consistent
	good := []sampler.Sample{smpl(50000, 50003, 1_000_000, 999_998), smpl(40000, 39999, 1_040_000, 1_039_997)}
	if ok, d := emittedWithinSeen(good); !ok {
		t.Fatalf("edge skew in deltas failed the exact check: %s", d)
	}
	// new bundle: an emitted event that was never seen
	bad := []sampler.Sample{smpl(50000, 50000, 1_000_000, 1_000_000), smpl(40000, 40001, 1_040_000, 1_040_001)}
	if ok, _ := emittedWithinSeen(bad); ok {
		t.Fatal("cumulative emitted > seen passed")
	}
	// older bundle (no totals): the experiment-O case, window excess 1 with per-sample swings
	legacy := []sampler.Sample{smpl(50000, 50003, 0, 0), smpl(40000, 39997, 0, 0), smpl(45000, 45001, 0, 0)}
	if ok, d := emittedWithinSeen(legacy); !ok {
		t.Fatalf("legacy edge skew failed: %s", d)
	}
	// older bundle: double emission is still caught
	double := []sampler.Sample{smpl(50000, 100000, 0, 0), smpl(40000, 80000, 0, 0), smpl(45000, 90000, 0, 0)}
	if ok, _ := emittedWithinSeen(double); ok {
		t.Fatal("legacy double emission passed")
	}
	// idle sources (all zero) are fine
	if ok, d := emittedWithinSeen([]sampler.Sample{smpl(0, 0, 0, 0)}); !ok {
		t.Fatal(d)
	}
}
