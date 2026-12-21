package capture

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/sysinfo"
)

// History store (docs/kernel-ring.md):
//
//	user    the kernel streams the events that pass its policy through the
//	        BPF ring buffer; the agent keeps them in the rolling buffer
//	        (the original design).
//	kernel  the kernel keeps them in per-CPU overwrite rings of its own
//	        (kbpf.KRing*); nothing is streamed. At a trigger the agent swaps
//	        banks and copies the frozen one; at the end of the capture it
//	        swaps back and copies the post window.
//
// Record mode (kernel store only):
//
//	sampled thresholds and sampling as in the policy
//	full    every measured event (thresholds and sampling bypassed; the
//	        focus filter still applies). History length then depends on
//	        the event rate.
//	auto    full while the ring would still hold AutoTarget of history at
//	        the measured event rate, sampled otherwise.
const (
	HistoryUser   = "user"
	HistoryKernel = "kernel"

	RecordSampled = "sampled"
	RecordFull    = "full"
	RecordAuto    = "auto"
)

// HistoryControls is the operator's choice of history store, record mode
// and kernel ring size.
type HistoryControls struct {
	Store  string `json:"store"`
	Record string `json:"record"`
	// KernelMB: kernel ring per bank (two banks are allocated), MiB
	KernelMB int `json:"kernel_mb"`
}

// HistoryPatch changes some of HistoryControls.
type HistoryPatch struct {
	Store    *string `json:"store,omitempty"`
	Record   *string `json:"record,omitempty"`
	KernelMB *int    `json:"kernel_mb,omitempty"`
}

// KRingConfig: agent flags for the kernel ring.
type KRingConfig struct {
	Initial HistoryControls
	// MaxBytes: largest kernel ring (both banks) an operator may configure
	MaxBytes uint64
	// AutoTarget: history auto mode keeps in full mode
	AutoTarget time.Duration
}

const (
	krSwapWait   = 20 * time.Millisecond
	krPostFull   = 0.9  // end a capture when a post sub-ring is this full
	krAutoUp     = 1.5  // auto: go full when the estimate is this × target
	krAutoSkew   = 2.0  // auto: the busiest CPU is assumed to see this × the average
	krAutoDwell  = 30e9 // auto: at least this long between mode switches (ns)
	krMemFrac    = 4    // a ring may use at most 1/krMemFrac of MemTotal
	maxKernelMB  = 4096
	defaultKRMB  = 32
	defaultAutoS = 60
)

func defaultHistory() HistoryControls {
	return HistoryControls{Store: HistoryUser, Record: RecordSampled, KernelMB: defaultKRMB}
}

func (h HistoryControls) Validate() error {
	switch h.Store {
	case HistoryUser, HistoryKernel:
	default:
		return fmt.Errorf("history store must be %s or %s", HistoryUser, HistoryKernel)
	}
	switch h.Record {
	case RecordSampled, RecordFull, RecordAuto:
	default:
		return fmt.Errorf("history record must be %s, %s or %s", RecordSampled, RecordFull, RecordAuto)
	}
	if h.Record != RecordSampled && h.Store != HistoryKernel {
		return fmt.Errorf("record %s needs the kernel history store: streaming every event to user space is the cost this design avoids", h.Record)
	}
	if h.KernelMB < 1 || h.KernelMB > maxKernelMB {
		return fmt.Errorf("kernel_mb must be 1 .. %d", maxKernelMB)
	}
	return nil
}

// kernelStore: events go to the kernel ring right now.
func (r *Recorder) kernelStore() bool { return r.k != nil && r.hist.Store == HistoryKernel }

