package kbpf

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"
	"github.com/cilium/ebpf/rlimit"
	"golang.org/x/sys/unix"
)

// Sources, mirroring enum rw_source.
const (
	SrcSched = iota
	SrcBlock
	SrcTCPRetx
	SrcTCPState
	SrcMax
)

var SrcNames = [SrcMax]string{"sched", "block", "tcp_retransmit", "tcp_state"}

// Per-source counter kinds, mirroring enum rw_stat_kind.
const (
	StSeen = iota
	StFiltered
	StSampledOut
	StEmitted
	StLost
	StPerSrc
)

// Extra counters.
const (
	StSchedAnomaly  = 20
	StBlockNoIssue  = 21
	StSchedDelaySum = 22
	StBlockLatSum   = 23
	StMax           = 24
)

const HistSlots = 32

// Config is the kernel-side capture policy (struct rw_config).
type Config = rewindRwConfig

// Stats is a snapshot of all kernel counters, summed across CPUs.
type Stats [StMax]uint64

func (s *Stats) Get(src, kind int) uint64 { return s[src*StPerSrc+kind] }

// Hists holds the cumulative log2(us) histograms: [0]=sched delay, [1]=block latency.
type Hists [2][HistSlots]uint64

type Options struct {
	RingBufBytes uint32
	// SchedBackend selects how wait-start timestamps are kept:
	// "auto" (default), "tls" (task local storage) or "lru" (LRU hash).
	SchedBackend string
	// SchedClock selects the clock for run-queue waits: "auto" (default:
	// rq when the clocksource is slow to read), "ktime" or "rq".
	SchedClock string
	// NoKRing loads the plain object even where the kernel ring would work.
	NoKRing bool
}

// Subsets of the generated objects: LoadAndAssign only loads what the target
// struct references, so the unused scheduler backend is never loaded (it may
// not even verify on an older kernel).
type commonObjects struct {
	Events           *ebpf.Map     `ebpf:"events"`
	RwCfg            *ebpf.Map     `ebpf:"rw_cfg"`
	Stats            *ebpf.Map     `ebpf:"stats"`
	Hists            *ebpf.Map     `ebpf:"hists"`
	RqInfos          *ebpf.Map     `ebpf:"rq_infos"`
	Traced           *ebpf.Map     `ebpf:"traced"`
	SleepStart       *ebpf.Map     `ebpf:"sleep_start"`
	Wrings           *ebpf.Map     `ebpf:"wrings"`
	WringZero        *ebpf.Map     `ebpf:"wring_zero"`
	BlockRqInsert    *ebpf.Program `ebpf:"rw_block_rq_insert"`
	BlockRqIssue     *ebpf.Program `ebpf:"rw_block_rq_issue"`
	BlockRqComplete  *ebpf.Program `ebpf:"rw_block_rq_complete"`
	TcpRetransmitSkb *ebpf.Program `ebpf:"rw_tcp_retransmit_skb"`
	InetSockSetState *ebpf.Program `ebpf:"rw_inet_sock_set_state"`
}

type lruSched struct {
	SchedStart *ebpf.Map     `ebpf:"sched_start"`
	Wakeup     *ebpf.Program `ebpf:"rw_sched_wakeup"`
	WakeupNew  *ebpf.Program `ebpf:"rw_sched_wakeup_new"`
	Switch     *ebpf.Program `ebpf:"rw_sched_switch"`
	Exit       *ebpf.Program `ebpf:"rw_sched_exit"`
}

type tlsSched struct {
	SchedTLS  *ebpf.Map     `ebpf:"sched_tls"`
	Wakeup    *ebpf.Program `ebpf:"rw_sched_wakeup_t"`
	WakeupNew *ebpf.Program `ebpf:"rw_sched_wakeup_new_t"`
	Switch    *ebpf.Program `ebpf:"rw_sched_switch_t"`
}

