// Package capture is the adaptive recorder: it owns the state machine
//
//	NORMAL -> TRIGGERED -> CAPTURING -> PERSISTING -> COOLDOWN -> NORMAL
//
// and wires kernel transport, rolling buffer, sampler, trigger engine,
// governor and bundle persistence together. All state transitions happen on
// one goroutine (Run); the ring-buffer reader goroutine only appends.
package capture

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cilium/ebpf/ringbuf"

	"rewind/internal/analysis"
	"rewind/internal/bundle"
	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
	"rewind/internal/sysinfo"
	"rewind/internal/tracejoin"
	"rewind/internal/trigger"
)

type State string

const (
	Normal     State = "NORMAL"
	Triggered  State = "TRIGGERED"
	Capturing  State = "CAPTURING"
	Persisting State = "PERSISTING"
	Cooldown   State = "COOLDOWN"
)

var States = []State{Normal, Triggered, Capturing, Persisting, Cooldown}

type Config struct {
	AgentVersion string
	Policy       Policy
	Rolling      rolling.Config
	Limits       bundle.Limits
	RingBufBytes uint32
	SchedBackend string
	SchedClock   string
	// ContinuousDump, if set, switches to the comparison baseline: record all
	// events continuously to this gzip'd JSONL file (no incidents).
	ContinuousDump string
	// DisableTriggers turns off automatic triggers (manual only).
	DisableTriggers bool
	Keyframes       KeyframeConfig
	Seal            SealConfig
	// Features switched on at start (FeatureDefs); runtime controls and the
	// saved control state can change them
	Features       []string
	TraceTriggerMs int
	TraceSpans     int // span buffer capacity (trace_ingest)
	// TraceWaitsEvents: trace_waits sends every traced wait as an event
	// (the first implementation) instead of keeping per-thread wait rings
	// in the kernel that the agent reads when spans arrive
	TraceWaitsEvents bool
	// TraceWaitsDrain: ring mode, copy the rings into the agent this often
	// and keep the copy for the retention (0: read the rings only when spans
	// arrive; a ring that wraps before then truncates the spans)
	TraceWaitsDrain time.Duration
	// KRing: kernel history ring (docs/kernel-ring.md)
	KRing KRingConfig
	// NoKRing: load the object without the kernel ring
	NoKRing bool
}

// SealConfig: persist incidents as raw seals (bundle.Seal) and materialise
// them into bundles later, off the incident (docs/raw-seal.md).
type SealConfig struct {
	Enabled bool
	// Mode: auto (chosen per incident from measured pressure, sealplan.go),
	// raw or compress. Compress=true is the older spelling of compress.
	Mode     string
	Compress bool
	// HoldMax: in auto mode, how long evidence may be held in memory while
	// the disk is saturated (0 = never hold: compressed seal instead)
	HoldMax    time.Duration
	Thresholds SealThresholds // zero = DefaultSealThresholds()
	// MaterializeQuiet: materialise pending seals in the background once the
	// recorder has been in Normal this long. 0 = only on demand (the API
	// materialises an incident when it is opened; `rewind materialize`).
	MaterializeQuiet time.Duration
	// LowPriority runs background materialisation at nice 19 / idle I/O class.
	LowPriority bool
}

// KeyframeConfig controls state keyframes (process + TCP socket tables).
// Defaults are chosen by experiments H and I (docs/state-snapshot.md).
type KeyframeConfig struct {
	Enabled bool
	Method  string // auto | iter | procfs
	// HostNetNSOnly: sockets and /proc/net counters of the agent's netns
	// only, as before per-netns collection (kept for comparison runs)
	HostNetNSOnly bool
	// Every Nth sampler tick (1 s) in Normal mode, and while capturing.
	EveryNormal, EveryCapture int
	MaxBytes                  int
	Delta                     bool // bundle encoding
	MemDelta                  bool // in-memory history as row-level deltas
}

type Adaptation struct {
	TsMonoNs uint64 `json:"ts_mono_ns"`
	TsWall   string `json:"ts_wall"`
	Level    int    `json:"level"`
	Reason   string `json:"reason"`
}

type IncidentRecord struct {
	ID             string  `json:"id"`
	TriggerType    string  `json:"trigger_type"`
	TriggerWall    string  `json:"trigger_wall"`
	State          string  `json:"state"` // capturing | persisting | sealed | persisted | failed | skipped_low_disk
	Dir            string  `json:"dir,omitempty"`
	Error          string  `json:"error,omitempty"`
	CaptureSeconds float64 `json:"capture_seconds"`
	PersistSeconds float64 `json:"persist_seconds"`
	// dynamic seal decision (empty when sealing is off)
	SealMode        string  `json:"seal_mode,omitempty"`
	SealReason      string  `json:"seal_reason,omitempty"`
	SealHeldSeconds float64 `json:"seal_held_seconds,omitempty"`
	BundleBytes     int64   `json:"bundle_bytes"`
	DetectLatencyS  float64 `json:"detect_latency_s,omitempty"`
}

type incident struct {
	id           string
	trig         trigger.Trigger
	related      []trigger.Trigger
	late         []trigger.Trigger
	pre, post    *rolling.Snapshot
	freezeMono   uint64
	deadline     uint64
	category     string
	rollAtFreeze rolling.Stats
	adaptStart   int
	record       *IncidentRecord
	// governor levels: in effect at the freeze (pre window, normal policy),
	// at capture start (after the reset) and the highest during capture
	levelAtFreeze, levelStart, levelMax int
	// kr: the history came from the kernel ring (nil: rolling buffer)
	kr *KernelRingCapture
}

type persistResult struct {
	inc   *incident
	dir   string
	man   bundle.Manifest
	err   error
	dur   time.Duration
	bytes int64
	// sealed: dir is a raw seal (bundle.Seal), not yet a bundle
	sealed     bool
	sealMode   string
	sealReason string
	sealHeld   time.Duration
}

type manualReq struct {
	note string
	resp chan ManualResult
}

type ManualResult struct {
	Accepted   bool   `json:"accepted"`
	IncidentID string `json:"incident_id,omitempty"`
	TriggerID  string `json:"trigger_id"`
	Reason     string `json:"reason,omitempty"`
}

