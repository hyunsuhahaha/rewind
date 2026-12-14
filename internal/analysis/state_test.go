package analysis

import (
	"testing"

	"rewind/internal/sampler"
	"rewind/internal/snapshot"
)

func ind(comp, name string, v, base float64, fired bool, top ...snapshot.Contrib) snapshot.Indicator {
	return snapshot.Indicator{Component: comp, Name: name, Value: v, Baseline: base, Fired: fired, Top: top}
}

func verdictOf(t *testing.T, st *snapshot.Summary, id string) (string, float64) {
	t.Helper()
	r := analyze(manifest(60), samples(80, func(int, *sampler.Sample) {}), emptyAggs(), st)
	for _, c := range r.Candidates {
		if c.ID == id {
			return c.Verdict, c.Score
		}
	}
	t.Fatalf("candidate %s missing", id)
	return "", 0
}

func TestOOMNeedsKernelLogToBeSupported(t *testing.T) {
	only := &snapshot.Summary{Changes: []snapshot.Indicator{ind("memory", "oom_kill", 3, 0, true)}}
	if v, _ := verdictOf(t, only, "memory_oom"); v != "weak" {
		t.Fatalf("counter alone: got %s, want weak", v)
	}
	k := ind("kmsg", "kernel_warnings", 2, 0, true)
	k.Detail = "Memory cgroup out of memory: Killed process 4242 (java) total-vm:1kB"
	both := &snapshot.Summary{Changes: []snapshot.Indicator{ind("memory", "oom_kill", 3, 0, true), k}}
	if v, _ := verdictOf(t, both, "memory_oom"); v != "supported" {
		t.Fatalf("counter + kmsg: got %s", v)
	}
	r := analyze(manifest(60), samples(80, func(int, *sampler.Sample) {}), emptyAggs(), both)
	if r.Candidates[0].ID != "memory_oom" || r.Verdict != "candidate_identified" {
		t.Fatalf("top = %s / %s", r.Candidates[0].ID, r.Verdict)
	}
}

func TestThrottlingTiesPressureToTheSameCgroup(t *testing.T) {
	thr := ind("cgroup", "max_throttled_pct", 100, 0, true, snapshot.Contrib{Name: "/svc/api", Value: 100})
	other := ind("cgroup", "max_cpu_pressure_pct", 60, 0, true, snapshot.Contrib{Name: "/batch", Value: 60})
	same := ind("cgroup", "max_cpu_pressure_pct", 60, 0, true, snapshot.Contrib{Name: "/svc/api", Value: 60})
	idle := ind("sched", "cpu_busy_pct", 30, 5, false)
	if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{thr, other, idle}}, "cgroup_cpu_throttling"); v != "weak" {
		t.Fatalf("pressure in another cgroup must not corroborate: %s", v)
	}
	if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{thr, same, idle}}, "cgroup_cpu_throttling"); v != "supported" {
		t.Fatalf("same cgroup: %s", v)
	}
}

func TestSingleListenDropIsNotACause(t *testing.T) {
	st := &snapshot.Summary{Changes: []snapshot.Indicator{ind("netstat", "listen_overflows", 1, 0, true)}}
	if v, _ := verdictOf(t, st, "listen_overflow"); v != "not_supported" {
		t.Fatalf("one drop: got %s", v)
	}
	r := analyze(manifest(60), samples(80, func(int, *sampler.Sample) {}), emptyAggs(), st)
	if r.Verdict != "unknown" {
		t.Fatalf("verdict %s", r.Verdict)
	}
}

func TestCloseWaitLeakNeedsAccumulation(t *testing.T) {
	cw := ind("socket", "close_wait", 300, 0, true, snapshot.Contrib{Name: "local port 18080", Value: 300})
	if v, _ := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{cw}}, "socket_leak"); v != "weak" {
		t.Fatalf("burst: %s", v)
	}
	// the gauge's own trend is context (+1), not an independent observation
	cw.Trend = "rising"
	if v, sc := verdictOf(t, &snapshot.Summary{Changes: []snapshot.Indicator{cw}}, "socket_leak"); v != "weak" || sc != 3 {
		t.Fatalf("rising: %s %v, want weak 3", v, sc)
	}
}

// A weak top candidate (one observation) is a hypothesis, not a cause.
func TestWeakTopCandidateLeavesTheIncidentUnknown(t *testing.T) {
	cw := ind("socket", "close_wait", 300, 0, true, snapshot.Contrib{Name: "local port 18080", Value: 300})
	cw.Trend = "rising"
	r := analyze(manifest(60), samples(80, func(int, *sampler.Sample) {}), emptyAggs(), &snapshot.Summary{Changes: []snapshot.Indicator{cw}})
	if r.Verdict != "unknown" || r.Candidates[0].ID != "socket_leak" || r.Candidates[0].Verdict != "weak" {
		t.Fatalf("verdict %s, top %s/%s: want unknown with socket_leak listed as weak", r.Verdict, r.Candidates[0].ID, r.Candidates[0].Verdict)
	}
}

func TestRetransmitsToAnOverflowingListenerAreNotLoss(t *testing.T) {
	cs := []Candidate{
		{ID: "tcp_loss", Score: 4, Entities: []Entity{{Label: "127.0.0.1:36039"}}},
		{ID: "listen_overflow", Score: 4, Entities: []Entity{{Label: "listener port 36039 (backlog 8)"}}},
	}
	explainRetransmitsByListenOverflow(cs)
	if cs[0].Score != 2 || len(cs[0].Contradicting) != 1 {
		t.Fatalf("tcp_loss should lose its primary evidence: %+v", cs[0])
	}
	other := []Candidate{
		{ID: "tcp_loss", Score: 4, Entities: []Entity{{Label: "10.0.0.9:443"}}},
		{ID: "listen_overflow", Score: 4, Entities: []Entity{{Label: "listener port 36039 (backlog 8)"}}},
	}
	explainRetransmitsByListenOverflow(other)
	if other[0].Score != 4 {
		t.Fatalf("loss toward an unrelated endpoint must stay: %+v", other[0])
	}
}

func TestSynSentTowardAnOverflowingListenerIsNotAnUnreachableUpstream(t *testing.T) {
	cs := []Candidate{
		{ID: "upstream_unreachable", Score: 5, Entities: []Entity{{Label: "remote 127.0.0.1:38883"}}},
		{ID: "listen_overflow", Score: 4, Entities: []Entity{{Label: "listener port 38883 (backlog 8)"}}},
	}
	explainRetransmitsByListenOverflow(cs)
	if cs[0].Score != 3 {
		t.Fatalf("upstream_unreachable should rank below listen_overflow: %+v", cs[0])
	}
}

func TestListenerExplanationMatchesPortAndNetns(t *testing.T) {
	lo := &Candidate{ID: "listen_overflow", Score: 4, Entities: []Entity{{Label: "listener port 8080 (backlog 8) in netns of podapp"}}}
	same := &Candidate{ID: "upstream_unreachable", Score: 4, Entities: []Entity{{Label: "remote 127.0.0.1:8080 in netns of podapp"}}}
	other := &Candidate{ID: "upstream_unreachable", Score: 4, Entities: []Entity{{Label: "remote 127.0.0.1:8080 in netns of billing"}}}
	explainByListener(lo, same)
	explainByListener(lo, other)
	if same.Score != 2 {
		t.Fatalf("SYN_SENT to the overflowing listener in the same pod: score %v, want 2", same.Score)
	}
	if other.Score != 4 {
		t.Fatalf("SYN_SENT to port 8080 of another pod was explained away: score %v, want 4", other.Score)
	}
}