// Kernel owns the loaded eBPF objects and attached links.
type Kernel struct {
	objs     commonObjects
	sched    map[string]*ebpf.Program
	schedMap *ebpf.Map
	closers  []interface{ Close() error }
	links    []link.Link
	ncpu     int
	// Backend is the scheduler backend actually loaded ("tls" or "lru").
	Backend string
	// BackendNote explains an automatic choice or fallback.
	BackendNote string
	// SchedClock is the clock run-queue waits are timed with ("ktime" or
	// "rq"); SchedClockNote says why.
	SchedClock     string
	SchedClockNote string

	cfgMu   sync.Mutex
	cfg     Config   // last policy config (SetConfig)
	traced  []uint32 // traced tgids (SetTraced)
	tracedM uint32   // traced_min_ns
	tracedR bool     // ring mode

	// kernel history ring (rewindkr object); nil when the plain object is
	// loaded, krNote says why
	kr     *kring
	krNote string
}

// WringLen mirrors RW_WRING_LEN.
const WringLen = 1024

// Wait kinds in a wait ring (enum rw_wait_kind).
const (
	WaitRunQ   = 1
	WaitIOWait = 2
	WaitDState = 3
)

// Wait is one wait of a traced thread (struct rw_wait).
type Wait struct {
	EndNs uint64 // monotonic
	LenNs uint32
	Kind  uint32
}

// WaitRing is one traced thread's recent waits (struct rw_wring). Head is
// the number of waits ever written; the last min(Head, WringLen) are kept.
type WaitRing struct {
	Tgid uint32
	Head uint32
	W    [WringLen]Wait
}

// WaitRings calls fn for every traced thread's ring (ring mode). The ring
// is reused between calls: copy what you keep.
func (k *Kernel) WaitRings(fn func(tid uint32, r *WaitRing)) error {
	var tid uint32
	r := new(WaitRing)
	it := k.objs.Wrings.Iterate()
	for it.Next(&tid, r) {
		fn(tid, r)
	}
	return it.Err()
}

// dropRings deletes the rings of threads whose process is not traced.
func (k *Kernel) dropRings(keep map[uint32]bool) {
	var tid uint32
	r := new(WaitRing)
	var del []uint32
	it := k.objs.Wrings.Iterate()
	for it.Next(&tid, r) {
		if !keep[r.Tgid] {
			del = append(del, tid)
		}
	}
	for _, t := range del {
		_ = k.objs.Wrings.Delete(t)
	}
}

// TracedMax: how many processes can be traced at once (RW_TRACED_MAX).
const TracedMax = 64

// SetTraced replaces the set of traced processes (kernel tgids): their
// run-queue waits >= minNs are emitted whatever the policy thresholds, and
// their uninterruptible sleeps become io_sleep events. Empty turns it off.
func (k *Kernel) SetTraced(tgids []uint32, minNs uint32, ring bool) error {
	if len(tgids) > TracedMax {
		tgids = tgids[:TracedMax]
	}
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	want := make(map[uint32]bool, len(tgids))
	for _, t := range tgids {
		want[t] = true
		if err := k.objs.Traced.Update(t, uint32(1), ebpf.UpdateAny); err != nil {
			return err
		}
	}
	for _, t := range k.traced {
		if !want[t] {
			_ = k.objs.Traced.Delete(t)
		}
	}
	k.traced = append(k.traced[:0], tgids...)
	k.tracedM, k.tracedR = minNs, ring
	if err := k.writeConfig(); err != nil {
		return err
	}
	k.dropRings(want)
	return nil
}

func (k *Kernel) writeConfig() error {
	c := k.cfg
	c.TracedN, c.TracedMinNs = uint32(len(k.traced)), k.tracedM
	if k.tracedR {
		c.TracedRing = 1
	}
	if k.SchedClock == "rq" {
		c.SchedRqclock = 1
	}
	c.KrOn, c.KrFull, c.KrNcpu, c.KrSlots = 0, 0, 0, 0
	c.KtOn, c.KtCount, c.KtSchedNs, c.KtBlockNs, c.KtWindowNs = 0, 0, 0, 0, 0
	if kr := k.kr; kr != nil && kr.inner != nil {
		c.KrNcpu, c.KrSlots = uint32(kr.ncpu), kr.slots
		if kr.on {
			c.KrOn = 1
			if kr.full {
				c.KrFull = 1
			}
			if t := kr.kt; t.On {
				c.KtOn, c.KtCount, c.KtSchedNs, c.KtBlockNs, c.KtWindowNs = 1, t.Count, t.SchedNs, t.BlockNs, uint64(t.Window)
			}
		}
	}
	return k.objs.RwCfg.Update(uint32(0), &c, ebpf.UpdateAny)
}