type Recorder struct {
	cfg   Config
	log   *slog.Logger
	k     *kbpf.Kernel
	buf   *rolling.Buffer
	smp   *sampler.Sampler
	trg   *trigger.Engine
	clock *event.ClockMap
	node  sysinfo.NodeInfo

	mu            sync.Mutex
	state         State
	inc           *incident
	cooldownUntil uint64
	lastDir       string
	// trigger type of the incident in progress or last persisted, and the
	// rules of OTHER faults that fired while it blocked new incidents: they
	// are re-armed when cooldown ends (see deferTrigger)
	curTrigType   string
	deferredRules map[string]bool
	govLevel      int
	lowTicks      int
	// govSkip: the next sample interval straddles a state change (it was
	// collected under the previous mode's kernel policy), so the governor
	// does not judge it against the new mode's budget
	govSkip      bool
	adaptations  []Adaptation
	history      []*IncidentRecord
	trigCounts   map[string]uint64
	attached     []string
	attachFailed map[string]string
	startMono    uint64

	received, malformed, queueDropped, dumpWritten atomic.Uint64
	incidentsTotal, persistFailures                atomic.Uint64
	lastCaptureSec, lastPersistSec                 atomic.Value
	lastBundleBytes                                atomic.Int64
	// raw seal: when the recorder last entered Normal, and the background
	// materialiser (one at a time)
	normalSince   uint64
	materializing atomic.Bool
	materialized  atomic.Uint64
	// sealNow is closed on shutdown: a seal held while the disk is
	// saturated is written at once
	sealNow     chan struct{}
	sealNowOnce sync.Once
	// trace join (traces.go)
	spans       *tracejoin.Store
	traceOn     atomic.Bool
	traceTrigOn atomic.Bool
	traceTrigNs atomic.Int64
	hostname    string
	traceWaits  atomic.Bool
	tracedMu    sync.Mutex
	tracedSeen  map[uint32]time.Time // kernel tgid -> last span
	tracedSince map[uint32]int64     // kernel tgid -> unix ns its waits are recorded from
	waitStore   waitStore
	// tidMemo: traced process (kernel pid) -> its namespaced tid -> kernel
	// tid, from every keyframe since it was traced. A span can arrive after
	// its thread exited (the app's last batch); the latest keyframe no
	// longer has that thread, the memo still does.
	tidMemo   map[uint32]map[uint32]uint32
	tracedSet []uint32 // pushed to the kernel

	manualCh    chan manualReq
	persistDone chan persistResult
	dumpCh      chan []byte
	dumpWG      sync.WaitGroup

	kfStore  *snapshot.Store
	det      *snapshot.Detector                  // state rules on periodic keyframes
	kfNS     atomic.Pointer[[]snapshot.NetNSRef] // namespaces of the last process table
	kfNSCost atomic.Pointer[snapshot.NetNSCost]
	kfTIDs   atomic.Pointer[map[uint32]map[uint32]uint32] // namespaced tids (trace join)
	// last two keyframes, for the console's node view (nodeview.go)
	viewMu            sync.Mutex
	viewPrev, viewCur *snapshot.Keyframe
	kfCol             snapshot.Collector
	kfIter            *snapshot.Iter
	kfMethod          string
	kfNote            string
	kfLast            *snapshot.Keyframe // taken this tick; feeds the sampler
	kfLastCost        atomic.Value       // keyframeCost
	kfTaken           atomic.Uint64
	kfMu              sync.Mutex // collectors reuse read buffers: one keyframe at a time
	kfOn              bool       // operator switch (guarded by kfMu)
	lastTick          atomic.Uint64
	bgWG              sync.WaitGroup // trigger keyframes: waited for before the collectors close
	compModes         map[string]string
	comps             map[string]snapshot.Component
	collectionHealth  atomic.Pointer[CollectionHealth]

	// operator focus filter (Controls.FocusTgid/FocusCgroup), guarded by mu
	focusTgid   uint32
	focusCgroup uint64

	ctl    Controls // guarded by mu; written only by the Run goroutine
	ctlLog *controlLog
	ctlCh  chan controlReq

	// history store (kring.go); guarded by mu, written by the Run goroutine
	hist        HistoryControls
	histApplied bool
	ktOn        atomic.Bool // in-kernel trigger armed in the kernel store (Run polls for its freezes)
	krAutoFull  bool
	krAutoAt    uint64
}

type keyframeCost struct {
	WallUs  float64 `json:"wall_us"`
	SkewUs  float64 `json:"read_skew_us"`
	Procs   int     `json:"processes"`
	Sockets int     `json:"sockets"`
	Reason  string  `json:"reason"`
}

func New(cfg Config, log *slog.Logger) (*Recorder, error) {
	k, err := kbpf.Load(kbpf.Options{RingBufBytes: cfg.RingBufBytes, SchedBackend: cfg.SchedBackend, SchedClock: cfg.SchedClock, NoKRing: cfg.NoKRing})
	if err != nil {
		return nil, err
	}
	r := &Recorder{cfg: cfg, log: log, k: k, state: Normal, trigCounts: map[string]uint64{},
		manualCh: make(chan manualReq), persistDone: make(chan persistResult, 1), sealNow: make(chan struct{}), attachFailed: map[string]string{}}
	r.clock = event.NewClockMap(4096)
	r.clock.Add(event.Observe())
	r.spans = tracejoin.NewStore(cmp.Or(cfg.TraceSpans, 100_000))
	r.hostname = hostname()
	r.buf = rolling.New(cfg.Rolling)
	ncpu := 1
	if n, err := os.ReadFile("/sys/devices/system/cpu/online"); err == nil {
		ncpu = countCPUs(string(n))
	}
	r.node = sysinfo.ReadNode(ncpu)
	r.smp = sampler.New(k, ncpu, 3600, r.clock)
	r.trg = trigger.NewEngine(cfg.Policy.Trigger)
	r.lastCaptureSec.Store(0.0)
	r.lastPersistSec.Store(0.0)
	if err := r.applyConfig(); err != nil {
		k.Close()
		return nil, err
	}
	att, failed := k.Attach()
	r.attached = att
	for n, e := range failed {
		r.attachFailed[n] = e.Error()
		log.Warn("hook not attached (unsupported on this kernel?)", "hook", n, "err", e)
	}
	if len(att) == 0 {
		k.Close()
		return nil, errors.New("no eBPF program could be attached")
	}
	if rec := bundle.RecoverPartial(cfg.Limits.Dir); len(rec) > 0 {
		log.Warn("marked partially written bundles as incomplete", "bundles", rec)
	}
	r.initKeyframes()
	r.initControls()
	r.startMono = event.MonoNow()
	return r, nil
}

func (r *Recorder) initKeyframes() {
	kc := r.cfg.Keyframes
	if !kc.Enabled {
		return
	}
	// Build everything first, publish under r.mu at the end: the controls can
	// enable keyframes at runtime while API goroutines read these fields in
	// Status() under r.mu.
	var (
		col          snapshot.Collector
		iter         *snapshot.Iter
		method, note string
	)
	switch kc.Method {
	case "procfs":
		col, method = snapshot.Fallback(), "procfs+sock_diag"
	default:
		it, err := snapshot.LoadIter()
		if err == nil {
			iter, col, method = it, it, "bpf_iter"
			it.HostNetNSOnly = kc.HostNetNSOnly
			if !kc.HostNetNSOnly {
				r.smp.NetNSProcs = func() map[uint32]string {
					if p := r.kfNS.Load(); p != nil {
						return snapshot.ResolveNetNS(*p)
					}
					return nil
				}
			}
			// /proc/net counters of every pod netns, not only the agent's
			snapshot.SetNetNSSource(func() []snapshot.NetNSRef {
				if kc.HostNetNSOnly {
					return nil
				}
				if p := r.kfNS.Load(); p != nil {
					return *p
				}
				return nil
			})
		} else if kc.Method == "iter" {
			r.log.Error("state keyframes disabled: BPF iterators unavailable", "err", err)
			return
		} else {
			col, method, note = snapshot.Fallback(), "procfs+sock_diag", "BPF iterators unavailable: "+err.Error()
			r.log.Warn("state keyframes: falling back to procfs + sock_diag", "err", err)
		}
	}
	// keep keyframes as long as events (plus one interval for the reconstruction base)
	age := uint64(r.cfg.Rolling.Retention) + uint64(max(kc.EveryNormal, 1))*uint64(time.Second)
	store := snapshot.NewStore(age, kc.MaxBytes)
	store.Delta = kc.MemDelta
	r.smp.ProcSource = func(buf []sysinfo.ProcCPU) []sysinfo.ProcCPU {
		if r.kfLast == nil {
			return sysinfo.ScanProcs(buf)
		}
		return procCPUFromKeyframe(buf, r.kfLast)
	}
	r.mu.Lock()
	r.kfCol, r.kfIter, r.kfMethod, r.kfNote = col, iter, method, note
	r.kfStore, r.det = store, snapshot.NewDetector()
	r.mu.Unlock()
}

