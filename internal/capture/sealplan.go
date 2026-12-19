package capture

import (
	"fmt"
	"slices"
	"time"

	"rewind/internal/sampler"
)

// Dynamic seal: how to persist an incident is chosen from what the node is
// short of when the capture ends, so the observer does not spend the
// saturated resource (docs/dynamic-seal.md, docs/research/poc-prior-art.md B).
//
//	memory pressure      -> seal now: the frozen event chunks (up to 64 MiB)
//	                        are released as soon as the seal is written;
//	                        compressed if the disk is also saturated
//	disk saturated       -> hold in memory, write nothing; seal when the
//	                        disk has been calm for a few seconds, or
//	                        compressed at the hold deadline / on shutdown
//	otherwise (cpu, net) -> raw seal now (least CPU)
//
// The decision reads the sampler's measured pressure, not the trigger's
// name: a cpu_saturation trigger can fire while the disk is saturated too.

const (
	SealModeAuto     = "auto"
	SealModeRaw      = "raw"
	SealModeCompress = "compress"
	sealModeHold     = "hold" // auto only: decided per incident
)

// SealThresholds: when a resource counts as saturated for the decision.
type SealThresholds struct {
	IOSomePct  float64 // I/O PSI some, % of the last interval
	DiskUtil   float64 // busiest disk utilisation, 0..1
	DiskQueue  float64 // busiest disk average queue depth
	MemSomePct float64 // memory PSI some, %
	CPUSomePct float64 // CPU PSI some, % (reason only: CPU never changes the mode)
	// CalmRatio: the disk is calm again when I/O PSI and utilisation are
	// below CalmRatio x their thresholds, for CalmSamples samples in a row.
	CalmRatio   float64
	CalmSamples int
}

func DefaultSealThresholds() SealThresholds {
	return SealThresholds{IOSomePct: 20, DiskUtil: 0.9, DiskQueue: 8, MemSomePct: 10, CPUSomePct: 50, CalmRatio: 0.5, CalmSamples: 3}
}

type sealPlan struct {
	Mode   string // raw | compress | hold
	Reason string
}

func valid(s sampler.Sample, sig string) bool { return !slices.Contains(s.Invalid, sig) }

func (t SealThresholds) diskSaturated(s sampler.Sample) bool {
	io := valid(s, sampler.SigPSIIO) && s.IOSome >= t.IOSomePct
	dev := s.DiskUtil >= t.DiskUtil || s.DiskQueue >= t.DiskQueue
	return io || dev
}

func (t SealThresholds) memPressure(s sampler.Sample) bool {
	return valid(s, sampler.SigPSIMem) && s.MemSome >= t.MemSomePct
}

func (t SealThresholds) diskCalm(s sampler.Sample) bool {
	r := t.CalmRatio
	return s.IOSome < t.IOSomePct*r && s.DiskUtil < t.DiskUtil*r && s.DiskQueue < t.DiskQueue*r
}

// busy: any resource saturated. Materialisation (the deferred, expensive
// half of the seal) waits while the node is busy: "no incident for a while"
// alone let it run in the middle of a fault that no longer triggered
// (experiment O: 16 MB / 68k writes during a disk fault).
func (t SealThresholds) busy(s sampler.Sample) bool {
	return t.diskSaturated(s) || t.memPressure(s) || (valid(s, sampler.SigPSICPU) && s.CPUSome >= t.CPUSomePct)
}

// planSeal picks the seal mode for one incident. Without a sample (sampler
// not started, read failures) it falls back to the raw seal.
func planSeal(mode string, holdMax time.Duration, t SealThresholds, s sampler.Sample, ok bool) sealPlan {
	switch mode {
	case SealModeRaw, SealModeCompress:
		return sealPlan{Mode: mode, Reason: "fixed mode " + mode}
	}
	if !ok {
		return sealPlan{Mode: SealModeRaw, Reason: "no sample: default raw seal"}
	}
	disk, mem := t.diskSaturated(s), t.memPressure(s)
	what := fmt.Sprintf("io_some=%.0f%% disk_util=%.2f queue=%.1f mem_some=%.0f%% cpu_some=%.0f%%", s.IOSome, s.DiskUtil, s.DiskQueue, s.MemSome, s.CPUSome)
	switch {
	case mem && disk:
		return sealPlan{Mode: SealModeCompress, Reason: "memory pressure and disk saturated: seal now to release the buffers, compressed to write fewer bytes (" + what + ")"}
	case mem:
		return sealPlan{Mode: SealModeRaw, Reason: "memory pressure: seal now to release the buffers (" + what + ")"}
	case disk && holdMax > 0:
		return sealPlan{Mode: sealModeHold, Reason: "disk saturated: hold in memory until the disk is calm (" + what + ")"}
	case disk:
		return sealPlan{Mode: SealModeCompress, Reason: "disk saturated, holding disabled: compressed seal (" + what + ")"}
	case valid(s, sampler.SigPSICPU) && s.CPUSome >= t.CPUSomePct:
		return sealPlan{Mode: SealModeRaw, Reason: "cpu saturated: raw seal, least CPU (" + what + ")"}
	}
	return sealPlan{Mode: SealModeRaw, Reason: "no resource saturated: raw seal (" + what + ")"}
}

// holdUntilCalm waits while the disk is saturated. It returns the mode to
// seal with once it stops waiting: raw when the disk calmed down (it is no
// longer the scarce resource), compressed at the deadline or when told to
// stop (the disk is still busy, so write as few bytes as possible).
func holdUntilCalm(t SealThresholds, holdMax time.Duration, poll time.Duration, last func() (sampler.Sample, bool), stop <-chan struct{}) (mode, why string, held time.Duration) {
	t0 := time.Now()
	deadline := time.NewTimer(holdMax)
	defer deadline.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	var lastTs uint64
	calm := 0
	for {
		select {
		case <-stop:
			return SealModeCompress, "agent stopping while holding: compressed seal", time.Since(t0)
		case <-deadline.C:
			return SealModeCompress, "disk still saturated at the hold deadline: compressed seal", time.Since(t0)
		case <-tick.C:
			s, ok := last()
			if !ok || s.TsMonoNs == lastTs {
				continue
			}
			lastTs = s.TsMonoNs
			if t.diskCalm(s) && valid(s, sampler.SigPSIIO) {
				calm++
			} else {
				calm = 0
			}
			if calm >= max(t.CalmSamples, 1) {
				return SealModeRaw, fmt.Sprintf("disk calm for %d samples: raw seal", calm), time.Since(t0)
			}
		}
	}
}
