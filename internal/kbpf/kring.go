package kbpf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// Kernel history ring (bpf/rewind.bpf.c, RW_KRING): instead of streaming
// every kept event to user space, each CPU overwrites its own sub-ring of
// one of two banks. Freezing a bank = pointing writers at the other bank;
// the frozen one is then read through mmap. See docs/kernel-ring.md.

// RecordSize mirrors sizeof(struct rw_event).
const RecordSize = 104

// KRingMinSlots is the smallest sub-ring (records per CPU per bank).
const KRingMinSlots = 256

const (
	bpfFMmapable = 1 << 10 // BPF_F_MMAPABLE
	bpfFInnerMap = 1 << 12 // BPF_F_INNER_MAP
)

type krObjects struct {
	KrRings *ebpf.Map `ebpf:"kr_rings"`
	KrHeads *ebpf.Map `ebpf:"kr_heads"`
	KrCtl   *ebpf.Map `ebpf:"kr_ctl"`
}

// krCtl mirrors struct rw_kr_ctl, read and written through the mapping.
type krCtl struct {
	Bank     uint64
	Latch    uint64
	FiredNs  uint64
	ValueNs  uint64
	WinStart uint64
	Hits     uint64
	Src      uint32
	CPU      uint32
	Tgid     uint32
	Tid      uint32
	Comm     [16]byte
}

// latch values (enum rw_kr_latch)
const (
	klFree   = 0
	klKernel = 1
	klAgent  = 2
)

// KTriggerConfig is the in-kernel trigger: Count measurements at or over a
// threshold within Window freeze the ring from inside the BPF program.
// A zero threshold leaves that source out; On=false disarms it.
type KTriggerConfig struct {
	On      bool
	SchedNs uint64
	BlockNs uint64
	Window  time.Duration
	Count   uint32
}

// KTriggerInfo describes a freeze made by the in-kernel trigger.
type KTriggerInfo struct {
	FiredNs uint64 `json:"fired_mono_ns"` // the bank switch, CLOCK_MONOTONIC
	Source  string `json:"source"`        // sched | block
	ValueNs uint64 `json:"value_ns"`      // the measurement that fired it
	CPU     uint32 `json:"cpu"`
	Tgid    uint32 `json:"pid"`
	Tid     uint32 `json:"tid"`
	Comm    string `json:"comm"`
}

// krHead mirrors struct rw_kr_head (padded to a cache line).
type krHead struct {
	Head uint64
	Done uint64
	_    [6]uint64
}

// kring is the agent-side state of the ring. Guarded by Kernel.cfgMu.
type kring struct {
	objs  krObjects
	ncpu  int
	inner *ebpf.Map
	mem   []byte // mmap of inner (read-only)
	slots uint32 // per CPU per bank
	on    bool
	full  bool
	// ctl: mapping of kr_ctl (bank, latch, in-kernel trigger state). held:
	// the agent holds the latch (it froze a bank, or took over a freeze the
	// kernel made) until KRingRelease.
	ctlMem []byte
	ctl    *krCtl
	held   bool
	kt     KTriggerConfig
	// consumed[bank][cpu]: head value up to which a bank's sub-ring was
	// already handed out (or reset); older records are stale
	consumed [2][]uint64
}

func (kr *kring) bank() uint32 {
	if kr.ctl == nil {
		return 0
	}
	return uint32(atomic.LoadUint64(&kr.ctl.Bank) & 1)
}

// ctlInit maps kr_ctl read-write. Caller holds cfgMu.
func (kr *kring) ctlInit() error {
	if kr.ctl != nil {
		return nil
	}
	size := unix.Getpagesize()
	mem, err := unix.Mmap(kr.objs.KrCtl.FD(), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("mmap kr_ctl: %w", err)
	}
	kr.ctlMem, kr.ctl = mem, (*krCtl)(unsafe.Pointer(&mem[0]))
	return nil
}

// KRingAvailable reports whether the loaded object has the kernel ring.
func (k *Kernel) KRingAvailable() bool { return k.kr != nil }

// KRingNote explains why the kernel ring is not available, if it is not.
func (k *Kernel) KRingNote() string { return k.krNote }

// KRingSlots returns the records per CPU per bank for a per-bank budget.
func KRingSlots(bytesPerBank uint64, ncpu int) uint32 {
	per := bytesPerBank / RecordSize / uint64(max(1, ncpu))
	if per < KRingMinSlots {
		return KRingMinSlots
	}
	if per > 1<<26 {
		per = 1 << 26
	}
	return uint32(1) << (bits.Len64(per) - 1) // round down to a power of two
}