// procCPUFromKeyframe converts a keyframe's process table into the sampler's
// per-process CPU table. Process.PID is the id in the process's innermost pid
// namespace (every container has a PID 1); HostPID is the init-namespace id
// that kernel events carry (0 under the procfs fallback, which reads host
// ids). Keyed by the in-container id, the analysis merged every pod's PID 1.
func procCPUFromKeyframe(buf []sysinfo.ProcCPU, k *snapshot.Keyframe) []sysinfo.ProcCPU {
	buf = buf[:0]
	for _, p := range k.Processes {
		pid := p.PID
		if p.HostPID != 0 {
			pid = p.HostPID
		}
		buf = append(buf, sysinfo.ProcCPU{PID: int(pid), Comm: p.Comm, Ticks: p.CPUNs / 1e7, StartTime: p.StartNs / 1e7})
	}
	return buf
}

// takeKeyframe reads one keyframe and stores it. Called from the Run goroutine
// without r.mu held (it is the only writer of r.state and r.kfLast).
func (r *Recorder) takeKeyframe(reason string) *snapshot.Keyframe {
	r.kfMu.Lock()
	t0 := time.Now()
	k := snapshot.Take(r.kfCol, r.kfMethod, reason)
	if r.kfIter != nil {
		ns := r.kfIter.NetNamespaces()
		r.kfNS.Store(&ns)
		nc := r.kfIter.NSCost
		r.kfNSCost.Store(&nc)
		tids := r.kfIter.ThreadIDs()
		r.kfTIDs.Store(&tids)
		r.memoTIDs(tids)
	}
	r.collectComponents(k)
	r.kfStore.Add(k)
	r.noteViewKeyframe(k)
	r.kfMu.Unlock()
	r.kfTaken.Add(1)
	r.kfLastCost.Store(keyframeCost{WallUs: float64(time.Since(t0).Microseconds()), SkewUs: float64(k.SkewNs()) / 1e3,
		Procs: len(k.Processes), Sockets: len(k.Sockets), Reason: reason})
	if k.Error != "" {
		r.log.Warn("keyframe partially failed", "err", k.Error)
	}
	return k
}

