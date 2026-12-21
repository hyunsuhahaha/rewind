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

// The in-kernel trigger switches banks by itself; the agent's next swap
// hands out the bank the kernel froze, and nothing fires again until the
// latch is released.
func TestKernelTriggerFreezes(t *testing.T) {
	k := loadForTest(t)
	if !k.KRingAvailable() {
		t.Fatalf("kernel ring not available: %s", k.KRingNote())
	}
	if err := k.SetConfig(baseConfig()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.KRingConfigure(8 << 20); err != nil {
		t.Fatal(err)
	}
	if err := k.KRingSetMode(true, true); err != nil {
		t.Fatal(err)
	}
	busy(200 * time.Millisecond)
	if _, ok := k.KTriggerPending(); ok {
		t.Fatal("fired before it was armed")
	}
	bank0 := k.KRingStatus(monoNow()).Bank
	// any run-queue wait >= 1 µs, 3 within 1 s: fires at once under load
	if err := k.KRingSetTrigger(KTriggerConfig{On: true, SchedNs: 1000, Count: 3, Window: time.Second}); err != nil {
		t.Fatal(err)
	}
	t0 := monoNow()
	var info KTriggerInfo
	for i := 0; i < 100; i++ {
		busy(20 * time.Millisecond)
		var ok bool
		if info, ok = k.KTriggerPending(); ok {
			break
		}
	}
	if info.FiredNs == 0 {
		t.Fatalf("in-kernel trigger did not fire: %+v", k.KRingStatus(monoNow()))
	}
	st := k.KRingStatus(monoNow())
	t.Logf("fired %+v after %.3f s; status %+v", info, float64(info.FiredNs-t0)/1e9, st)
	if info.Source != "sched" || info.ValueNs < 1000 || info.FiredNs < t0 {
		t.Fatalf("trigger info %+v", info)
	}
	if st.Bank == bank0 || st.Latch != "kernel" {
		t.Fatalf("kernel did not switch banks: bank %d → %d latch %s", bank0, st.Bank, st.Latch)
	}
	busy(100 * time.Millisecond) // the post bank fills meanwhile; the frozen one must not change
	var newest uint64
	sw, err := k.KRingSwap(50*time.Millisecond, func(rec []byte) {
		newest = max(newest, binary.LittleEndian.Uint64(rec[0:8]))
	})
	if err != nil {
		t.Fatal(err)
	}
	if sw.KernelTrigger == nil || sw.KernelTrigger.FiredNs != info.FiredNs || sw.Bank != bank0 {
		t.Fatalf("swap did not hand out the kernel's freeze: %+v", sw)
	}
	if sw.Records == 0 || newest > info.FiredNs+uint64(5*time.Millisecond) {
		t.Fatalf("frozen bank: %d records, newest %d vs fired %d", sw.Records, newest, info.FiredNs)
	}
	if st := k.KRingStatus(monoNow()); st.Bank != 1-bank0 || st.Latch != "kernel" {
		t.Fatalf("after take-over: %+v", st)
	}
	// held: no second fire; post swap is the agent's own
	busy(100 * time.Millisecond)
	if _, ok := k.KTriggerPending(); ok {
		t.Fatal("pending again while the agent holds the freeze")
	}
	post, err := k.KRingSwap(50*time.Millisecond, func([]byte) {})
	if err != nil || post.KernelTrigger != nil || post.Bank != 1-bank0 || post.Records == 0 {
		t.Fatalf("post swap %+v %v", post, err)
	}
	k.KRingRelease(false)
	if st := k.KRingStatus(monoNow()); st.Latch != "free" {
		t.Fatalf("release: %+v", st)
	}
	// re-armed: fires again
	for i := 0; i < 100; i++ {
		busy(20 * time.Millisecond)
		if _, ok := k.KTriggerPending(); ok {
			k.KRingRelease(true)
			return
		}
	}
	t.Fatal("did not fire again after release")
}

// A manual (agent) freeze takes the latch: the kernel cannot fire on top of it.
func TestKernelTriggerAgentHoldsLatch(t *testing.T) {
	k := loadForTest(t)
	if err := k.SetConfig(baseConfig()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.KRingConfigure(4 << 20); err != nil {
		t.Fatal(err)
	}
	if err := k.KRingSetMode(true, false); err != nil {
		t.Fatal(err)
	}
	busy(100 * time.Millisecond)
	if _, err := k.KRingSwap(50*time.Millisecond, func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	if err := k.KRingSetTrigger(KTriggerConfig{On: true, SchedNs: 1000, Count: 1, Window: time.Second}); err != nil {
		t.Fatal(err)
	}
	busy(300 * time.Millisecond)
	if st := k.KRingStatus(monoNow()); st.Latch != "agent" {
		t.Fatalf("latch %s while the agent holds a freeze", st.Latch)
	}
	if _, ok := k.KTriggerPending(); ok {
		t.Fatal("kernel fired over the agent's freeze")
	}
	k.KRingRelease(false)
	busy(100 * time.Millisecond)
	if _, ok := k.KTriggerPending(); !ok {
		t.Fatal("did not fire after the agent released")
	}
}
