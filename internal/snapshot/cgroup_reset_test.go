package snapshot

import (
	"encoding/json"
	"testing"
)

func cgKF(seq, ts uint64, rows ...CgroupStat) *Keyframe {
	k := kf(seq, ts, nil, nil)
	b, _ := json.Marshal(rows)
	k.Components = map[string]json.RawMessage{"cgroup": b}
	return k
}

func TestRecreatedCgroupDoesNotWrapCounters(t *testing.T) {
	path := "/kubepods.slice/pod.slice/c.scope"
	old := CgroupStat{Path: path, ID: 7, CPUUsageUs: 9e9, NrPeriods: 5000, NrThrottled: 10, OOMKill: 3}
	cases := map[string]CgroupStat{
		"new kernfs id":              {Path: path, ID: 8, CPUUsageUs: 9e9 + 1, NrPeriods: 5001, NrThrottled: 11, OOMKill: 3},
		"counters reset, id unknown": {Path: path, CPUUsageUs: 1000, NrPeriods: 10, NrThrottled: 0},
	}
	for name, fresh := range cases {
		a := old
		if fresh.ID == 0 {
			a.ID = 0
		}
		r := rates(cgKF(1, 1e9, a), cgKF(2, 3e9, fresh), nil)
		for _, k := range []string{iThrottle, iCgOOM, iCgMemMax, iCgMemHigh, iCgCPUPress} {
			if r[k] != 0 {
				t.Errorf("%s: %s = %g, want 0 (delta across incarnations)", name, k, r[k])
			}
		}
	}
}

func TestSameCgroupStillReportsDeltas(t *testing.T) {
	path := "/kubepods.slice/pod.slice/c.scope"
	a := CgroupStat{Path: path, ID: 7, NrPeriods: 100, NrThrottled: 0, OOMKill: 1}
	b := CgroupStat{Path: path, ID: 7, NrPeriods: 200, NrThrottled: 50, OOMKill: 3}
	r := rates(cgKF(1, 1e9, a), cgKF(2, 3e9, b), nil)
	if r[iThrottle] != 50 || r[iCgOOM] != 2 {
		t.Fatalf("throttle=%g oom=%g, want 50 and 2", r[iThrottle], r[iCgOOM])
	}
}