func countCPUs(s string) int {
	n := 0
	var a, b int
	for _, part := range splitComma(s) {
		if c, _ := fmt.Sscanf(part, "%d-%d", &a, &b); c == 2 {
			n += b - a + 1
		} else if c, _ := fmt.Sscanf(part, "%d", &a); c == 1 {
			n++
		}
	}
	return max(n, 1)
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, c := range s {
		if c == ',' || c == '\n' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func (r *Recorder) modeConfig() (string, ModeConfig) {
	if r.cfg.ContinuousDump != "" {
		return "continuous", r.cfg.Policy.Continuous
	}
	if (r.state == Capturing || r.state == Triggered) && r.inc != nil {
		if mc, ok := r.cfg.Policy.Incident[r.inc.category]; ok {
			return "incident:" + r.inc.category, mc
		}
	}
	return "normal", r.cfg.Policy.Normal
}

func (r *Recorder) applyConfig() error {
	_, mc := r.modeConfig()
	level := r.govLevel
	if r.cfg.ContinuousDump != "" {
		level = 0 // the baseline must not adapt, by definition
	}
	return r.k.SetConfig(r.kernelConfig(mc, level))
}

// kernelConfig is the kernel policy applyConfig installs for mc at a
// governor level (operator focus included). Caller holds r.mu.
func (r *Recorder) kernelConfig(mc ModeConfig, level int) kbpf.Config {
	kc := r.cfg.Policy.Kernel(mc, level)
	if r.cfg.ContinuousDump == "" { // the baseline records everything
		kc.FocusTgid, kc.FocusCgroup = r.focusTgid, r.focusCgroup
	}
	return kc
}

// Run blocks until ctx is cancelled.
func (r *Recorder) Run(ctx context.Context) error {
	rd, err := r.k.NewReader()
	if err != nil {
		return err
	}
	if r.cfg.ContinuousDump != "" {
		if err := r.startDump(); err != nil {
			return err
		}
	}
	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() { defer readerWG.Done(); r.readLoop(rd) }()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	// the in-kernel trigger has frozen the ring already; this only decides
	// how soon the capture of the post window starts
	ktTick := time.NewTicker(ktPoll)
	defer ktTick.Stop()
	n := 0
	for {
		select {
		case <-ctx.Done():
			r.shutdown()
			r.bgWG.Wait()
			rd.Close()
			readerWG.Wait()
			r.stopDump()
			r.k.Close()
			r.kfMu.Lock()
			if r.kfIter != nil {
				r.kfIter.Close()
			}
			for _, c := range r.comps {
				if c.Close != nil {
					c.Close()
				}
			}
			r.kfMu.Unlock()
			return nil
		case <-tick.C:
			n++
			r.onTick(n)
		case <-ktTick.C:
			r.ktPollOnce()
		case req := <-r.ctlCh:
			r.handleControl(req)
		case req := <-r.manualCh:
			req.resp <- r.handleTrigger(r.trg.Manual(req.note))
		case pr := <-r.persistDone:
			r.finishPersist(pr)
		}
	}
}

func (r *Recorder) readLoop(rd *ringbuf.Reader) {
	var rec ringbuf.Record
	for {
		if err := rd.ReadInto(&rec); err != nil {
			if errors.Is(err, ringbuf.ErrClosed) {
				return
			}
			continue
		}
		raw := rec.RawSample
		if len(raw) != event.RecordSize {
			r.malformed.Add(1)
			continue
		}
		r.received.Add(1)
		if r.dumpCh != nil {
			b := make([]byte, event.RecordSize) // baseline mode: per-event copy by design
			copy(b, raw)
			select {
			case r.dumpCh <- b:
			default:
				r.queueDropped.Add(1)
			}
			continue
		}
		r.buf.Append(raw, event.Record(raw).Ts())
	}
}

func (r *Recorder) onTick(n int) {
	r.lastTick.Store(event.MonoNow())
	if n%5 == 0 && r.traceWaits.Load() {
		r.syncTraced(nil, time.Now()) // expire processes that stopped sending spans
	}
	if d := r.cfg.TraceWaitsDrain; d > 0 && !r.cfg.TraceWaitsEvents && r.traceWaits.Load() && r.k != nil &&
		n%max(int(d/time.Second), 1) == 0 {
		if err := r.waitStore.drain(r.k, r.cfg.Rolling.Retention); err != nil {
			r.log.Warn("trace_waits: drain wait rings", "err", err)
		}
	}
	scan := r.state == Capturing || n%2 == 0
	r.kfLast = nil
	r.kfMu.Lock()
	kfOn := r.kfOn
	r.kfMu.Unlock()
	if r.kfStore != nil && kfOn {
		every := r.cfg.Keyframes.EveryNormal
		if r.state == Capturing {
			every = r.cfg.Keyframes.EveryCapture
		}
		if every > 0 && n%every == 0 {
			r.kfLast = r.takeKeyframe("periodic")
		}
		// the sampler's per-process CPU table comes from keyframes: scan only on keyframe ticks
		scan = r.kfLast != nil
	}
	var fires []snapshot.StateFire
	if r.kfLast != nil && r.det != nil {
		fires = r.det.Observe(r.kfLast, r.stateRules())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	mode, _ := r.modeConfig()
	s, ok := r.smp.Tick(mode, scan)
	now := event.MonoNow()
	r.buf.Trim(now)
	if !ok {
		return
	}
	if r.kernelStore() {
		r.krAutoTick(s, now)
	} else {
		r.governor(s)
	}
	if r.cfg.ContinuousDump == "" && !r.cfg.DisableTriggers {
		for _, t := range r.trg.Evaluate(s) {
			r.handleTriggerLocked(t)
		}
		for _, f := range fires {
			r.handleTriggerLocked(stateTrigger(f, r.trg.Policy().Version()))
		}
	}
	switch r.state {
	case Capturing:
		if r.inc.kr != nil {
			if st := r.k.KRingStatus(now); st.MaxFill >= krPostFull {
				r.endCapture("kernel_ring_post_bank_full")
			} else if now >= r.inc.deadline {
				r.endCapture("capture_duration_elapsed")
			}
		} else if full, _ := r.buf.PostFull(); full {
			r.endCapture("post_buffer_budget_reached")
		} else if now >= r.inc.deadline {
			r.endCapture("capture_duration_elapsed")
		}
	case Cooldown:
		if now >= r.cooldownUntil {
			r.setState(Normal)
			if r.k != nil {
				r.k.KRingRelease(false) // re-arm the in-kernel trigger
			}
			r.rearmDeferred()
		}
	case Normal:
		r.maybeMaterializeLocked(now)
	}
}

// maybeMaterializeLocked turns pending raw seals into bundles once the node
// has been quiet (Normal, no capture) for SealConfig.MaterializeQuiet. One
// seal per run; the work runs off the control loop.
func (r *Recorder) maybeMaterializeLocked(now uint64) {
	q := r.cfg.Seal.MaterializeQuiet
	if q <= 0 || now < r.normalSince+uint64(q) {
		return
	}
	th := r.cfg.Seal.Thresholds
	if th == (SealThresholds{}) {
		th = DefaultSealThresholds()
	}
	if s, ok := r.smp.Last(); ok && th.busy(s) {
		return // node still saturated: materialise later
	}
	if !r.materializing.CompareAndSwap(false, true) {
		return
	}
	lim, low := r.cfg.Limits, r.cfg.Seal.LowPriority
	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		defer r.materializing.Store(false)
		pending := bundle.PendingSeals(lim.Dir)
		if len(pending) == 0 {
			return
		}
		run := func() {
			t0 := time.Now()
			dir, _, err := bundle.Materialize(lim, pending[0], analyzeDir)
			if err != nil {
				r.log.Error("materialize", "seal", pending[0], "err", err)
				return
			}
			r.materialized.Add(1)
			r.log.Info("materialized", "dir", dir, "seconds", time.Since(t0).Seconds())
			r.mu.Lock()
			for _, rec := range r.history {
				if rec.Dir == pending[0] {
					rec.Dir, rec.State = dir, "persisted"
				}
			}
			if r.lastDir == pending[0] {
				r.lastDir = dir
			}
			r.mu.Unlock()
		}
		if low {
			bundle.RunLowPriority(run)
		} else {
			run()
		}
	}()
}

func analyzeDir(d string) (any, string, error) {
	res, err := analysis.Dir(d)
	return res, res.Verdict, err
}

// deferTrigger remembers a rule that fired while the node could not start a
// new incident. Each rule disarms itself when it fires, whether or not an
// incident was created; a different fault that keeps going past cooldown
// would otherwise never be captured. Signals of the same fault (same trigger
// type, or the same event category as the incident's trigger) are not
// deferred, so one long incident does not produce a bundle every cycle.
func (r *Recorder) deferTrigger(t trigger.Trigger) {
	if t.Manual || t.Type == r.curTrigType {
		return
	}
	if c := Category(t.Type); c != "state" && c != "manual" && c == Category(r.curTrigType) {
		return
	}
	if r.deferredRules == nil {
		r.deferredRules = map[string]bool{}
	}
	r.deferredRules[t.Type] = true
}

func (r *Recorder) rearmDeferred() {
	for name := range r.deferredRules {
		r.trg.Rearm(name)
		if r.det != nil {
			r.det.Rearm(name)
		}
		r.log.Info("trigger rule re-armed after cooldown", "rule", name)
	}
	r.deferredRules = nil
}

func (r *Recorder) governor(s sampler.Sample) {
	var emitted, lost uint64
	for _, d := range s.Sources {
		emitted += d.Emitted
		lost += d.Lost
	}
	if r.cfg.ContinuousDump != "" {
		return
	}
	if r.govSkip {
		// e.g. the first tick in Persisting carries the incident policy's
		// event rate; against the normal budget it would step up falsely
		r.govSkip = false
		return
	}
	limit := r.cfg.Policy.MaxEventsPerSecNormal
	if r.state == Capturing {
		limit = r.cfg.Policy.MaxEventsPerSecIncident
	}
	rate := float64(emitted) / max(s.IntervalSec, 0.001)
	if (lost > 0 || rate > float64(limit)) && r.govLevel < 8 {
		r.govLevel++
		r.lowTicks = 0
		reason := fmt.Sprintf("emitted %.0f ev/s > budget %d", rate, limit)
		if lost > 0 {
			reason = fmt.Sprintf("kernel ring buffer lost %d events", lost)
		}
		r.addAdaptation(reason)
		return
	}
	if r.govLevel > 0 && rate < float64(limit)/4 {
		r.lowTicks++
		if r.lowTicks >= 10 {
			r.govLevel--
			r.lowTicks = 0
			r.addAdaptation(fmt.Sprintf("load fell to %.0f ev/s; relaxing one level", rate))
		}
	} else {
		r.lowTicks = 0
	}
}

func (r *Recorder) addAdaptation(reason string) {
	cp := event.Observe()
	r.adaptations = append(r.adaptations, Adaptation{TsMonoNs: cp.MonoNs, TsWall: cp.Wall.UTC().Format(time.RFC3339Nano), Level: r.govLevel, Reason: reason})
	if len(r.adaptations) > 1000 {
		r.adaptations = r.adaptations[len(r.adaptations)-1000:]
	}
	if err := r.applyConfig(); err != nil {
		r.log.Error("apply config", "err", err)
	}
	r.log.Info("governor", "level", r.govLevel, "reason", reason)
	if r.state == Capturing && r.inc != nil {
		r.inc.levelMax = max(r.inc.levelMax, r.govLevel)
	}
}

func (r *Recorder) setState(s State) {
	r.log.Info("state", "from", r.state, "to", s)
	if s != r.state {
		r.govSkip = true
		if s == Normal {
			r.normalSince = event.MonoNow()
		}
	}
	r.state = s
}

// ManualTrigger requests an operator-initiated incident.
func (r *Recorder) ManualTrigger(note string) ManualResult {
	resp := make(chan ManualResult, 1)
	select {
	case r.manualCh <- manualReq{note: note, resp: resp}:
		return <-resp
	case <-time.After(5 * time.Second):
		return ManualResult{Reason: "recorder loop not responding"}
	}
}

func (r *Recorder) handleTrigger(t trigger.Trigger) ManualResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handleTriggerLocked(t)
}

func (r *Recorder) handleTriggerLocked(t trigger.Trigger) ManualResult {
	r.trigCounts[t.Type]++
	res := ManualResult{TriggerID: t.ID}
	if r.cfg.ContinuousDump != "" {
		res.Reason = "continuous baseline mode does not create incidents"
		return res
	}
	switch r.state {
	case Normal:
		r.curTrigType = t.Type
		r.startIncident(t)
		res.Accepted, res.IncidentID = true, r.inc.id
	case Capturing, Triggered:
		r.deferTrigger(t)
		r.inc.related = append(r.inc.related, t)
		res.IncidentID = r.inc.id
		res.Reason = "incident already capturing on this node; recorded as related signal"
	case Persisting:
		r.deferTrigger(t)
		r.inc.late = append(r.inc.late, t)
		res.IncidentID = r.inc.id
		res.Reason = "incident is being persisted; recorded as late related signal"
	case Cooldown:
		r.deferTrigger(t)
		r.appendLate(r.lastDir, t)
		res.Reason = "node is in cooldown; recorded as late related signal of the previous incident"
	}
	r.log.Info("trigger", "type", t.Type, "observed", t.Observed, "threshold", t.Threshold, "accepted", res.Accepted, "reason", res.Reason)
	return res
}

func (r *Recorder) startIncident(t trigger.Trigger) {
	r.setState(Triggered)
	since := t.TsMonoNs - min(t.TsMonoNs, 5e9)
	var snap *rolling.Snapshot
	var krc *KernelRingCapture
	rollStats := r.buf.Stats()
	if r.kernelStore() {
		// swap banks: writers continue in the other one, the frozen one is
		// copied out (the post window is the other bank at the end)
		snap, krc = r.krFreeze(event.MonoNow())
	}
	t.Scope = trigger.ComputeScope(t.Type, func(fn func(event.Record)) {
		each := func(b []byte) {
			if rec := event.Record(b); rec.Ts() >= since {
				fn(rec)
			}
		}
		if snap != nil {
			snap.Each(each)
		} else {
			r.buf.Recent(since, each)
		}
	})
	if snap == nil {
		snap = r.buf.Freeze() // ownership transfer: new events cannot overwrite it
	}
	now := event.MonoNow()
	if krc != nil {
		now = krc.SwapMono // the pre/post boundary is the bank swap
	}
	inc := &incident{id: trigger.NewID(), trig: t, pre: snap, freezeMono: now, category: Category(t.Type), kr: krc,
		deadline: now + uint64(r.cfg.Policy.CaptureDuration.Duration), rollAtFreeze: rollStats, adaptStart: len(r.adaptations)}
	inc.record = &IncidentRecord{ID: inc.id, TriggerType: t.Type, TriggerWall: t.TsWall, State: "capturing"}
	r.history = append(r.history, inc.record)
	if len(r.history) > 100 {
		r.history = r.history[1:]
	}
	r.inc = inc
	inc.levelAtFreeze = r.govLevel
	r.incidentsTotal.Add(1)
	// The governor level reached in Normal mode was earned against the normal
	// budget, and the fault itself usually drove it up (a CPU incident floods
	// sched events before the trigger's consecutive windows complete). Keeping
	// it would capture the incident more coarsely than Normal mode. Start the
	// capture from level 0; the governor steps up again against the incident
	// budget if the kernel ring buffer actually loses events.
	if r.govLevel > 0 {
		cp := event.Observe()
		r.adaptations = append(r.adaptations, Adaptation{TsMonoNs: cp.MonoNs, TsWall: cp.Wall.UTC().Format(time.RFC3339Nano), Level: 0,
			Reason: fmt.Sprintf("incident capture started; governor reset from level %d", r.govLevel)})
		r.log.Info("governor", "level", 0, "reason", "incident capture started", "from", r.govLevel)
		r.govLevel, r.lowTicks = 0, 0
	}
	inc.levelStart, inc.levelMax = r.govLevel, r.govLevel
	r.setState(Capturing)
	if err := r.applyConfig(); err != nil {
		r.log.Error("apply incident config", "err", err)
	}
	r.kfMu.Lock()
	kfOn := r.kfOn
	r.kfMu.Unlock()
	if r.kfStore != nil && kfOn {
		// state right after the trigger; off the lock-holding path
		r.bgWG.Add(1)
		go func() { defer r.bgWG.Done(); r.takeKeyframe("trigger") }()
	}
	r.log.Info("incident started", "id", inc.id, "trigger", t.Type, "pre_events", snap.Events,
		"pre_seconds", float64(snap.LastTs-snap.FirstTs)/1e9, "category", inc.category)
}

type CaptureStats struct {
	IncidentID         string                         `json:"incident_id"`
	EndReason          string                         `json:"end_reason"`
	CaptureSeconds     float64                        `json:"capture_seconds"`
	RollingAtFreeze    rolling.Stats                  `json:"rolling_at_freeze"`
	RollingAtEnd       rolling.Stats                  `json:"rolling_at_end"`
	KernelWindowDeltas map[string]sampler.SourceDelta `json:"kernel_window_deltas"`
	KernelAnomalies    map[string]uint64              `json:"kernel_anomalies_cumulative"`
	UserspaceReceived  uint64                         `json:"userspace_received_cumulative"`
	UserspaceMalformed uint64                         `json:"userspace_malformed_cumulative"`
	GovernorLevelEnd   int                            `json:"governor_level_at_end"`
	// governor level in effect for the pre window (at the freeze), at
	// capture start, and the highest reached during capture
	GovernorLevelAtFreeze    int          `json:"governor_level_at_freeze"`
	GovernorLevelCaptureFrom int          `json:"governor_level_capture_start"`
	GovernorLevelCaptureMax  int          `json:"governor_level_capture_max"`
	Adaptations              []Adaptation `json:"adaptations_during_incident"`
	// kernel policy actually installed: "normal" at the freeze level (pre
	// window), the capture mode at its start level and, if the governor
	// stepped up during capture, "<mode>@max_level" at the highest level
	KernelPolicy    map[string]kbpf.Config `json:"kernel_policy_applied"`
	MapMemoryBytes  map[string]uint64      `json:"bpf_map_memlock_bytes"`
	AgentRSSBytes   uint64                 `json:"agent_rss_bytes"`
	AgentCPUSeconds float64                `json:"agent_cpu_seconds_cumulative"`
	AttachedHooks   []string               `json:"attached_hooks"`
	FailedHooks     map[string]string      `json:"failed_hooks"`
	// KernelRing: the history came from the kernel ring (docs/kernel-ring.md)
	KernelRing *KernelRingCapture `json:"kernel_ring,omitempty"`
}

// drainMax bounds how long endCapture waits for the ring buffer reader to
// catch up with the capture end (the Run goroutine holds r.mu meanwhile).
const (
	drainMax  = 100 * time.Millisecond
	drainIdle = 10 * time.Millisecond
	// lateSettle: how long the persister waits before reading the late
	// arrival count, so stragglers past the drain are counted
	lateSettle = 50 * time.Millisecond
)

// drainReader waits, at most max, until the reader has appended an event
// stamped at or after target or has been idle for drainIdle: events still
// unread in the BPF ring buffer at EndCapture would go to the next history
// instead of the post window.
func (r *Recorder) drainReader(target uint64, maxWait time.Duration) {
	t0 := time.Now()
	last, idleSince := r.received.Load(), t0
	for time.Since(t0) < maxWait && r.buf.NewestTs() < target {
		time.Sleep(time.Millisecond)
		if n := r.received.Load(); n != last {
			last, idleSince = n, time.Now()
		} else if time.Since(idleSince) >= drainIdle {
			return
		}
	}
}

func (r *Recorder) endCapture(reason string) {
	inc := r.inc
	var post *rolling.Snapshot
	var end uint64
	if inc.kr != nil {
		post = r.krPost(inc.kr)
		// after the swap: writers have left the post bank, nothing in it is newer
		end = max(event.MonoNow(), post.LastTs)
	} else {
		r.drainReader(event.MonoNow(), drainMax)
		post, end = r.buf.EndCaptureAt(event.MonoNow)
	}
	inc.post = post
	r.setState(Persisting)
	if err := r.applyConfig(); err != nil {
		r.log.Error("restore normal config", "err", err)
	}
	inc.record.State = "persisting"
	inc.record.CaptureSeconds = float64(end-inc.freezeMono) / 1e9
	r.lastCaptureSec.Store(inc.record.CaptureSeconds)

	from := inc.freezeMono - min(inc.freezeMono, uint64(r.cfg.Rolling.Retention))
	if inc.pre.FirstTs != 0 && inc.pre.FirstTs < from {
		from = inc.pre.FirstTs
	}
	samples := r.smp.Range(from, end+1)
	deltas := map[string]sampler.SourceDelta{}
	var loss bundle.Loss
	loss.KernelLost, loss.KernelFiltered, loss.KernelSampledOut = map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
	evFrom := inc.pre.FirstTs
	if evFrom == 0 {
		evFrom = inc.freezeMono
	}
	for _, s := range samples {
		if s.TsMonoNs+uint64(s.IntervalSec*1e9) < evFrom { // only intervals overlapping the event windows
			continue
		}
		for name, d := range s.Sources {
			x := deltas[name]
			x.Seen += d.Seen
			x.Filtered += d.Filtered
			x.SampledOut += d.SampledOut
			x.Emitted += d.Emitted
			x.Lost += d.Lost
			deltas[name] = x
		}
	}
	for n, d := range deltas {
		loss.KernelLost[n], loss.KernelFiltered[n], loss.KernelSampledOut[n] = d.Lost, d.Filtered, d.SampledOut
	}
	rollEnd := r.buf.Stats()
	loss.UserspaceDropped = rollEnd.DroppedNoChunk - inc.rollAtFreeze.DroppedNoChunk
	loss.PostBudgetDropped = rollEnd.PostDropped - inc.rollAtFreeze.PostDropped
	loss.EvictedBeforeFreeze = inc.rollAtFreeze.EvictedEvents
	loss.Notes = []string{
		"kernel counters are summed over per-second samples overlapping the event windows (+-1s granularity)",
		"history_evicted_before_freeze is cumulative since agent start: normal ageing of the ring; the pre window starts at the oldest kept event",
		"filtered/sampled_out are intentional policy decisions, not failures",
	}
	if reason == "post_buffer_budget_reached" {
		loss.Notes = append(loss.Notes, "capture ended early because the post-incident buffer budget was reached")
	}
	if inc.kr != nil {
		loss.UserspaceDropped, loss.PostBudgetDropped, loss.EvictedBeforeFreeze = 0, 0, inc.kr.Pre.Overwritten
		loss.Notes[1] = "history_evicted_before_freeze: kernel ring records overwritten before the freeze (normal ageing; history bounded by the ring size)"
		loss.Notes = append(loss.Notes, inc.kr.lossNotes()...)
		if inc.kr.Record == RecordFull {
			loss.Notes = append(loss.Notes, "full recording: thresholds and sampling were bypassed in the kernel for this history (the focus filter still applies)")
		}
		if reason == "kernel_ring_post_bank_full" {
			loss.Notes = append(loss.Notes, "capture ended early because a CPU's post bank of the kernel ring was nearly full")
		}
	}
	st := r.smp.LastStats
	self := sysinfo.ReadSelf()
	kp := map[string]kbpf.Config{"normal": r.kernelConfig(r.cfg.Policy.Normal, inc.levelAtFreeze)}
	capMode, capMC := "capture:normal", r.cfg.Policy.Normal
	if mc, ok := r.cfg.Policy.Incident[inc.category]; ok {
		capMode, capMC = "incident:"+inc.category, mc
	}
	kp[capMode] = r.kernelConfig(capMC, inc.levelStart)
	if inc.levelMax > inc.levelStart {
		kp[capMode+"@max_level"] = r.kernelConfig(capMC, inc.levelMax)
	}
	cs := CaptureStats{
		IncidentID: inc.id, EndReason: reason, CaptureSeconds: inc.record.CaptureSeconds,
		RollingAtFreeze: inc.rollAtFreeze, RollingAtEnd: rollEnd, KernelWindowDeltas: deltas,
		KernelAnomalies:   map[string]uint64{"sched_delay_over_10s_discarded": st[kbpf.StSchedAnomaly], "block_complete_without_issue": st[kbpf.StBlockNoIssue]},
		UserspaceReceived: r.received.Load(), UserspaceMalformed: r.malformed.Load(), GovernorLevelEnd: r.govLevel,
		GovernorLevelAtFreeze: inc.levelAtFreeze, GovernorLevelCaptureFrom: inc.levelStart, GovernorLevelCaptureMax: inc.levelMax,
		Adaptations:  append([]Adaptation{}, r.adaptations[min(inc.adaptStart, len(r.adaptations)):]...),
		KernelPolicy: kp, MapMemoryBytes: r.k.MapMemory(), AgentRSSBytes: self.RSSBytes, AgentCPUSeconds: self.CPUSeconds,
		AttachedHooks: r.attached, FailedHooks: r.attachFailed, KernelRing: inc.kr,
	}
	in := bundle.Input{
		ID: inc.id, DataOrigin: bundle.OriginLive, Node: r.node, AgentVersion: r.cfg.AgentVersion,
		Trigger: inc.trig, Related: inc.related, Pre: inc.pre, Post: inc.post,
		FreezeMono: inc.freezeMono, EndMono: end, EndReason: reason, Samples: samples,
		Clock: r.clock.Snapshot(from, end+1), Policy: map[string]any{"capture": r.cfg.Policy, "category": inc.category, "kernel": kp, "controls": r.ctl.clone()},
		CaptureStats: cs, Loss: loss,
	}
	if r.traceOn.Load() {
		cv := event.NewConverter(in.Clock)
		in.Spans = r.spans.Window(cv.Wall(from).UnixNano(), cv.Wall(end).UnixNano())
		in.Host = r.hostname
	}
	if r.kfStore != nil {
		in.FrozenKeyframes = r.kfStore.FreezeWindow(from, end+1)
		in.KeyframeDelta = r.cfg.Keyframes.Delta
	}
	lim := r.cfg.Limits
	sc := r.cfg.Seal
	th := sc.Thresholds
	if th == (SealThresholds{}) {
		th = DefaultSealThresholds()
	}
	var plan sealPlan
	if sc.Enabled {
		mode := sc.Mode
		if sc.Compress && (mode == "" || mode == SealModeAuto) {
			mode = SealModeCompress
		}
		s, ok := r.smp.Last()
		plan = planSeal(mode, sc.HoldMax, th, s, ok)
	}
	buf, fromKR := r.buf, inc.kr != nil
	go func() {
		if !fromKR {
			time.Sleep(lateSettle)
		}
		if n := buf.LateSinceEnd(); n > 0 && !fromKR {
			in.Loss.ArrivedAfterCaptureEnd = n
			in.Loss.Notes = append(in.Loss.Notes, fmt.Sprintf("%d events stamped before the capture end were read from the kernel ring buffer after it (reader lag) and are not in this bundle", n))
		}
		t0 := time.Now()
		if sc.Enabled {
			mode, reason, held := plan.Mode, plan.Reason, time.Duration(0)
			if mode == sealModeHold {
				r.log.Info("seal held", "id", inc.id, "reason", reason, "max", sc.HoldMax)
				var why string
				mode, why, held = holdUntilCalm(th, sc.HoldMax, time.Second, r.smp.Last, r.sealNow)
				reason += "; " + why
			}
			t0 = time.Now()
			path, info, err := bundle.Seal(lim, in, bundle.SealOptions{Compress: mode == SealModeCompress,
				Mode: mode, Reason: reason, HeldSeconds: held.Seconds()})
			r.persistDone <- persistResult{inc: inc, dir: path, err: err, dur: time.Since(t0), bytes: info.SealBytes, sealed: true,
				sealMode: mode, sealReason: reason, sealHeld: held}
			return
		}
		dir, man, err := bundle.Write(lim, in, analyzeDir)
		var bytes int64
		for _, f := range man.Files {
			bytes += f.Bytes
		}
		r.persistDone <- persistResult{inc: inc, dir: dir, man: man, err: err, dur: time.Since(t0), bytes: bytes}
	}()
}

func (r *Recorder) finishPersist(pr persistResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf.Release(pr.inc.pre)
	r.buf.Release(pr.inc.post)
	rec := pr.inc.record
	rec.PersistSeconds = pr.dur.Seconds()
	rec.SealMode, rec.SealReason, rec.SealHeldSeconds = pr.sealMode, pr.sealReason, pr.sealHeld.Seconds()
	rec.Dir = pr.dir
	rec.BundleBytes = pr.bytes
	r.lastPersistSec.Store(rec.PersistSeconds)
	r.lastBundleBytes.Store(pr.bytes)
	switch {
	case errors.Is(pr.err, bundle.ErrLowDisk):
		rec.State, rec.Error = "skipped_low_disk", pr.err.Error()
		r.persistFailures.Add(1)
	case pr.err != nil:
		rec.State, rec.Error = "failed", pr.err.Error()
		r.persistFailures.Add(1)
	case pr.sealed:
		rec.State = "sealed"
	default:
		rec.State = "persisted"
	}
	r.log.Info("incident persisted", "id", rec.ID, "state", rec.State, "dir", pr.dir, "bytes", pr.bytes, "seconds", rec.PersistSeconds, "err", pr.err)
	if pr.dir != "" {
		r.lastDir = pr.dir
		for _, t := range pr.inc.late {
			r.appendLate(pr.dir, t)
		}
	}
	r.inc = nil
	r.cooldownUntil = event.MonoNow() + uint64(r.cfg.Policy.Cooldown.Duration)
	r.setState(Cooldown)
}

// appendLate records signals that arrived after the bundle was sealed. The
// file is outside the manifest checksums by design (bundle stays immutable).
func (r *Recorder) appendLate(dir string, t trigger.Trigger) {
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "late-signals.jsonl")
	if bundle.IsSealPath(dir) {
		path = bundle.LateSignalsPath(dir)
		if _, err := os.Stat(dir); err != nil { // materialised meanwhile
			id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(dir), "sealed-incident-"), ".rwseal")
			d, ok := bundle.Find(r.cfg.Limits.Dir, id)
			if !ok {
				return
			}
			path = filepath.Join(d, "late-signals.jsonl")
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(t)
}