// clocksources that are read without leaving the CPU (TSC or a paravirt
// page/counter, readable from the vDSO). Anything else (acpi_pm, hpet,
// hyperv_clocksource_msr, jiffies) traps or does port/MMIO I/O on every
// read, which a VM turns into an exit.
var fastClocksources = map[string]bool{"tsc": true, "tsc-early": true, "kvm-clock": true,
	"hyperv_clocksource_tsc_page": true, "arch_sys_counter": true, "xen": true}

const clocksourcePath = "/sys/devices/system/clocksource/clocksource0/current_clocksource"

func pickSchedClock(want string) (string, string, error) {
	cs := "unknown"
	if b, err := os.ReadFile(clocksourcePath); err == nil {
		cs = strings.TrimSpace(string(b))
	}
	switch want {
	case "", "auto":
		if fastClocksources[cs] {
			return "ktime", "clocksource " + cs, nil
		}
		if ok, why := rqClockOK(); !ok {
			return "ktime", "clocksource " + cs + " is slow to read, but " + why, nil
		}
		return "rq", "clocksource " + cs + " is slow to read: run-queue waits use the scheduler's rq clock", nil
	case "ktime":
		return "ktime", "set by flag (clocksource " + cs + ")", nil
	case "rq":
		if ok, why := rqClockOK(); !ok {
			return "", "", fmt.Errorf("sched clock rq: %s", why)
		}
		return "rq", "set by flag (clocksource " + cs + ")", nil
	}
	return "", "", fmt.Errorf("unknown sched clock %q (auto|ktime|rq)", want)
}

// rqClockOK: the rq clock is reached through cfs_rq->rq, which exists only
// with CONFIG_FAIR_GROUP_SCHED (cgroup CPU control; every distro kernel).
func rqClockOK() (bool, string) {
	spec, err := btf.LoadKernelSpec()
	if err != nil {
		return false, "kernel BTF: " + err.Error()
	}
	var cfs *btf.Struct
	if err := spec.TypeByName("cfs_rq", &cfs); err != nil {
		return false, "no struct cfs_rq in kernel BTF"
	}
	for _, m := range cfs.Members {
		if m.Name == "rq" {
			return true, ""
		}
	}
	return false, "cfs_rq has no rq pointer (CONFIG_FAIR_GROUP_SCHED off)"
}

// tlsSafe reports whether task local storage may be used from scheduler
// tracepoints. Before 6.2, task storage helpers took a lock that tracing
// programs on scheduler hooks could re-enter (deadlock risk); 6.2 made the
// helpers trylock-based for tracing programs.
func tlsSafe() (bool, string) {
	ok, rel, err := kernelAtLeast(6, 2)
	if err != nil {
		return false, err.Error()
	}
	if !ok {
		return false, fmt.Sprintf("kernel %s < 6.2: task storage on scheduler hooks is not re-entrancy safe", rel)
	}
	return true, ""
}

// kernelAtLeast compares the running kernel's release with maj.min.
func kernelAtLeast(maj, min int) (bool, string, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return false, "", fmt.Errorf("uname failed: %w", err)
	}
	rel := unix.ByteSliceToString(u.Release[:])
	var a, b int
	if _, err := fmt.Sscanf(rel, "%d.%d", &a, &b); err != nil {
		return false, rel, fmt.Errorf("cannot parse kernel release %s", rel)
	}
	return a > maj || (a == maj && b >= min), rel, nil
}

// lruMapEntries: load-time MaxEntries of the LRU hash maps (bpf/rewind.bpf.c
// declares smaller sizes). rq_infos: one entry per block request between
// insert/issue and completion. sched_start (lru backend, kernels < 6.2): one
// entry per runnable task waiting for a CPU. Kernel memory for both is
// reported per map in rewind_bpf_map_memlock_bytes.
var lruMapEntries = map[string]uint32{"rq_infos": 65536, "sched_start": 65536}

// sizeLRUMaps raises the LRU maps of in-flight state to lruMapEntries. When
// full, LRU eviction drops the OLDEST entries: the slowest block requests and
// the longest scheduler waits, exactly the ones an incident is about. Same
// programs, larger maps; the C sizes (8192 / 16384) are not changed.
func sizeLRUMaps(spec *ebpf.CollectionSpec) {
	for name, n := range lruMapEntries {
		if m, ok := spec.Maps[name]; ok && m.MaxEntries < n {
			m.MaxEntries = n
		}
	}
}