// applyHistoryLocked makes h the running history configuration. Caller is
// the Run goroutine holding r.mu.
func (r *Recorder) applyHistoryLocked(h HistoryControls) error {
	if h == r.hist && r.histApplied {
		return nil
	}
	if r.histApplied && (r.state == Capturing || r.state == Triggered) {
		return errors.New("history settings cannot change while an incident is being captured")
	}
	if r.k == nil {
		if h.Store == HistoryKernel {
			return errors.New("no kernel programs loaded")
		}
		r.hist, r.histApplied = h, true
		return nil
	}
	switch h.Store {
	case HistoryUser:
		if r.k.KRingAvailable() {
			if err := r.k.KRingSetMode(false, false); err != nil {
				return err
			}
			if err := r.k.KRingFree(); err != nil {
				return err
			}
		}
	case HistoryKernel:
		if !r.k.KRingAvailable() {
			return errors.New("kernel history ring not available: " + r.k.KRingNote())
		}
		n := r.k.NCPU()
		total := kbpf.KRingBytes(kbpf.KRingSlots(uint64(h.KernelMB)<<20, n), n)
		if lim := r.cfg.KRing.MaxBytes; lim > 0 && total > lim {
			return fmt.Errorf("kernel ring of %d MiB per bank needs %d MiB of kernel memory (2 banks × %d CPUs), above --kernel-ring-max-mb %d",
				h.KernelMB, total>>20, n, lim>>20)
		}
		if mt := sysinfo.MemTotalBytes(); mt > 0 && total > mt/krMemFrac {
			return fmt.Errorf("kernel ring needs %d MiB, more than 1/%d of the node's memory (%d MiB)", total>>20, krMemFrac, mt>>20)
		}
		if _, err := r.k.KRingConfigure(uint64(h.KernelMB) << 20); err != nil {
			return err
		}
		if h.Record != RecordAuto || r.hist.Record != RecordAuto {
			r.krAutoFull = false // auto starts sampled; it goes full once the rate allows
		}
		if err := r.k.KRingSetMode(true, h.Record == RecordFull || (h.Record == RecordAuto && r.krAutoFull)); err != nil {
			return err
		}
		// nothing is streamed, so there is no transport budget to govern
		if r.govLevel != 0 {
			r.govLevel, r.lowTicks = 0, 0
			if err := r.applyConfig(); err != nil {
				return err
			}
		}
	}
	if h.Store != r.hist.Store && r.histApplied {
		r.noteAdaptation(fmt.Sprintf("history store %s → %s: earlier history is not carried over", r.hist.Store, h.Store))
	}
	r.hist, r.histApplied = h, true
	return nil
}

// noteAdaptation records a change of capture fidelity that is not a
// governor level change (kept with the governor's for the bundle).
func (r *Recorder) noteAdaptation(reason string) {
	cp := event.Observe()
	r.adaptations = append(r.adaptations, Adaptation{TsMonoNs: cp.MonoNs, TsWall: cp.Wall.UTC().Format(time.RFC3339Nano), Level: r.govLevel, Reason: reason})
	if len(r.adaptations) > 1000 {
		r.adaptations = r.adaptations[len(r.adaptations)-1000:]
	}
	r.log.Info("history", "reason", reason)
}

// recordFull: the kernel records every measured event right now.
func (r *Recorder) recordFull() bool {
	return r.kernelStore() && (r.hist.Record == RecordFull || (r.hist.Record == RecordAuto && r.krAutoFull))
}

// krAutoTick switches auto mode between full and sampled. Called with r.mu
// held, once per sample, outside captures. Full → sampled when a wrapped
// sub-ring holds less than the target; sampled → full when the measured
// event rate (all measured events, not only the recorded ones) would leave
// krAutoUp × the target even on a CPU krAutoSkew × busier than average.
func (r *Recorder) krAutoTick(s sampler.Sample, now uint64) {
	if !r.kernelStore() || r.hist.Record != RecordAuto || r.state == Capturing || r.state == Triggered {
		return
	}
	if r.krAutoAt != 0 && now-r.krAutoAt < krAutoDwell {
		return
	}
	target := r.cfg.KRing.AutoTarget.Seconds()
	if target <= 0 {
		target = defaultAutoS
	}
	st := r.k.KRingStatus(now)
	var seen uint64
	for _, d := range s.Sources {
		seen += d.Seen
	}
	perCPU := float64(seen) / max(s.IntervalSec, 0.001) / float64(max(1, st.NCPU)) * krAutoSkew
	est := 0.0
	if perCPU > 0 {
		est = float64(st.Slots) / perCPU
	}
	switch {
	case r.krAutoFull && st.WrappedCPUs > 0 && st.MinRetainedS < target:
		r.krAutoFull = false
		r.krAutoAt = now
		r.noteAdaptation(fmt.Sprintf("history auto: full → sampled (a full CPU ring holds %.0f s < target %.0f s)", st.MinRetainedS, target))
	case !r.krAutoFull && (perCPU == 0 || est >= target*krAutoUp):
		r.krAutoFull = true
		r.krAutoAt = now
		r.noteAdaptation(fmt.Sprintf("history auto: sampled → full (estimated %.0f s at %.0f events/s per CPU ≥ %.1f × target %.0f s)", est, perCPU, krAutoUp, target))
	default:
		return
	}
	if err := r.k.KRingSetMode(true, r.krAutoFull); err != nil {
		r.log.Error("history auto", "err", err)
	}
}

