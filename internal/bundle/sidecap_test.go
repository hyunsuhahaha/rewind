package bundle

import (
	"testing"

	"rewind/internal/sampler"
)

func bigSamples(n int) []sampler.Sample {
	out := make([]sampler.Sample, n)
	for i := range out {
		out[i] = sampler.Sample{TsMonoNs: uint64(i) * 1e9, IntervalSec: 1, Sources: map[string]sampler.SourceDelta{}}
		out[i].Sched.Buckets = make([]uint64, 32)
		out[i].Block.Buckets = make([]uint64, 32)
		for j := range out[i].Sched.Buckets {
			out[i].Sched.Buckets[j] = uint64(i*j + 1)
		}
	}
	return out
}

func filesTotal(m Manifest) (n int64) {
	for _, f := range m.Files {
		n += f.Bytes
	}
	return n
}

// metrics.json (and keyframes, state summary) count against the
// per-incident cap: the events get what the side files leave.
func TestByteCapCountsSideFiles(t *testing.T) {
	small, _ := makeInput(t, 4000)
	big, _ := makeInput(t, 4000)
	big.Samples = bigSamples(300)
	l := lim(t)
	l.MaxIncidentBytes = analysisReserve + 400<<10
	_, ms, err := Write(l, small, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, mb, err := Write(l, big, nil)
	if err != nil {
		t.Fatal(err)
	}
	var metrics int64
	for _, f := range mb.Files {
		if f.Name == "metrics.json" {
			metrics = f.Bytes
		}
	}
	if metrics < 100<<10 {
		t.Fatalf("test setup: metrics.json only %d bytes", metrics)
	}
	if mb.Observation.Pre.Events >= ms.Observation.Pre.Events {
		t.Fatalf("large metrics.json did not reduce the event budget: pre %d vs %d", mb.Observation.Pre.Events, ms.Observation.Pre.Events)
	}
	if got := filesTotal(mb); got > l.MaxIncidentBytes || mb.Loss.SizeCapOvershootBytes != 0 {
		t.Fatalf("bundle %d bytes over cap %d (overshoot %d)", got, l.MaxIncidentBytes, mb.Loss.SizeCapOvershootBytes)
	}
}

// Side files larger than the cap: events keep a floor share and the
// overshoot is recorded in the manifest instead of being hidden.
func TestByteCapOvershootRecorded(t *testing.T) {
	in, _ := makeInput(t, 2000)
	in.Samples = bigSamples(600)
	l := lim(t)
	l.MaxIncidentBytes = 128 << 10 // below the analysis reserve: half for events + side files
	_, m, err := Write(l, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Observation.Pre.Events == 0 {
		t.Fatal("events dropped entirely")
	}
	if over := filesTotal(m) - l.MaxIncidentBytes; over <= 0 || m.Loss.SizeCapOvershootBytes != over {
		t.Fatalf("overshoot %d recorded as %d", over, m.Loss.SizeCapOvershootBytes)
	}
}
