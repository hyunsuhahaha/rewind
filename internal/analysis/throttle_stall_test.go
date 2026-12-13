package analysis

import (
	"testing"

	"rewind/internal/snapshot"
)

// Review H1: an ancestor's (root, slice) cpu.pressure includes every child,
// so it must not count as "the same cgroup stalled".
func TestAncestorPressureDoesNotCorroborateThrottling(t *testing.T) {
	path := "/kubepods.slice/pod.slice/api.scope"
	thr := ind("cgroup", "max_throttled_pct", 100, 0, true, snapshot.Contrib{Name: path, Value: 100})
	idle := ind("sched", "cpu_busy_pct", 30, 5, false)
	for name, top := range map[string][]snapshot.Contrib{
		"root":  {{Name: "/", Value: 80}},
		"slice": {{Name: "/kubepods.slice", Value: 70}, {Name: "/", Value: 80}},
	} {
		p := ind("cgroup", "max_cpu_pressure_pct", 80, 10, true, top...)
		if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{thr, p, idle}}, "cgroup_cpu_throttling"); v != "weak" {
			t.Errorf("%s pressure corroborated throttling: %s", name, v)
		}
	}
	// the throttled cgroup's own child counts
	child := ind("cgroup", "max_cpu_pressure_pct", 80, 10, true, snapshot.Contrib{Name: "/", Value: 80}, snapshot.Contrib{Name: path + "/inner", Value: 60})
	if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{thr, child, idle}}, "cgroup_cpu_throttling"); v != "supported" {
		t.Errorf("own subtree: %s", v)
	}
}

// Bundles that carry the direct lookup use it, whatever the node-wide list says.
func TestDirectThrottledStallWins(t *testing.T) {
	path := "/kubepods.slice/pod.slice/api.scope"
	thr := ind("cgroup", "max_throttled_pct", 100, 0, true, snapshot.Contrib{Name: path, Value: 100})
	node := ind("cgroup", "max_cpu_pressure_pct", 80, 10, true, snapshot.Contrib{Name: path, Value: 80})
	idle := ind("sched", "cpu_busy_pct", 30, 5, false)
	quiet := ind("cgroup", "throttled_cpu_pressure_pct", 2, 0, false, snapshot.Contrib{Name: path, Value: 2})
	if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{thr, node, quiet, idle}}, "cgroup_cpu_throttling"); v != "weak" {
		t.Errorf("unfired direct stall must not corroborate: %s", v)
	}
	stalled := ind("cgroup", "throttled_cpu_pressure_pct", 72, 0, true, snapshot.Contrib{Name: path, Value: 72})
	if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{thr, stalled, idle}}, "cgroup_cpu_throttling"); v != "supported" {
		t.Errorf("fired direct stall: %s", v)
	}
}