func Load(opts Options) (*Kernel, error) {
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("remove memlock: %w", err)
	}
	ncpu, err := ebpf.PossibleCPU()
	if err != nil {
		return nil, err
	}
	if opts.RingBufBytes != 0 && (opts.RingBufBytes&(opts.RingBufBytes-1) != 0 || opts.RingBufBytes < 4096) {
		return nil, fmt.Errorf("ring buffer size %d must be a power of two >= 4096", opts.RingBufBytes)
	}
	// The object with the kernel history ring uses fetch-and-add atomics
	// (kernel >= 5.12). Older kernels, or a failure to load it, get the
	// plain object: the agent then streams events as before.
	krNote := ""
	useKR := !opts.NoKRing
	if ok, rel, err := kernelAtLeast(5, 12); err != nil || !ok {
		useKR, krNote = false, fmt.Sprintf("kernel %s < 5.12 (BPF fetch-and-add atomics)", rel)
	} else if opts.NoKRing {
		krNote = "not loaded: start the agent with --kernel-ring=on (or --history kernel) to use the kernel history ring"
	}
	newSpec := func(kr bool) (*ebpf.CollectionSpec, error) {
		var spec *ebpf.CollectionSpec
		var err error
		if kr {
			spec, err = loadRewindkr()
		} else {
			spec, err = loadRewind()
		}
		if err != nil {
			return nil, err
		}
		if opts.RingBufBytes != 0 {
			spec.Maps["events"].MaxEntries = opts.RingBufBytes
		}
		if m, ok := spec.Maps["kr_heads"]; ok {
			m.MaxEntries = uint32(2 * ncpu)
		}
		sizeLRUMaps(spec)
		return spec, nil
	}
	spec, err := newSpec(useKR)
	if err != nil {
		return nil, err
	}
	backend, note := opts.SchedBackend, ""
	switch backend {
	case "", "auto":
		if ok, why := tlsSafe(); ok {
			backend = "tls"
		} else {
			backend, note = "lru", why
		}
	case "tls", "lru":
	default:
		return nil, fmt.Errorf("unknown sched backend %q (auto|tls|lru)", backend)
	}

	loadBackend := func(spec *ebpf.CollectionSpec) (*Kernel, string, string, error) {
		b, n := backend, note
		k := &Kernel{}
		err := k.load(spec, b)
		if err != nil && b == "tls" && (opts.SchedBackend == "" || opts.SchedBackend == "auto") {
			n = "task storage backend failed to load, fell back to lru: " + err.Error()
			k = &Kernel{}
			b = "lru"
			err = k.load(spec, b)
		}
		return k, b, n, err
	}
	k, backend, note, err := loadBackend(spec)
	if err != nil && useKR {
		krErr := err
		if spec, err = newSpec(false); err != nil {
			return nil, err
		}
		k, backend, note, err = loadBackend(spec)
		krNote = "kernel ring object failed to load, using the plain one: " + krErr.Error()
	}
	if err != nil {
		var ve *ebpf.VerifierError
		if errors.As(err, &ve) {
			return nil, fmt.Errorf("verifier: %+v", ve)
		}
		return nil, err
	}
	k.Backend, k.BackendNote = backend, note
	k.krNote = krNote
	if k.SchedClock, k.SchedClockNote, err = pickSchedClock(opts.SchedClock); err != nil {
		k.Close()
		return nil, err
	}
	k.ncpu = ncpu
	if k.kr != nil {
		k.kr.ncpu = ncpu
	}
	return k, nil
}

