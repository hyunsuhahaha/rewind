package snapshot

import (
	"encoding/json"
	"testing"
)

func schedKF(seq, ts uint64, cpus ...CPUStat) *Keyframe {
	k := kf(seq, ts, nil, nil)
	b, _ := json.Marshal(SchedState{PerCPU: cpus})
	k.Components = map[string]json.RawMessage{"sched": b}
	return k
}

// /proc/stat iowait may go backwards (proc(5)). The old code subtracted
// uint64s: ~1.8e19 % iowait and a negative busy share.
func TestIowaitGoingBackwardsDoesNotWrap(t *testing.T) {
	a := CPUStat{User: 1000, System: 500, Idle: 8000, IOWait: 600}
	b := CPUStat{User: 1100, System: 550, Idle: 8300, IOWait: 590} // iowait -10
	r := rates(schedKF(1, 1e9, a), schedKF(2, 3e9, b), nil)
	if r[iIOWait] < 0 || r[iIOWait] > 100 || r[iCPUUtil] < 0 || r[iCPUUtil] > 100 {
		t.Fatalf("iowait %g%%, busy %g%%: want both within 0..100", r[iIOWait], r[iCPUUtil])
	}
	// idle+iowait rose by 290 of 440 jiffies: busy = 150/440
	if want := 100 * 150.0 / 440; r[iCPUUtil] < want-0.01 || r[iCPUUtil] > want+0.01 {
		t.Fatalf("busy %g%%, want %g%%", r[iCPUUtil], want)
	}
}

func TestThrottleNeedsEnoughPeriods(t *testing.T) {
	path := "/kubepods.slice/idle.slice/c.scope"
	// an idle pod with a CPU limit: 1 period between keyframes, throttled in it
	r := rates(cgKF(1, 1e9, CgroupStat{Path: path, ID: 7, NrPeriods: 10, NrThrottled: 0}),
		cgKF(2, 3e9, CgroupStat{Path: path, ID: 7, NrPeriods: 11, NrThrottled: 1}), nil)
	if r[iThrottle] != 0 {
		t.Fatalf("1 of 1 period read as %g%% throttled", r[iThrottle])
	}
	r = rates(cgKF(1, 1e9, CgroupStat{Path: path, ID: 7, NrPeriods: 10}),
		cgKF(2, 3e9, CgroupStat{Path: path, ID: 7, NrPeriods: 30, NrThrottled: 15}), nil)
	if r[iThrottle] != 75 {
		t.Fatalf("15 of 20 periods: got %g%%", r[iThrottle])
	}
}

// A process started during the baseline (a rollout) is not all growth, and
// one first seen at the trigger has none to measure.
func TestRSSGrowthFromFirstSighting(t *testing.T) {
	const mb = 1 << 20
	leak := func(rss uint64) Process { return Process{PID: 10, StartNs: 1, Comm: "leaky", RSSBytes: rss} }
	jvm := func(rss uint64) Process { return Process{PID: 20, StartNs: 2, Comm: "jvm", RSSBytes: rss} }
	late := Process{PID: 30, StartNs: 3, Comm: "late", RSSBytes: 900 * mb}
	kfs := []*Keyframe{
		kf(1, 1e9, []Process{leak(100 * mb)}, nil),
		kf(2, 3e9, []Process{leak(110 * mb), jvm(500 * mb)}, nil),
		kf(3, 5e9, []Process{leak(120 * mb), jvm(510 * mb)}, nil),
		kf(4, 7e9, []Process{leak(180 * mb), jvm(520 * mb), late}, nil),
	}
	var got *Indicator
	for _, ind := range Compare(kfs, 5e9, kfs[3]) {
		if ind.Name == "max_rss_growth_mb" {
			i := ind
			got = &i
		}
	}
	if got == nil {
		t.Fatal("no rss growth indicator")
	}
	if got.Value != 80 || len(got.Top) == 0 || got.Top[0].Name != "leaky (pid 10)" {
		t.Fatalf("rss growth %g, top %+v: want 80 MB for leaky", got.Value, got.Top)
	}
}
