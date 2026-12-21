package kbpf

import (
	"encoding/binary"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Runs against the real kernel: needs root (CAP_BPF, CAP_PERFMON) and
// REWIND_BPF_TEST=1. go test ./internal/kbpf/ -run Kernel -v
func loadForTest(t *testing.T) *Kernel {
	t.Helper()
	if os.Getenv("REWIND_BPF_TEST") != "1" {
		t.Skip("set REWIND_BPF_TEST=1 (root) to load the programs into the running kernel")
	}
	k, err := Load(Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Close)
	if _, failed := k.Attach(); len(failed) > 0 {
		for n, e := range failed {
			t.Logf("attach %s: %v", n, e)
		}
	}
	return k
}

func monoNow() uint64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint64(ts.Nano())
}

// busy makes context switches on every CPU for d.
func busy(d time.Duration) {
	var wg sync.WaitGroup
	stop := time.Now().Add(d)
	for i := 0; i < 4*runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				time.Sleep(50 * time.Microsecond)
			}
		}()
	}
	wg.Wait()
}

func baseConfig() Config {
	var c Config
	c.SchedThreshNs, c.BlockThreshNs = 5e6, 10e6
	c.SchedSampleN, c.BlockSampleN = 2000, 100
	c.TcpStateSampleN, c.TcpRetxSampleN = 1, 1
	c.EnabledMask = 0xf
	return c
}

func TestKernelRingSampledAndFull(t *testing.T) {
	k := loadForTest(t)
	if !k.KRingAvailable() {
		t.Fatalf("kernel ring not available: %s", k.KRingNote())
	}
	if err := k.SetConfig(baseConfig()); err != nil {
		t.Fatal(err)
	}
	slots, err := k.KRingConfigure(8 << 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ncpu %d slots/cpu %d kernel bytes %d", k.NCPU(), slots, KRingBytes(slots, k.NCPU()))

	count := func(full bool) (KRingSwapStats, []uint64) {
		if err := k.KRingSetMode(true, full); err != nil {
			t.Fatal(err)
		}
		t0 := monoNow()
		busy(500 * time.Millisecond)
		var ts []uint64
		st, err := k.KRingSwap(50*time.Millisecond, func(rec []byte) {
			ts = append(ts, binary.LittleEndian.Uint64(rec[0:8]))
			if typ := binary.LittleEndian.Uint32(rec[24:28]); typ < 1 || typ > 5 {
				t.Errorf("record type %d", typ)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range ts {
			if x < t0-1e9 {
				t.Errorf("record older than the run: %d < %d", x, t0)
				break
			}
		}
		return st, ts
	}
	sampled, _ := count(false)
	full, fullTs := count(true)
	t.Logf("sampled: %+v", sampled)
	t.Logf("full: records %d overwritten %d late %d incomplete %d wait %v read %v", full.Records, full.Overwritten,
		full.LateDropped, full.Incomplete, time.Duration(full.WaitNs), time.Duration(full.ReadNs))
	if full.Records == 0 || full.Records <= sampled.Records {
		t.Fatalf("full mode kept %d records, sampled %d: full must keep more", full.Records, sampled.Records)
	}
	if full.Incomplete != 0 {
		t.Errorf("incomplete reservations after the wait: %d", full.Incomplete)
	}
	_ = fullTs
	st := k.KRingStatus(monoNow())
	t.Logf("status after swap: %+v", st)

	// resize keeps the programs attached and starts empty
	if _, err := k.KRingConfigure(2 << 20); err != nil {
		t.Fatal(err)
	}
	busy(200 * time.Millisecond)
	st = k.KRingStatus(monoNow())
	if st.Records == 0 || st.Slots != KRingSlots(2<<20, k.NCPU()) {
		t.Fatalf("after resize: %+v", st)
	}
	t.Logf("after resize: %+v", st)
	if err := k.KRingFree(); err != nil {
		t.Fatal(err)
	}
	if mm := k.MapMemory(); mm["kr_ring"] != 0 {
		t.Fatalf("ring memory still accounted after free: %d", mm["kr_ring"])
	}
}