// KernelRingCapture is what the kernel ring contributed to one incident.
type KernelRingCapture struct {
	Record string `json:"record"` // mode in effect at the freeze: sampled | full
	// PostRecord: mode during the capture. Full recording falls back to
	// sampled when the post bank would wrap before the capture ends (at the
	// measured rate): the post window is kept whole, at sampled fidelity.
	PostRecord string `json:"post_record"`
	PostNote   string `json:"post_note,omitempty"`
	// SwapMono: when writers moved to the post bank (pre/post boundary)
	SwapMono uint64               `json:"swap_mono_ns"`
	Ring     kbpf.KRingStatus     `json:"ring_at_freeze"`
	Pre      kbpf.KRingSwapStats  `json:"pre"`
	Post     *kbpf.KRingSwapStats `json:"post,omitempty"`
	// PostStale: records in the post bank stamped before the swap (a writer
	// that took its time stamp before it and reserved after it); kept
	PostStale int    `json:"post_before_swap"`
	Error     string `json:"error,omitempty"`
}

// krFreeze swaps banks and copies the frozen one: the pre window.
func (r *Recorder) krFreeze(now uint64) (*rolling.Snapshot, *KernelRingCapture) {
	kc := &KernelRingCapture{Record: RecordSampled, PostRecord: RecordSampled, Ring: r.k.KRingStatus(now)}
	if r.recordFull() {
		kc.Record, kc.PostRecord = RecordFull, RecordFull
		// will the post bank hold the capture at the measured rate?
		capS := r.cfg.Policy.CaptureDuration.Duration.Seconds()
		if s, ok := r.smp.Last(); ok && s.IntervalSec > 0 && capS > 0 {
			var seen uint64
			for _, d := range s.Sources {
				seen += d.Seen
			}
			perCPU := float64(seen) / s.IntervalSec / float64(max(1, kc.Ring.NCPU)) * krAutoSkew
			if hold := float64(kc.Ring.Slots) / max(perCPU, 1e-9); hold < capS {
				if err := r.k.KRingSetMode(true, false); err == nil {
					kc.PostRecord = RecordSampled
					kc.PostNote = fmt.Sprintf("post window recorded sampled: at %.0f events/s per CPU a post bank of %d records per CPU holds %.1f s < capture %.0f s",
						perCPU, kc.Ring.Slots, hold, capS)
				}
			}
		}
	}
	b := rolling.NewSnapshotBuilder(event.RecordSize, r.cfg.Rolling.ChunkBytes)
	b.Grow(int(min(kc.Ring.Records, kc.Ring.Capacity)))
	kc.SwapMono = event.MonoNow()
	st, err := r.k.KRingSwap(krSwapWait, b.Add)
	kc.Pre = st
	if err != nil {
		kc.Error = err.Error()
		r.log.Error("kernel ring freeze", "err", err)
	}
	return b.Snapshot(), kc
}

// krPost swaps back and copies the bank written during the capture, then
// restores the record mode the capture may have lowered.
func (r *Recorder) krPost(kc *KernelRingCapture) *rolling.Snapshot {
	b := rolling.NewSnapshotBuilder(event.RecordSize, r.cfg.Rolling.ChunkBytes)
	b.Grow(int(min(r.k.KRingStatus(event.MonoNow()).Records, 1<<22)))
	st, err := r.k.KRingSwap(krSwapWait, func(rec []byte) {
		if binary.LittleEndian.Uint64(rec[0:8]) < kc.SwapMono {
			kc.PostStale++ // stamped before the swap, written after it: kept
		}
		b.Add(rec)
	})
	kc.Post = &st
	if err != nil {
		kc.Error += "; post: " + err.Error()
		r.log.Error("kernel ring post", "err", err)
	}
	if kc.PostRecord != kc.Record {
		if err := r.k.KRingSetMode(true, r.recordFull()); err != nil {
			r.log.Error("kernel ring: restore record mode", "err", err)
		}
	}
	return b.Snapshot()
}