func (r *Recorder) shutdown() {
	r.sealNowOnce.Do(func() { close(r.sealNow) })
	r.mu.Lock()
	capturing := r.state == Capturing
	if capturing {
		r.endCapture("agent_shutdown")
	}
	persisting := r.state == Persisting
	r.mu.Unlock()
	if persisting {
		select {
		case pr := <-r.persistDone:
			r.finishPersist(pr)
		case <-time.After(60 * time.Second):
			r.log.Error("persist did not finish before shutdown; bundle will be marked incomplete on next start")
		}
	}
}

// ---------------------------------------------------------------- continuous baseline

func (r *Recorder) startDump() error {
	f, err := os.Create(r.cfg.ContinuousDump)
	if err != nil {
		return err
	}
	r.dumpCh = make(chan []byte, 65536)
	r.dumpWG.Add(1)
	go func() {
		defer r.dumpWG.Done()
		defer f.Close()
		gz, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
		bw := bufio.NewWriterSize(gz, 1<<20)
		enc := json.NewEncoder(bw)
		var seq uint64
		lastPair := time.Now()
		cv := event.NewConverter([]event.ClockPair{event.Observe()})
		for b := range r.dumpCh {
			if time.Since(lastPair) > time.Second {
				cv = event.NewConverter([]event.ClockPair{event.Observe()})
				lastPair = time.Now()
			}
			rec := event.Record(b)
			_ = enc.Encode(event.Decode(rec, seq, cv.WallString(rec.Ts())))
			seq++
			r.dumpWritten.Add(1)
		}
		bw.Flush()
		gz.Close()
	}()
	return nil
}