// KRingBytes is the kernel memory of a ring with slots per CPU per bank
// (both banks).
func KRingBytes(slots uint32, ncpu int) uint64 {
	return 2 * uint64(ncpu) * uint64(slots) * RecordSize
}

// NCPU is the number of possible CPUs the ring is laid out for.
func (k *Kernel) NCPU() int { return k.ncpu }

// KRingConfigure installs a new, empty ring of slots records per CPU per
// bank (rounded by KRingSlots) and turns recording into it on or off.
// Replacing the ring discards its history: writers are switched off first,
// and the old array is released once in-flight writers left it.
func (k *Kernel) KRingConfigure(bytesPerBank uint64) (uint32, error) {
	if k.kr == nil {
		return 0, errors.New("kernel ring not available: " + k.krNote)
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	kr := k.kr
	slots := KRingSlots(bytesPerBank, kr.ncpu)
	if kr.inner != nil && kr.slots == slots {
		return slots, nil
	}
	wasOn := kr.on
	if kr.inner != nil {
		kr.on = false
		if err := k.writeConfig(); err != nil {
			return 0, err
		}
		time.Sleep(10 * time.Millisecond) // writers that saw kr_on finish
		k.krFreeInner()
	}
	if err := kr.ctlInit(); err != nil {
		return 0, err
	}
	entries := uint64(2) * uint64(kr.ncpu) * uint64(slots)
	if entries > 1<<32-1 {
		return 0, fmt.Errorf("kernel ring too large: %d records", entries)
	}
	inner, err := ebpf.NewMap(&ebpf.MapSpec{
		Name: "kr_ring", Type: ebpf.Array, KeySize: 4, ValueSize: RecordSize,
		MaxEntries: uint32(entries), Flags: bpfFMmapable | bpfFInnerMap,
	})
	if err != nil {
		return 0, fmt.Errorf("create kernel ring (%d MiB): %w", KRingBytes(slots, kr.ncpu)>>20, err)
	}
	size := int(entries) * RecordSize
	if pg := unix.Getpagesize(); size%pg != 0 {
		size += pg - size%pg
	}
	mem, err := unix.Mmap(inner.FD(), 0, size, unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		inner.Close()
		return 0, fmt.Errorf("mmap kernel ring: %w", err)
	}
	zero := make([]krHead, 1)
	for i := 0; i < 2*kr.ncpu; i++ {
		if err := kr.objs.KrHeads.Update(uint32(i), zero[0], ebpf.UpdateAny); err != nil {
			unix.Munmap(mem)
			inner.Close()
			return 0, err
		}
	}
	if err := kr.objs.KrRings.Update(uint32(0), inner, ebpf.UpdateAny); err != nil {
		unix.Munmap(mem)
		inner.Close()
		return 0, fmt.Errorf("install kernel ring: %w", err)
	}
	kr.inner, kr.mem, kr.slots = inner, mem, slots
	// new ring, nothing frozen: bank 0, trigger armed
	*kr.ctl = krCtl{}
	kr.held = false
	for b := range kr.consumed {
		kr.consumed[b] = make([]uint64, kr.ncpu)
	}
	kr.on = wasOn
	return slots, k.writeConfig()
}

// krFreeInner removes the ring from the outer map and releases it. Caller
// holds cfgMu and has switched writers off.
func (k *Kernel) krFreeInner() {
	kr := k.kr
	_ = kr.objs.KrRings.Delete(uint32(0))
	if kr.mem != nil {
		unix.Munmap(kr.mem)
	}
	if kr.inner != nil {
		kr.inner.Close()
	}
	kr.inner, kr.mem, kr.slots = nil, nil, 0
}

// KRingSetMode turns recording into the kernel ring on or off, and full
// recording (thresholds and sampling bypassed) on or off. While on, events
// are not streamed through the ring buffer.
func (k *Kernel) KRingSetMode(on, full bool) error {
	if k.kr == nil {
		if on {
			return errors.New("kernel ring not available: " + k.krNote)
		}
		return nil
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	if on && k.kr.inner == nil {
		return errors.New("kernel ring has no buffer: configure a size first")
	}
	if !on && k.kr.on {
		// writers move to the ring buffer; what the ring holds is stale from now
		defer func() {
			for b := range k.kr.consumed {
				for i := range k.kr.consumed[b] {
					h, _ := k.krHead(uint32(b), i)
					k.kr.consumed[b][i] = h.Head
				}
			}
		}()
	}
	k.kr.on, k.kr.full = on, full
	return k.writeConfig()
}

// KRingFree switches the ring off and releases its memory.
func (k *Kernel) KRingFree() error {
	if k.kr == nil {
		return nil
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	k.kr.on = false
	if err := k.writeConfig(); err != nil {
		return err
	}
	if k.kr.inner != nil {
		time.Sleep(10 * time.Millisecond)
		k.krFreeInner()
	}
	return nil
}

func (k *Kernel) krHead(bank uint32, cpu int) (krHead, error) {
	var h krHead
	err := k.kr.objs.KrHeads.Lookup(bank*uint32(k.kr.ncpu)+uint32(cpu), &h)
	return h, err
}

// ktInfo waits (at most wait) for the in-kernel trigger to finish its
// switch and reads what fired it. Caller holds cfgMu.
func (kr *kring) ktInfo(wait time.Duration) (KTriggerInfo, error) {
	t0 := time.Now()
	for {
		if f := atomic.LoadUint64(&kr.ctl.FiredNs); f != 0 {
			c := kr.ctl
			comm := c.Comm[:]
			if i := bytes.IndexByte(comm, 0); i >= 0 {
				comm = comm[:i]
			}
			src := "sched"
			if c.Src == 1 {
				src = "block"
			}
			return KTriggerInfo{FiredNs: f, Source: src, ValueNs: c.ValueNs, CPU: c.CPU, Tgid: c.Tgid, Tid: c.Tid, Comm: string(comm)}, nil
		}
		if time.Since(t0) >= wait {
			return KTriggerInfo{}, errors.New("in-kernel trigger took the latch but did not finish the bank switch")
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// KTriggerPending reports a freeze made by the in-kernel trigger that the
// agent has not taken over yet (KRingSwap takes it over).
func (k *Kernel) KTriggerPending() (KTriggerInfo, bool) {
	if k.kr == nil {
		return KTriggerInfo{}, false
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	kr := k.kr
	if kr.ctl == nil || kr.held || atomic.LoadUint64(&kr.ctl.Latch) != klKernel || atomic.LoadUint64(&kr.ctl.FiredNs) == 0 {
		return KTriggerInfo{}, false
	}
	info, err := kr.ktInfo(0)
	return info, err == nil
}

// KRingRelease ends the agent's freeze: the next KRingSwap (or the
// in-kernel trigger) may freeze again. A kernel freeze the agent has not
// taken over is kept for it (KTriggerPending) unless drop is set; dropped,
// its bank's records are marked handed out.
func (k *Kernel) KRingRelease(drop bool) {
	if k.kr == nil {
		return
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	kr := k.kr
	if kr.ctl == nil {
		return
	}
	l := atomic.LoadUint64(&kr.ctl.Latch)
	if l == klFree || (!kr.held && l == klKernel && !drop) {
		kr.held = false
		return
	}
	if !kr.held && l == klKernel && kr.inner != nil {
		frozen := kr.bank() ^ 1
		for i := range kr.consumed[frozen] {
			if h, err := k.krHead(frozen, i); err == nil {
				kr.consumed[frozen][i] = h.Head
			}
		}
	}
	atomic.StoreUint64(&kr.ctl.Hits, 0)
	atomic.StoreUint64(&kr.ctl.WinStart, 0)
	atomic.StoreUint64(&kr.ctl.FiredNs, 0)
	atomic.StoreUint64(&kr.ctl.Latch, klFree)
	kr.held = false
}

// KRingSetTrigger installs the in-kernel trigger (effective only while
// recording into the kernel ring).
func (k *Kernel) KRingSetTrigger(t KTriggerConfig) error {
	if k.kr == nil {
		if t.On {
			return errors.New("kernel ring not available: " + k.krNote)
		}
		return nil
	}
	if t.On && (t.Count == 0 || t.Window <= 0 || (t.SchedNs == 0 && t.BlockNs == 0)) {
		return errors.New("in-kernel trigger needs a count, a window and at least one threshold")
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	k.kr.kt = t
	return k.writeConfig()
}

// KRingSwapStats describes one bank handed out by KRingSwap.
type KRingSwapStats struct {
	Bank    uint32 `json:"bank"`
	Records int    `json:"records"`
	// Overwritten: records written into the bank since it was last handed
	// out that the sub-rings had already overwritten (history older than
	// the ring holds). Normal ageing, not a failure.
	Overwritten uint64 `json:"overwritten"`
	// LateDropped: records dropped because a writer that still saw the old
	// bank reserved slots while it was being read (the oldest slots of a
	// full sub-ring may hold new data).
	LateDropped uint64 `json:"late_dropped"`
	// Incomplete: reservations still not completed when the wait timed out;
	// those slots are skipped.
	Incomplete uint64 `json:"incomplete"`
	// KernelTrigger: the bank was frozen by the in-kernel trigger, not by
	// this call (pre window only)
	KernelTrigger *KTriggerInfo `json:"kernel_trigger,omitempty"`
	WaitNs        int64         `json:"wait_ns"`
	ReadNs        int64         `json:"read_ns"`
	OldestTs      []uint64      `json:"oldest_ts_per_cpu"`
	Slots         uint32        `json:"slots_per_cpu"`
	Wait          time.Duration `json:"-"`
}

// KRingSwap points writers at the other bank, waits (at most wait) for
// writers still inside the previous one, and calls fn for every record it
// holds that was not handed out before, CPU by CPU, oldest first within a
// CPU. rec is a view into the mapping: copy what you keep.
func (k *Kernel) KRingSwap(wait time.Duration, fn func(rec []byte)) (KRingSwapStats, error) {
	if k.kr == nil {
		return KRingSwapStats{}, errors.New("kernel ring not available: " + k.krNote)
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	kr := k.kr
	if kr.inner == nil {
		return KRingSwapStats{}, errors.New("kernel ring has no buffer")
	}
	var st KRingSwapStats
	var old uint32
	flip := func() uint32 {
		b := atomic.LoadUint64(&kr.ctl.Bank) & 1
		atomic.StoreUint64(&kr.ctl.Bank, b^1)
		return uint32(b)
	}
	switch {
	case kr.held: // post window: the agent already holds the latch
		old = flip()
	case atomic.CompareAndSwapUint64(&kr.ctl.Latch, klFree, klAgent):
		old = flip()
	case atomic.LoadUint64(&kr.ctl.Latch) == klKernel:
		// the in-kernel trigger switched banks already: hand out the frozen one
		info, err := kr.ktInfo(10 * time.Millisecond)
		if err != nil {
			return st, err
		}
		st.KernelTrigger = &info
		old = kr.bank() ^ 1
	default: // agent latch left by an earlier run of this process: take it over
		old = flip()
	}
	kr.held = true
	st.Bank, st.Slots, st.OldestTs = old, kr.slots, make([]uint64, kr.ncpu)
	t0 := time.Now()
	heads := make([]krHead, kr.ncpu)
	for {
		pending := false
		for i := 0; i < kr.ncpu; i++ {
			h, err := k.krHead(old, i)
			if err != nil {
				return st, err
			}
			heads[i] = h
			if h.Done < h.Head {
				pending = true
			}
		}
		if !pending || time.Since(t0) >= wait {
			break
		}
		time.Sleep(200 * time.Microsecond)
	}
	st.WaitNs = int64(time.Since(t0))
	t1 := time.Now()
	slots := uint64(kr.slots)
	for i := 0; i < kr.ncpu; i++ {
		h1 := heads[i].Head
		from := kr.consumed[old][i]
		if h1 > slots && h1-slots > from {
			st.Overwritten += h1 - slots - from
			from = h1 - slots
		}
		// reservations not completed in time: their slots are the newest
		// ones and may be half written
		to := h1
		if inc := heads[i].Head - heads[i].Done; inc > 0 {
			st.Incomplete += inc
			to = h1 - min(inc, h1-from)
		}
		// a writer that read the old bank before the switch may reserve
		// after h1 was read: those slots overwrite the oldest records of a
		// full sub-ring. Re-read the head after copying and drop them.
		cpuRecs := make([][]byte, 0, to-from)
		base := uint64(old)*uint64(kr.ncpu)*slots + uint64(i)*slots
		for n := from; n < to; n++ {
			off := (base + n%slots) * RecordSize
			cpuRecs = append(cpuRecs, kr.mem[off:off+RecordSize])
		}
		h2, err := k.krHead(old, i)
		if err != nil {
			return st, err
		}
		skip := 0
		if h2.Head > h1 && h2.Head > slots {
			if lim := h2.Head - slots; lim > from {
				skip = int(min(lim-from, uint64(len(cpuRecs))))
				st.LateDropped += uint64(skip)
			}
		}
		for j, rec := range cpuRecs[skip:] {
			if j == 0 {
				st.OldestTs[i] = binary.LittleEndian.Uint64(rec[0:8])
			}
			if binary.LittleEndian.Uint64(rec[0:8]) == 0 {
				continue // never written
			}
			fn(rec)
			st.Records++
		}
		kr.consumed[old][i] = max(h2.Head, h1)
	}
	st.ReadNs = int64(time.Since(t1))
	return st, nil
}

// KRingStatus describes the bank being written right now.
type KRingStatus struct {
	Available bool   `json:"available"`
	Note      string `json:"note,omitempty"`
	On        bool   `json:"on"`
	Full      bool   `json:"full"`
	Bank      uint32 `json:"bank"`
	NCPU      int    `json:"ncpu"`
	Slots     uint32 `json:"slots_per_cpu"`
	// KernelBytes: both banks (what the kernel holds for the ring)
	KernelBytes uint64 `json:"kernel_bytes"`
	BankBytes   uint64 `json:"bank_bytes"`
	Records     uint64 `json:"records"`
	Capacity    uint64 `json:"capacity"`
	// Written: records ever reserved in this bank since it was last handed
	// out; Overwritten: of those, aged out by newer records
	Written     uint64 `json:"written"`
	Overwritten uint64 `json:"overwritten"`
	// measured history per CPU: now - oldest record still held; only CPUs
	// that hold records count. MinRetainedS is what the ring guarantees.
	MinRetainedS float64 `json:"min_retained_s"`
	MaxRetainedS float64 `json:"max_retained_s"`
	// CPUs whose sub-ring has wrapped (their history is bounded by size)
	WrappedCPUs int `json:"wrapped_cpus"`
	// MaxFill: the fullest sub-ring's records / slots (1 = wrapping)
	MaxFill float64 `json:"max_fill"`
	// in-kernel trigger: configured on; latch free (armed) | kernel (fired)
	// | agent (a freeze in progress); hits counted in the current window
	Trigger     bool   `json:"trigger_on"`
	Latch       string `json:"latch"`
	TriggerHits uint64 `json:"trigger_hits"`
}

// KRingStatus reads the heads and the oldest record of every sub-ring of
// the active bank (no full scan). now is the monotonic time in ns.
func (k *Kernel) KRingStatus(now uint64) KRingStatus {
	st := KRingStatus{Available: k.kr != nil, Note: k.krNote}
	if k.kr == nil {
		return st
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	kr := k.kr
	st.On, st.Full, st.Bank, st.NCPU, st.Slots = kr.on, kr.full, kr.bank(), kr.ncpu, kr.slots
	st.Trigger = kr.kt.On
	if kr.ctl != nil {
		st.Latch = [...]string{"free", "kernel", "agent"}[min(atomic.LoadUint64(&kr.ctl.Latch), 2)]
		st.TriggerHits = atomic.LoadUint64(&kr.ctl.Hits)
	}
	if kr.inner == nil {
		return st
	}
	bank := st.Bank
	st.KernelBytes = KRingBytes(kr.slots, kr.ncpu)
	st.BankBytes = st.KernelBytes / 2
	slots := uint64(kr.slots)
	st.Capacity = slots * uint64(kr.ncpu)
	minR, maxR := -1.0, 0.0
	for i := 0; i < kr.ncpu; i++ {
		h, err := k.krHead(bank, i)
		if err != nil {
			continue
		}
		from := kr.consumed[bank][i]
		if h.Head <= from {
			continue
		}
		st.Written += h.Head - from
		st.MaxFill = max(st.MaxFill, min(1, float64(h.Head-from)/float64(slots)))
		if h.Head-from > slots {
			st.Overwritten += h.Head - from - slots
			from = h.Head - slots
			st.WrappedCPUs++
		}
		st.Records += h.Head - from
		off := (uint64(bank)*uint64(kr.ncpu)*slots + uint64(i)*slots + from%slots) * RecordSize
		ts := binary.LittleEndian.Uint64(kr.mem[off : off+8])
		if ts == 0 || ts > now {
			continue
		}
		r := float64(now-ts) / 1e9
		if minR < 0 || r < minR {
			minR = r
		}
		maxR = max(maxR, r)
	}
	if minR >= 0 {
		st.MinRetainedS, st.MaxRetainedS = minR, maxR
	}
	return st
}