// lossNotes explains the kernel ring's numbers in the bundle.
func (kc *KernelRingCapture) lossNotes() []string {
	n := []string{fmt.Sprintf("history from the kernel ring (%s recording): no ring buffer streaming, no user-space drops", kc.Record)}
	if kc.Pre.Overwritten > 0 {
		n = append(n, fmt.Sprintf("kernel ring: %d older pre events had been overwritten (history bounded by ring size; normal ageing)", kc.Pre.Overwritten))
	}
	if kc.PostNote != "" {
		n = append(n, kc.PostNote)
	}
	if kc.Post != nil && kc.Post.Overwritten > 0 {
		n = append(n, fmt.Sprintf("kernel ring: %d post events overwritten before the capture ended (post bank wrapped: the earliest post events are missing)", kc.Post.Overwritten))
	}
	for _, s := range []*kbpf.KRingSwapStats{&kc.Pre, kc.Post} {
		if s != nil && s.LateDropped+s.Incomplete > 0 {
			n = append(n, fmt.Sprintf("kernel ring bank %d: %d records dropped (written during the swap) and %d unfinished", s.Bank, s.LateDropped, s.Incomplete))
		}
	}
	return n
}

// HistoryStatus: where history is kept, what it holds, and the measured
// rates the console uses to estimate history for other sizes and modes.
type HistoryStatus struct {
	HistoryControls
	// RecordingFull: the kernel records every measured event right now
	// (record full, or auto in its full state)
	RecordingFull bool             `json:"recording_full"`
	Kernel        kbpf.KRingStatus `json:"kernel"`
	MaxKernelMB   int              `json:"max_kernel_mb"` // largest kernel_mb allowed on this node
	RecordSize    int              `json:"record_size"`
	NCPU          int              `json:"ncpu"`
	// last sample: events the hooks measured (what full mode records) and
	// events the policy kept (what sampled mode records), per second
	SeenPerSec    float64 `json:"seen_per_s"`
	EmittedPerSec float64 `json:"emitted_per_s"`
	// AutoTargetS: history auto mode keeps in full mode
	AutoTargetS float64 `json:"auto_target_s"`
}

// historyStatusLocked: caller holds r.mu.
func (r *Recorder) historyStatusLocked(now uint64) *HistoryStatus {
	if r.k == nil {
		return nil
	}
	h := &HistoryStatus{HistoryControls: r.hist, RecordingFull: r.recordFull(), Kernel: r.k.KRingStatus(now),
		RecordSize: event.RecordSize, NCPU: r.k.NCPU(), AutoTargetS: r.cfg.KRing.AutoTarget.Seconds()}
	if h.AutoTargetS <= 0 {
		h.AutoTargetS = defaultAutoS
	}
	if s, ok := r.smp.Last(); ok && s.IntervalSec > 0 {
		var seen, em uint64
		for _, d := range s.Sources {
			seen += d.Seen
			em += d.Emitted
		}
		h.SeenPerSec, h.EmittedPerSec = float64(seen)/s.IntervalSec, float64(em)/s.IntervalSec
	}
	// largest per-bank size that passes applyHistoryLocked's limits
	limit := r.cfg.KRing.MaxBytes
	if mt := sysinfo.MemTotalBytes(); mt > 0 && (limit == 0 || mt/krMemFrac < limit) {
		limit = mt / krMemFrac
	}
	for mb := maxKernelMB; mb >= 1; mb /= 2 {
		n := max(1, h.NCPU)
		if limit == 0 || kbpf.KRingBytes(kbpf.KRingSlots(uint64(mb)<<20, n), n) <= limit {
			h.MaxKernelMB = mb
			break
		}
	}
	return h
}