func (r *Recorder) stopDump() {
	if r.dumpCh != nil {
		close(r.dumpCh)
		r.dumpWG.Wait()
	}
}

// Samples returns the most recent n per-second samples (live view).
func (r *Recorder) Samples(n int) []sampler.Sample {
	now := event.MonoNow()
	return r.smp.Range(now-min(now, uint64(n)*1e9), now+1)
}

// ---------------------------------------------------------------- status

type Status struct {
	Collection       *CollectionHealth    `json:"collection"`
	State            State                `json:"state"`
	Mode             string               `json:"mode"`
	IncidentID       string               `json:"incident_id,omitempty"`
	GovernorLevel    int                  `json:"governor_level"`
	UptimeSeconds    float64              `json:"uptime_seconds"`
	Node             sysinfo.NodeInfo     `json:"node"`
	Rolling          rolling.Stats        `json:"rolling"`
	OldestAgeSec     float64              `json:"oldest_event_age_seconds"`
	LastSample       *sampler.Sample      `json:"last_sample,omitempty"`
	History          []IncidentRecord     `json:"incidents"`
	Adaptations      []Adaptation         `json:"recent_adaptations"`
	TriggerCounts    map[string]uint64    `json:"trigger_counts"`
	AttachedHooks    []string             `json:"attached_hooks"`
	FailedHooks      map[string]string    `json:"failed_hooks"`
	MapMemory        map[string]uint64    `json:"bpf_map_memlock_bytes"`
	Received         uint64               `json:"userspace_events_received"`
	QueueDropped     uint64               `json:"userspace_queue_dropped"`
	Policy           Policy               `json:"policy"`
	TriggerRules     []trigger.RuleStatus `json:"trigger_rules"`
	SchedBackend     string               `json:"sched_backend"`
	SchedBackendNote string               `json:"sched_backend_note,omitempty"`
	SchedClock       string               `json:"sched_clock"`
	SchedClockNote   string               `json:"sched_clock_note,omitempty"`
	// procfs reads that failed per source; the affected signal is invalid
	// for that tick (see sampler.Sample.Invalid)
	SamplerReadErrors map[string]uint64     `json:"sampler_read_errors,omitempty"`
	Keyframes         *KeyframeStatus       `json:"keyframes,omitempty"`
	Traces            *tracejoin.StoreStats `json:"traces,omitempty"` // trace_ingest on
	// History: where the pre-incident history is kept (docs/kernel-ring.md)
	HistoryStore *HistoryStatus `json:"history_store,omitempty"`
}

