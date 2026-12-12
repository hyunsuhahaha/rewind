package analysis

import (
	"testing"

	"rewind/internal/bundle"
	"rewind/internal/sampler"
	"rewind/internal/trigger"
)

// SYNTHETIC samples: these tests exercise rules, they are not evidence.
func samples(n int, f func(i int, s *sampler.Sample)) []sampler.Sample {
	out := make([]sampler.Sample, n)
	for i := range out {
		out[i] = sampler.Sample{TsMonoNs: uint64(i) * 1e9, IntervalSec: 1, Sources: map[string]sampler.SourceDelta{}}
		f(i, &out[i])
	}
	return out
}

func manifest(trigAt int) bundle.Manifest {
	return bundle.Manifest{IncidentID: "test", DataOrigin: bundle.OriginSynthetic,
		Trigger: trigger.Trigger{Type: "manual", TsMonoNs: uint64(trigAt) * 1e9}}
}

func emptyAggs() *aggs {
	return &aggs{tasks: map[[2]uint64]*taskAgg{}, perCPU: map[uint32]int{}, devs: map[string]*devAgg{},
		issuers: map[string]*Issuer{}, conns: map[string]*connAgg{}, trans: map[string]int{}}
}

func TestFlatSignalsAreUnknown(t *testing.T) {
	ss := samples(90, func(i int, s *sampler.Sample) { s.CPUSome, s.CPUUtil, s.RunnablePerCPU = 10, .2, .5 })
	r := analyze(manifest(60), ss, emptyAggs(), nil)
	if r.Verdict != "unknown" {
		t.Fatalf("verdict %q on flat data, want unknown: %s", r.Verdict, r.Summary)
	}
}

func TestCPUContentionSupported(t *testing.T) {
	ss := samples(90, func(i int, s *sampler.Sample) {
		s.CPUSome, s.CPUUtil, s.RunnablePerCPU, s.Sched.P99Us, s.Sched.Count = 10, .2, .5, 2048, 1000
		if i >= 58 {
			s.CPUSome, s.CPUUtil, s.RunnablePerCPU, s.Sched.P99Us = 90, 1, 3.5, 65536
		}
	})
	r := analyze(manifest(60), ss, emptyAggs(), nil)
	if r.Candidates[0].ID != "cpu_contention" || r.Candidates[0].Verdict != "supported" {
		t.Fatalf("top = %+v", r.Candidates[0])
	}
	for _, c := range r.Candidates[1:] {
		if c.Verdict != "not_supported" {
			t.Fatalf("unrelated candidate %s = %s", c.ID, c.Verdict)
		}
	}
}

func TestHighPSIBaselineDoesNotHideSaturation(t *testing.T) {
	// host where CPU PSI is already ~75% at rest (observed on WSL2)
	ss := samples(90, func(i int, s *sampler.Sample) {
		s.CPUSome, s.CPUUtil, s.RunnablePerCPU, s.Sched.P99Us, s.Sched.Count = 75, .25, .8, 16384, 1000
		if i >= 58 {
			s.CPUSome, s.CPUUtil, s.RunnablePerCPU, s.Sched.P99Us = 85, 1, 3.3, 65536
		}
	})
	r := analyze(manifest(60), ss, emptyAggs(), nil)
	if r.Candidates[0].ID != "cpu_contention" || r.Candidates[0].Verdict == "not_supported" {
		t.Fatalf("top = %+v", r.Candidates[0])
	}
}

func TestBaselineExcludesIncident(t *testing.T) {
	// the signal is high only after the trigger: baseline must not include it
	ss := samples(90, func(i int, s *sampler.Sample) {
		s.IOSome = 1
		if i >= 55 {
			s.IOSome = 80
		}
	})
	r := analyze(manifest(60), ss, emptyAggs(), nil)
	for _, sig := range r.Details.Signals {
		if sig.Name == "psi_io_some" && sig.Baseline != 1 {
			t.Fatalf("baseline contaminated: %+v", sig)
		}
	}
}

func TestAsyncDiskSaturationWithoutPSI(t *testing.T) {
	// libaio-style saturation: deep queue, busy device, I/O PSI ~0 (observed in experiment B)
	ss := samples(90, func(i int, s *sampler.Sample) {
		s.DiskDevice, s.DiskQueue, s.DiskUtil, s.Block.P99Us, s.Block.Count = "sdd", 0.1, 0.05, 2048, 10
		if i >= 58 {
			s.DiskQueue, s.DiskUtil, s.Block.P99Us, s.Block.Count = 60, 1, 16384, 40000
		}
	})
	r := analyze(manifest(60), ss, emptyAggs(), nil)
	if r.Candidates[0].ID != "disk_saturation" || r.Candidates[0].Verdict != "supported" {
		t.Fatalf("top = %+v", r.Candidates[0])
	}
}