func (k *Kernel) load(spec *ebpf.CollectionSpec, backend string) error {
	if _, ok := spec.Maps["kr_rings"]; ok {
		k.kr = &kring{}
		if backend == "tls" {
			var o struct {
				commonObjects
				tlsSched
				krObjects
			}
			if err := spec.LoadAndAssign(&o, nil); err != nil {
				k.kr = nil
				return err
			}
			k.kr.objs = o.krObjects
			k.objs = o.commonObjects
			k.schedMap = o.SchedTLS
			k.sched = map[string]*ebpf.Program{"sched_wakeup": o.tlsSched.Wakeup, "sched_wakeup_new": o.tlsSched.WakeupNew, "sched_switch": o.tlsSched.Switch}
			k.closers = []interface{ Close() error }{o.SchedTLS, o.tlsSched.Wakeup, o.tlsSched.WakeupNew, o.tlsSched.Switch}
			return nil
		}
		var o struct {
			commonObjects
			lruSched
			krObjects
		}
		if err := spec.LoadAndAssign(&o, nil); err != nil {
			k.kr = nil
			return err
		}
		k.kr.objs = o.krObjects
		k.objs = o.commonObjects
		k.schedMap = o.SchedStart
		k.sched = map[string]*ebpf.Program{"sched_wakeup": o.lruSched.Wakeup, "sched_wakeup_new": o.lruSched.WakeupNew,
			"sched_switch": o.lruSched.Switch, "sched_process_exit": o.lruSched.Exit}
		k.closers = []interface{ Close() error }{o.SchedStart, o.lruSched.Wakeup, o.lruSched.WakeupNew, o.lruSched.Switch, o.lruSched.Exit}
		return nil
	}
	if backend == "tls" {
		var o struct {
			commonObjects
			tlsSched
		}
		if err := spec.LoadAndAssign(&o, nil); err != nil {
			return err
		}
		k.objs = o.commonObjects
		k.schedMap = o.SchedTLS
		k.sched = map[string]*ebpf.Program{"sched_wakeup": o.tlsSched.Wakeup, "sched_wakeup_new": o.tlsSched.WakeupNew, "sched_switch": o.tlsSched.Switch}
		k.closers = []interface{ Close() error }{o.SchedTLS, o.tlsSched.Wakeup, o.tlsSched.WakeupNew, o.tlsSched.Switch}
		return nil
	}
	var o struct {
		commonObjects
		lruSched
	}
	if err := spec.LoadAndAssign(&o, nil); err != nil {
		return err
	}
	k.objs = o.commonObjects
	k.schedMap = o.SchedStart
	k.sched = map[string]*ebpf.Program{"sched_wakeup": o.lruSched.Wakeup, "sched_wakeup_new": o.lruSched.WakeupNew,
		"sched_switch": o.lruSched.Switch, "sched_process_exit": o.lruSched.Exit}
	k.closers = []interface{ Close() error }{o.SchedStart, o.lruSched.Wakeup, o.lruSched.WakeupNew, o.lruSched.Switch, o.lruSched.Exit}
	return nil
}

// Attach attaches all programs. Failures are returned per program so the
// caller can report unsupported hooks instead of assuming support.
func (k *Kernel) Attach() (attached []string, failed map[string]error) {
	failed = map[string]error{}
	progs := map[string]*ebpf.Program{
		"block_rq_insert":     k.objs.BlockRqInsert,
		"block_rq_issue":      k.objs.BlockRqIssue,
		"block_rq_complete":   k.objs.BlockRqComplete,
		"tcp_retransmit_skb":  k.objs.TcpRetransmitSkb,
		"inet_sock_set_state": k.objs.InetSockSetState,
	}
	for name, p := range k.sched {
		progs[name] = p
	}
	// Before 5.11 block_rq_insert/issue pass (q, rq): the program would key
	// requests by the queue pointer and never match a completion, so block
	// latency would vanish without an error. Report them as unsupported.
	if ok, rel, err := kernelAtLeast(5, 11); err == nil && !ok {
		for _, name := range []string{"block_rq_insert", "block_rq_issue"} {
			failed[name] = fmt.Errorf("kernel %s < 5.11: tracepoint arguments are (q, rq); block latency is not recorded", rel)
			delete(progs, name)
		}
	}
	for name, p := range progs {
		l, err := link.AttachTracing(link.TracingOptions{Program: p})
		if err != nil {
			failed[name] = err
			continue
		}
		k.links = append(k.links, l)
		attached = append(attached, name)
	}
	// The parsed vmlinux BTF (tens of MiB) is only needed for CO-RE
	// relocation and attach target lookup; drop it once everything is attached.
	btf.FlushKernelSpec()
	debug.FreeOSMemory()
	return attached, failed
}

func (k *Kernel) SetConfig(c Config) error {
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	k.cfg = c
	return k.writeConfig()
}