// CollectionHealth describes evidence collection independently of process liveness.
type CollectionHealth struct {
	Ready    bool              `json:"ready"`
	Degraded bool              `json:"degraded"`
	Errors   map[string]string `json:"errors"`
	Backends map[string]string `json:"backends"`
	Disabled []string          `json:"disabled,omitempty"`
	// Reason the agent is not ready, when it is not.
	Reason string `json:"reason,omitempty"`
	// Seconds since the control loop last ticked / the last keyframe was
	// collected (filled by Readiness; -1 = never).
	LoopAgeSec     float64 `json:"loop_age_s"`
	KeyframeAgeSec float64 `json:"keyframe_age_s"`
	// KeyframesOff: the operator switched keyframes off; nothing to check.
	KeyframesOff bool `json:"keyframes_off,omitempty"`

	checkedMono uint64
}

// Ready conditions (Readiness): the control loop ticked within
// loopStaleSec, and either keyframes are off or the last one was collected
// within keyframeStale(every) without a periodic-collection error.
const loopStaleSec = 10

func keyframeStaleSec(every int) float64 { return max(5*float64(every), 15) }

// Readiness evaluates collection health now. Caller must not hold r.mu.
func (r *Recorder) Readiness() *CollectionHealth {
	now := event.MonoNow()
	// a keyframe stored after `now` was read is fresh, not missing: -1 only
	// for "never" (a negative age once flapped readiness mid-run)
	age := func(t uint64) float64 {
		if t == 0 {
			return -1
		}
		if now < t {
			return 0
		}
		return float64(now-t) / 1e9
	}
	h := &CollectionHealth{Ready: true, Errors: map[string]string{}, Backends: map[string]string{}}
	r.kfMu.Lock()
	kfOn := r.kfOn
	r.kfMu.Unlock()
	r.mu.Lock()
	hasStore := r.kfStore != nil
	r.mu.Unlock()
	if prev := r.collectionHealth.Load(); prev != nil && kfOn && hasStore {
		*h = *prev
		h.Errors, h.Backends = cloneMap(prev.Errors), cloneMap(prev.Backends)
		h.Disabled = append([]string(nil), prev.Disabled...)
		h.KeyframeAgeSec = age(prev.checkedMono)
	} else {
		h.KeyframeAgeSec = -1
		h.KeyframesOff = !kfOn || !hasStore
	}
	h.LoopAgeSec = age(r.lastTick.Load())
	switch {
	case h.LoopAgeSec < 0 || h.LoopAgeSec > loopStaleSec:
		h.Ready, h.Reason = false, "control loop has not ticked recently"
	case h.KeyframesOff:
		// nothing collected on purpose: ready, the status says why
	case h.KeyframeAgeSec < 0:
		h.Ready, h.Reason = false, "no keyframe collected yet"
	case h.KeyframeAgeSec > keyframeStaleSec(r.cfg.Keyframes.EveryNormal):
		h.Ready, h.Reason = false, "keyframe collection is stale"
	case !h.Ready:
		h.Reason = "periodic collection failed"
	}
	return h
}

