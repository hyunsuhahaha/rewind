package sampler

import (
	"errors"
	"testing"

	"rewind/internal/kbpf"
	"rewind/internal/sysinfo"
)

type fakeKernel struct{}

func (fakeKernel) ReadStats() (kbpf.Stats, error) { return kbpf.Stats{}, nil }
func (fakeKernel) ReadHists() (kbpf.Hists, error) { return kbpf.Hists{}, nil }

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// A failed procfs read keeps the previous cumulative value and marks the
// signal invalid for that tick. Before, the zero value wrapped the uint64
// delta and PSI read as 100% for the failed tick and the next one.
func TestReadFailureMarksSignalInvalid(t *testing.T) {
	oldPSI, oldTCP, oldCPU := readPSI, readTCP, readCPUTimes
	defer func() { readPSI, readTCP, readCPUTimes = oldPSI, oldTCP, oldCPU }()
	fail := false
	readPSI = func(res string) (sysinfo.PSI, error) {
		if fail && res == "cpu" {
			return sysinfo.PSI{}, errors.New("read error")
		}
		return sysinfo.PSI{SomeTotalUs: 5e9, FullTotalUs: 1e9}, nil // constant: 0% stalled
	}
	readTCP = func() (sysinfo.TCPCounters, error) {
		if fail {
			return sysinfo.TCPCounters{}, errors.New("read error")
		}
		return sysinfo.TCPCounters{OutSegs: 1000, RetransSegs: 10}, nil
	}
	readCPUTimes = func() (sysinfo.CPUTimes, error) { return sysinfo.CPUTimes{}, nil }
	s := New(fakeKernel{}, 1, 10, nil)
	s.ProcSource = func(b []sysinfo.ProcCPU) []sysinfo.ProcCPU { return b }
	if _, ok := s.Tick("normal", false); ok {
		t.Fatal("first tick must only prime the deltas")
	}
	fail = true
	smp, ok := s.Tick("normal", false)
	if !ok {
		t.Fatal("tick failed")
	}
	if smp.CPUSome != 0 || !contains(smp.Invalid, SigPSICPU) || smp.Valid(SigPSICPU) != 0 {
		t.Fatalf("failed PSI read: cpu_some=%v invalid=%v", smp.CPUSome, smp.Invalid)
	}
	if contains(smp.Invalid, SigPSIIO) || smp.TCPOutSegs != 0 || !contains(smp.Invalid, SigTCPSNMP) {
		t.Fatalf("io psi must stay valid, tcp invalid: %+v", smp)
	}
	fail = false
	smp, _ = s.Tick("normal", false)
	if smp.CPUSome != 0 || len(smp.Invalid) != 0 {
		t.Fatalf("tick after the failure: cpu_some=%v invalid=%v (delta from the zero value?)", smp.CPUSome, smp.Invalid)
	}
	if smp.TCPOutSegs != 0 || smp.TCPRetransSegs != 0 {
		t.Fatalf("tcp delta after the failure: %d/%d", smp.TCPOutSegs, smp.TCPRetransSegs)
	}
	errs := s.ReadErrors()
	if errs[SigPSICPU] != 1 || errs[SigTCPSNMP] != 1 || errs[SigPSIIO] != 0 {
		t.Fatalf("read errors %v", errs)
	}
}