// ReadStats reads every counter, one map lookup each: the result is not an
// atomic snapshot. The order makes it consistent where it matters: every
// event increments SEEN before its outcome (filtered, sampled out, emitted,
// lost), so outcomes are read first and SEEN last. An outcome that is
// already counted then has its SEEN counted too, and emitted <= seen holds
// for the cumulative values of every snapshot (bundle.Verify relies on it).
// Interval deltas still carry the few events that ran between the lookups
// (+-8 per second measured at ~60k sched events/s).
func (k *Kernel) ReadStats() (Stats, error) {
	var s Stats
	vals := make([]uint64, k.ncpu)
	read := func(i int) error {
		if err := k.objs.Stats.Lookup(uint32(i), &vals); err != nil {
			return err
		}
		for _, v := range vals {
			s[i] += v
		}
		return nil
	}
	for i := 0; i < StMax; i++ {
		if isSeen(i) {
			continue
		}
		if err := read(i); err != nil {
			return s, err
		}
	}
	for src := 0; src < SrcMax; src++ {
		if err := read(src*StPerSrc + StSeen); err != nil {
			return s, err
		}
	}
	return s, nil
}

func isSeen(i int) bool { return i < SrcMax*StPerSrc && i%StPerSrc == StSeen }

func (k *Kernel) ReadHists() (Hists, error) {
	var h Hists
	vals := make([]rewindRwHist, k.ncpu)
	for key := 0; key < 2; key++ {
		if err := k.objs.Hists.Lookup(uint32(key), &vals); err != nil {
			return h, err
		}
		for _, v := range vals {
			for i := range v.Slots {
				h[key][i] += v.Slots[i]
			}
		}
	}
	return h, nil
}

func (k *Kernel) NewReader() (*ringbuf.Reader, error) { return ringbuf.NewReader(k.objs.Events) }

// MapMemory reports the kernel's memlock accounting (bytes) per map, read from
// /proc/self/fdinfo. This is kernel memory not included in the agent's RSS.
func (k *Kernel) MapMemory() map[string]uint64 {
	out := map[string]uint64{}
	for name, m := range map[string]*ebpf.Map{
		"events": k.objs.Events, "rw_cfg": k.objs.RwCfg, "stats": k.objs.Stats,
		"hists": k.objs.Hists, "sched_" + k.Backend: k.schedMap, "rq_infos": k.objs.RqInfos,
		"traced": k.objs.Traced, "sleep_start": k.objs.SleepStart, "wrings": k.objs.Wrings,
	} {
		out[name] = fdinfoMemlock(m.FD())
	}
	if kr := k.kr; kr != nil {
		k.cfgMu.Lock()
		out["kr_heads"] = fdinfoMemlock(kr.objs.KrHeads.FD())
		out["kr_ctl"] = fdinfoMemlock(kr.objs.KrCtl.FD())
		if kr.inner != nil {
			out["kr_ring"] = fdinfoMemlock(kr.inner.FD())
		}
		k.cfgMu.Unlock()
	}
	return out
}

func fdinfoMemlock(fd int) uint64 {
	f, err := os.Open(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "memlock:"); ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

func (k *Kernel) Close() {
	for _, l := range k.links {
		l.Close()
	}
	if kr := k.kr; kr != nil {
		k.cfgMu.Lock()
		if kr.inner != nil {
			k.krFreeInner()
		}
		if kr.ctlMem != nil {
			unix.Munmap(kr.ctlMem)
			kr.ctlMem, kr.ctl = nil, nil
		}
		kr.objs.KrRings.Close()
		kr.objs.KrHeads.Close()
		kr.objs.KrCtl.Close()
		k.cfgMu.Unlock()
	}
	for _, c := range k.closers {
		if c != nil {
			c.Close()
		}
	}
	for _, c := range []interface{ Close() error }{k.objs.Events, k.objs.RwCfg, k.objs.Stats, k.objs.Hists, k.objs.RqInfos, k.objs.Traced, k.objs.SleepStart, k.objs.Wrings, k.objs.WringZero,
		k.objs.BlockRqInsert, k.objs.BlockRqIssue, k.objs.BlockRqComplete, k.objs.TcpRetransmitSkb, k.objs.InetSockSetState} {
		if c != nil {
			c.Close()
		}
	}
}