// Alive: the control loop is still ticking (liveness probe).
func (r *Recorder) Alive() bool {
	t := r.lastTick.Load()
	now := event.MonoNow()
	return t != 0 && now >= t && now-t < 60e9
}

type KeyframeStatus struct {
	Method string              `json:"method"`
	Note   string              `json:"note,omitempty"`
	Taken  uint64              `json:"taken"`
	Store  snapshot.StoreStats `json:"store"`
	Last   any                 `json:"last,omitempty"`
	// state-rule evaluation on each periodic keyframe (snapshot.Detector)
	Detector *snapshot.DetectorStats `json:"state_rules,omitempty"`
	// network namespaces walked for sockets in the last keyframe
	NetNS *snapshot.NetNSCost `json:"netns,omitempty"`
}

func (r *Recorder) Status() Status {
	health := r.Readiness()
	r.mu.Lock()
	defer r.mu.Unlock()
	mode, _ := r.modeConfig()
	s := Status{State: r.state, Mode: mode, GovernorLevel: r.govLevel, Node: r.node, Rolling: r.buf.Stats(),
		Collection:    health,
		TriggerCounts: map[string]uint64{}, AttachedHooks: r.attached, FailedHooks: r.attachFailed,
		SchedBackend: r.k.Backend, SchedBackendNote: r.k.BackendNote, SchedClock: r.k.SchedClock, SchedClockNote: r.k.SchedClockNote,
		MapMemory: r.k.MapMemory(), Received: r.received.Load(), QueueDropped: r.queueDropped.Load(), Policy: r.cfg.Policy,
		TriggerRules: r.trg.Status(), SamplerReadErrors: r.smp.ReadErrors()}
	now := event.MonoNow()
	s.UptimeSeconds = float64(now-r.startMono) / 1e9
	if s.Rolling.OldestTs > 0 && now > s.Rolling.OldestTs {
		s.OldestAgeSec = float64(now-s.Rolling.OldestTs) / 1e9
	}
	if r.inc != nil {
		s.IncidentID = r.inc.id
	}
	s.Keyframes = r.keyframeStatus(now)
	s.Traces = r.TraceStats()
	s.HistoryStore = r.historyStatusLocked(now)
	if ls, ok := r.smp.Last(); ok {
		s.LastSample = &ls
	}
	for i := len(r.history) - 1; i >= 0; i-- {
		s.History = append(s.History, *r.history[i])
	}
	n := len(r.adaptations)
	s.Adaptations = append([]Adaptation{}, r.adaptations[max(0, n-20):]...)
	for k, v := range r.trigCounts {
		s.TriggerCounts[k] = v
	}
	return s
}

// keyframeStatus: caller holds r.mu.
func (r *Recorder) keyframeStatus(now uint64) *KeyframeStatus {
	if r.kfStore == nil {
		return nil
	}
	ks := &KeyframeStatus{Method: r.kfMethod, Note: r.kfNote, Taken: r.kfTaken.Load(), Store: r.kfStore.Stats(now), Last: r.kfLastCost.Load()}
	if r.det != nil {
		ds := r.det.Stats()
		ks.Detector = &ds
	}
	ks.NetNS = r.kfNSCost.Load()
	return ks
}

// stateRules converts the enabled state rules of the trigger policy (which
// the control plane can toggle and re-threshold) into detector rules.
func (r *Recorder) stateRules() []snapshot.StateRule {
	var out []snapshot.StateRule
	for _, t := range r.trg.Policy().Rules {
		if !t.Enabled || !t.IsState() {
			continue
		}
		ind := strings.TrimPrefix(t.Signal, "state:")
		rising := strings.HasSuffix(ind, ":rising")
		ind = strings.TrimSuffix(ind, ":rising")
		out = append(out, snapshot.StateRule{Name: t.Name, Indicator: ind, Min: t.Threshold, Consecutive: t.Consecutive, Rising: rising})
	}
	return out
}

func stateTrigger(f snapshot.StateFire, policy string) trigger.Trigger {
	t := trigger.Trigger{ID: trigger.NewID(), TsMonoNs: f.TsMonoNs, TsWall: time.Now().UTC().Format(time.RFC3339Nano),
		Type: f.Rule, Signal: "state:" + f.Indicator, Observed: f.Value, Threshold: f.Threshold, AbsThreshold: f.Threshold,
		Baseline: f.Baseline, Unit: f.Unit, Consecutive: f.Streak, PolicyVersion: policy}
	if len(f.Top) > 0 {
		var p []string
		for _, c := range f.Top {
			p = append(p, fmt.Sprintf("%s (%g)", c.Name, c.Value))
		}
		t.Note = "largest: " + strings.Join(p, ", ")
	}
	return t
}
