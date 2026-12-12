package kbpf

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"
	"github.com/cilium/ebpf/rlimit"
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
}

// Kernel owns the loaded eBPF objects and attached links.
type Kernel struct {
	objs  rewindObjects
	links []link.Link
	ncpu  int
}

func Load(opts Options) (*Kernel, error) {
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("remove memlock: %w", err)
	}
	spec, err := loadRewind()
	if err != nil {
		return nil, err
	}
	if opts.RingBufBytes != 0 {
		if opts.RingBufBytes&(opts.RingBufBytes-1) != 0 || opts.RingBufBytes < 4096 {
			return nil, fmt.Errorf("ring buffer size %d must be a power of two >= 4096", opts.RingBufBytes)
		}
		spec.Maps["events"].MaxEntries = opts.RingBufBytes
	}
	k := &Kernel{}
	if err := spec.LoadAndAssign(&k.objs, nil); err != nil {
		var ve *ebpf.VerifierError
		if errors.As(err, &ve) {
			return nil, fmt.Errorf("verifier: %+v", ve)
		}
		return nil, err
	}
	n, err := ebpf.PossibleCPU()
	if err != nil {
		k.objs.Close()
		return nil, err
	}
	k.ncpu = n
	return k, nil
}

// Attach attaches all programs. Failures are returned per program so the
// caller can report unsupported hooks instead of assuming support.
func (k *Kernel) Attach() (attached []string, failed map[string]error) {
	failed = map[string]error{}
	progs := map[string]*ebpf.Program{
		"sched_wakeup":        k.objs.RwSchedWakeup,
		"sched_wakeup_new":    k.objs.RwSchedWakeupNew,
		"sched_switch":        k.objs.RwSchedSwitch,
		"sched_process_exit":  k.objs.RwSchedExit,
		"block_rq_insert":     k.objs.RwBlockRqInsert,
		"block_rq_issue":      k.objs.RwBlockRqIssue,
		"block_rq_complete":   k.objs.RwBlockRqComplete,
		"tcp_retransmit_skb":  k.objs.RwTcpRetransmitSkb,
		"inet_sock_set_state": k.objs.RwInetSockSetState,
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
	return k.objs.RwCfg.Update(uint32(0), &c, ebpf.UpdateAny)
}

func (k *Kernel) ReadStats() (Stats, error) {
	var s Stats
	vals := make([]uint64, k.ncpu)
	for i := 0; i < StMax; i++ {
		if err := k.objs.Stats.Lookup(uint32(i), &vals); err != nil {
			return s, err
		}
		for _, v := range vals {
			s[i] += v
		}
	}
	return s, nil
}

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
		"hists": k.objs.Hists, "sched_start": k.objs.SchedStart, "rq_infos": k.objs.RqInfos,
	} {
		out[name] = fdinfoMemlock(m.FD())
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
	k.objs.Close()
}
