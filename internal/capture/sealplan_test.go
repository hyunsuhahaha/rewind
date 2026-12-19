package capture

import (
	"strings"
	"sync"
	"testing"
	"time"

	"rewind/internal/sampler"
)

func TestPlanSeal(t *testing.T) {
	th := DefaultSealThresholds()
	hold := 2 * time.Minute
	cases := []struct {
		name string
		mode string
		hold time.Duration
		s    sampler.Sample
		ok   bool
		want string
	}{
		{"no sample", SealModeAuto, hold, sampler.Sample{}, false, SealModeRaw},
		{"idle", SealModeAuto, hold, sampler.Sample{CPUSome: 5}, true, SealModeRaw},
		{"cpu saturated", SealModeAuto, hold, sampler.Sample{CPUSome: 95, RunnablePerCPU: 3}, true, SealModeRaw},
		{"disk by io psi", SealModeAuto, hold, sampler.Sample{IOSome: 60}, true, sealModeHold},
		{"disk by util (async io, no psi)", SealModeAuto, hold, sampler.Sample{DiskUtil: 1, DiskQueue: 100}, true, sealModeHold},
		{"disk, holding off", SealModeAuto, 0, sampler.Sample{IOSome: 60}, true, SealModeCompress},
		{"cpu and disk", SealModeAuto, hold, sampler.Sample{CPUSome: 95, IOSome: 60}, true, sealModeHold},
		{"memory pressure", SealModeAuto, hold, sampler.Sample{MemSome: 40}, true, SealModeRaw},
		{"memory and disk", SealModeAuto, hold, sampler.Sample{MemSome: 40, DiskUtil: 1}, true, SealModeCompress},
		{"invalid io psi alone does not count", SealModeAuto, hold, sampler.Sample{IOSome: 100, Invalid: []string{sampler.SigPSIIO}}, true, SealModeRaw},
		{"fixed raw ignores pressure", SealModeRaw, hold, sampler.Sample{IOSome: 90}, true, SealModeRaw},
		{"fixed compress", SealModeCompress, hold, sampler.Sample{}, true, SealModeCompress},
	}
	for _, c := range cases {
		p := planSeal(c.mode, c.hold, th, c.s, c.ok)
		if p.Mode != c.want || p.Reason == "" {
			t.Errorf("%s: got %q (%s), want %q", c.name, p.Mode, p.Reason, c.want)
		}
	}
}

// fakeSampler hands out one new sample per call.
type fakeSampler struct {
	mu  sync.Mutex
	ts  uint64
	gen func(i int) sampler.Sample
}

func (f *fakeSampler) last() (sampler.Sample, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ts++
	s := f.gen(int(f.ts))
	s.TsMonoNs = f.ts
	return s, true
}

func TestHoldUntilCalm(t *testing.T) {
	th := DefaultSealThresholds()
	busy := sampler.Sample{IOSome: 80, DiskUtil: 1}
	quiet := sampler.Sample{IOSome: 1, DiskUtil: 0.05}

	// busy for 5 samples, then quiet: raw after CalmSamples quiet samples
	f := &fakeSampler{gen: func(i int) sampler.Sample {
		if i <= 5 {
			return busy
		}
		return quiet
	}}
	mode, why, _ := holdUntilCalm(th, time.Minute, time.Millisecond, f.last, nil)
	if mode != SealModeRaw || !strings.Contains(why, "calm") {
		t.Fatalf("calm disk: %s (%s)", mode, why)
	}
	if f.ts < 5+uint64(th.CalmSamples) {
		t.Fatalf("released after %d samples, before %d quiet ones", f.ts, th.CalmSamples)
	}

	// a quiet sample between busy ones does not release
	f = &fakeSampler{gen: func(i int) sampler.Sample {
		if i%2 == 0 {
			return quiet
		}
		return busy
	}}
	mode, why, held := holdUntilCalm(th, 50*time.Millisecond, time.Millisecond, f.last, nil)
	if mode != SealModeCompress || !strings.Contains(why, "deadline") || held < 50*time.Millisecond {
		t.Fatalf("flapping disk: %s (%s) after %v", mode, why, held)
	}

	// shutdown while holding
	stop := make(chan struct{})
	close(stop)
	f = &fakeSampler{gen: func(int) sampler.Sample { return busy }}
	mode, why, _ = holdUntilCalm(th, time.Hour, time.Millisecond, f.last, stop)
	if mode != SealModeCompress || !strings.Contains(why, "stopping") {
		t.Fatalf("shutdown: %s (%s)", mode, why)
	}
}

func TestBusyGatesMaterialize(t *testing.T) {
	th := DefaultSealThresholds()
	for _, c := range []struct {
		s    sampler.Sample
		busy bool
	}{
		{sampler.Sample{}, false},
		{sampler.Sample{IOSome: 5, DiskUtil: 0.3, CPUSome: 10}, false},
		{sampler.Sample{IOSome: 30}, true},
		{sampler.Sample{DiskUtil: 0.99}, true},
		{sampler.Sample{MemSome: 20}, true},
		{sampler.Sample{CPUSome: 90}, true},
		{sampler.Sample{CPUSome: 90, Invalid: []string{sampler.SigPSICPU}}, false},
	} {
		if got := th.busy(c.s); got != c.busy {
			t.Errorf("%+v: busy=%v, want %v", c.s, got, c.busy)
		}
	}
}
