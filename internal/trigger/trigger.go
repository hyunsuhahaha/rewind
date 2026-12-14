// Package trigger decides when an incident should START. It never decides
// what CAUSED it: a trigger is a detection, not a diagnosis.
//
// Each rule evaluates one per-second signal and fires only after N
// consecutive windows above threshold (debounce). After firing, the rule is
// disarmed until the signal falls below threshold*ClearRatio for N windows
// (hysteresis). Node-level cooldown is enforced by the recorder.
package trigger

import (
	"strings"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"rewind/internal/event"
	"rewind/internal/sampler"
)

type Rule struct {
	Name        string  `json:"name"`
	Signal      string  `json:"signal"`
	Threshold   float64 `json:"threshold"`
	Unit        string  `json:"unit"`
	Consecutive int     `json:"consecutive"`
	ClearRatio  float64 `json:"clear_ratio"`
	MinCount    uint64  `json:"min_count,omitempty"` // for histogram signals: ignore windows with fewer samples
	// Baseline-relative threshold: effective = max(Threshold, quantile(baseline) * BaselineFactor).
	// The baseline is learned only from windows where the rule is armed and below
	// threshold, so an incident does not contaminate it. Until MinBaseline windows
	// were observed the rule cannot fire (startup grace: no baseline, no detection).
	BaselineQuantile float64 `json:"baseline_quantile"`
	BaselineFactor   float64 `json:"baseline_factor"`
	BaselineWindow   int     `json:"baseline_window"`
	MinBaseline      int     `json:"min_baseline"`
	// Ceiling caps the effective threshold of bounded signals (PSI <= 100%).
	// If baseline*factor exceeds it, the rule is reported as insensitive: the
	// host's normal level is too close to the maximum for this signal to discriminate.
	Ceiling float64 `json:"ceiling,omitempty"`
	Enabled bool    `json:"enabled"`
}

type Policy struct {
	Rules []Rule `json:"rules"`
}

func DefaultPolicy() Policy {
	b := func(r Rule) Rule {
		r.BaselineQuantile, r.BaselineFactor, r.BaselineWindow, r.MinBaseline, r.Enabled = 0.9, 1.2, 300, 30, true
		return r
	}
	return Policy{Rules: []Rule{
		b(Rule{Name: "cpu_psi", Signal: "psi_cpu_some_pct", Threshold: 60, Unit: "%", Consecutive: 4, ClearRatio: 0.7, Ceiling: 95}),
		b(Rule{Name: "cpu_saturation", Signal: "runnable_per_cpu", Threshold: 1.5, Unit: "runnable/cpu", Consecutive: 4, ClearRatio: 0.6}),
		b(Rule{Name: "disk_queue", Signal: "disk_queue_depth", Threshold: 8, Unit: "requests in flight", Consecutive: 3, ClearRatio: 0.5}),
		b(Rule{Name: "io_psi", Signal: "psi_io_some_pct", Threshold: 40, Unit: "%", Consecutive: 3, ClearRatio: 0.6, Ceiling: 95}),
		b(Rule{Name: "sched_latency", Signal: "sched_p99_le_us", Threshold: 65536, Unit: "us", Consecutive: 4, ClearRatio: 0.5, MinCount: 200}),
		b(Rule{Name: "block_latency", Signal: "block_p99_le_us", Threshold: 65536, Unit: "us", Consecutive: 3, ClearRatio: 0.5, MinCount: 20}),
		b(Rule{Name: "tcp_retransmit", Signal: "tcp_retransmit_per_s", Threshold: 20, Unit: "events/s", Consecutive: 3, ClearRatio: 0.3}),
		// State rules: evaluated on each periodic keyframe by snapshot.Detector,
		// not here. Signal "state:<indicator>[:rising]"; Threshold is the
		// absolute floor (0 = the indicator's own); Consecutive counts keyframes.
		// Faults that never move the per-second signals (experiment M).
		st(Rule{Name: "state_oom_kill", Signal: "state:memory.oom_kill", Threshold: 1, Unit: "kills", Consecutive: 1}),
		st(Rule{Name: "state_kernel_error", Signal: "state:kmsg.kernel_warnings", Threshold: 1, Unit: "records", Consecutive: 1}),
		st(Rule{Name: "state_memory_pressure", Signal: "state:cgroup.max_memory_pressure_pct", Threshold: 10, Unit: "% stalled", Consecutive: 2}),
		st(Rule{Name: "state_pids_limit", Signal: "state:cgroup.max_pids_pct", Threshold: 90, Unit: "% of pids.max", Consecutive: 2}),
		st(Rule{Name: "state_fd_limit", Signal: "state:process.max_fd_pct", Threshold: 90, Unit: "% of RLIMIT_NOFILE", Consecutive: 2}),
		st(Rule{Name: "state_close_wait", Signal: "state:socket.close_wait:rising", Threshold: 20, Unit: "sockets", Consecutive: 3}),
		st(Rule{Name: "state_syn_sent", Signal: "state:socket.syn_sent", Threshold: 20, Unit: "sockets", Consecutive: 2}),
		st(Rule{Name: "state_listen_overflow", Signal: "state:netstat.listen_overflows", Threshold: 10, Unit: "drops/keyframe", Consecutive: 1}),
		st(Rule{Name: "state_slab_growth", Signal: "state:memory.slab_growth_mb", Threshold: 128, Unit: "MB", Consecutive: 2}),
		st(Rule{Name: "state_fs_full", Signal: "state:fs.max_used_pct", Threshold: 95, Unit: "% used", Consecutive: 2}),
		st(Rule{Name: "state_fs_inodes", Signal: "state:fs.max_inodes_used_pct", Threshold: 95, Unit: "% inodes", Consecutive: 2}),
		// from the failure catalog (docs/failure-catalog.md), before experiment N2
		st(Rule{Name: "state_time_wait", Signal: "state:socket.time_wait:rising", Threshold: 10000, Unit: "sockets", Consecutive: 2}),
		st(Rule{Name: "state_fs_read_only", Signal: "state:fs.read_only_count", Threshold: 1, Unit: "filesystems", Consecutive: 1}),
		// throttling that is normal for a workload is absorbed by the baseline
		// (factor 2 + 10 points); a sudden majority of throttled periods fires
		st(Rule{Name: "state_cpu_throttling", Signal: "state:cgroup.max_throttled_pct", Threshold: 50, Unit: "% of periods", Consecutive: 3}),
		// after experiment N (fsync_storm undetected: PSI io 15.9%, queue 1.95,
		// device busy 94.7%). Bounded signal: on a host whose normal busy time
		// is above ~40% the baseline puts the threshold over 100% and the rule
		// stays silent (insensitive rather than noisy).
		st(Rule{Name: "state_disk_busy", Signal: "state:disk.busiest_util_pct", Threshold: 90, Unit: "% busy", Consecutive: 3}),
		// after experiment N (memory_leak undetected: no rule watched RSS).
		// 256 MB in at most two minutes, still growing: above the indicator's
		// 128 MB floor so a cache warm-up or one large request does not fire.
		st(Rule{Name: "state_rss_growth", Signal: "state:process.max_rss_growth_mb:rising", Threshold: 256, Unit: "MB", Consecutive: 3}),
		st(Rule{Name: "state_blocked_threads", Signal: "state:process.d_state_threads:rising", Threshold: 8, Unit: "threads", Consecutive: 3}),
	}}
}

func st(r Rule) Rule { r.Enabled = true; return r }

// IsState: rule evaluated by the keyframe detector instead of Evaluate.
func (r Rule) IsState() bool { return strings.HasPrefix(r.Signal, "state:") }

// Version is a short content hash so bundles record exactly which policy fired.
func (p Policy) Version() string {
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	return "trig-" + hex.EncodeToString(h[:4])
}

// signal returns a rule's value and its evidence count; 0 marks the window
// invalid (no samples, or the sampler could not read the source this tick).
func signal(s sampler.Sample, name string) (float64, uint64) {
	switch name {
	case "psi_cpu_some_pct":
		return s.CPUSome, s.Valid(sampler.SigPSICPU)
	case "psi_io_some_pct":
		return s.IOSome, s.Valid(sampler.SigPSIIO)
	case "runnable_per_cpu":
		return s.RunnablePerCPU, s.Valid(sampler.SigCPUStat)
	case "disk_queue_depth":
		return s.DiskQueue, 1
	case "sched_p99_le_us":
		return s.Sched.P99Us, s.Sched.Count
	case "block_p99_le_us":
		return s.Block.P99Us, s.Block.Count
	case "tcp_retransmit_per_s":
		if s.IntervalSec > 0 {
			return float64(s.TCPRetxEvents) / s.IntervalSec, 1
		}
	}
	return 0, 0
}

type ScopeItem struct {
	Key    string  `json:"key"`
	Label  string  `json:"label"`
	Value  float64 `json:"value"`
	Events int     `json:"events"`
}

// Scope is the resource range that APPEARS affected, derived from recent
// recorded events. It is a hint for focusing capture, not a cause.
type Scope struct {
	Kind  string      `json:"kind"`
	Basis string      `json:"basis"`
	Items []ScopeItem `json:"items"`
}

type Trigger struct {
	ID            string  `json:"trigger_id"`
	TsMonoNs      uint64  `json:"ts_mono_ns"`
	TsWall        string  `json:"ts_wall"`
	Type          string  `json:"type"`
	Signal        string  `json:"signal"`
	Observed      float64 `json:"observed"`
	Threshold     float64 `json:"threshold"` // effective threshold at fire time
	AbsThreshold  float64 `json:"abs_threshold"`
	Baseline      float64 `json:"baseline_quantile_value"`
	BaselineN     int     `json:"baseline_samples"`
	Unit          string  `json:"unit"`
	Consecutive   int     `json:"consecutive_windows"`
	PolicyVersion string  `json:"policy_version"`
	Scope         Scope   `json:"scope"`
	Manual        bool    `json:"manual"`
	Note          string  `json:"note,omitempty"`
}

type ruleState struct {
	above, below int
	armed        bool
	hist         []float64 // ring of baseline values
	pos          int
}

func (st *ruleState) learn(v float64, window int) {
	if window <= 0 {
		return
	}
	if len(st.hist) < window {
		st.hist = append(st.hist, v)
		return
	}
	st.hist[st.pos] = v
	st.pos = (st.pos + 1) % window
}

func (st *ruleState) quantile(q float64) float64 {
	if len(st.hist) == 0 {
		return 0
	}
	c := append([]float64(nil), st.hist...)
	sort.Float64s(c)
	i := int(q*float64(len(c)-1) + 0.5)
	return c[i]
}

// Effective returns the current effective threshold of rule i and its baseline.
func (e *Engine) Effective(i int) (thr, base float64, n int) {
	r, st := e.policy.Rules[i], &e.state[i]
	thr = r.Threshold
	if r.BaselineFactor > 0 && len(st.hist) > 0 {
		base = st.quantile(r.BaselineQuantile)
		thr = max(thr, base*r.BaselineFactor)
	}
	if r.Ceiling > 0 && thr > r.Ceiling {
		thr = r.Ceiling
	}
	return thr, base, len(st.hist)
}

// Insensitive reports whether the learned baseline makes rule i unable to
// separate incidents from normal operation.
func (e *Engine) Insensitive(i int) bool {
	r := e.policy.Rules[i]
	if r.Ceiling <= 0 || r.BaselineFactor <= 0 || len(e.state[i].hist) < r.MinBaseline {
		return false
	}
	return e.state[i].quantile(r.BaselineQuantile)*r.BaselineFactor > r.Ceiling
}

type Engine struct {
	policy Policy
	state  []ruleState
}

func NewEngine(p Policy) *Engine {
	e := &Engine{policy: p, state: make([]ruleState, len(p.Rules))}
	for i := range e.state {
		e.state[i].armed = true
	}
	return e
}

func (e *Engine) Policy() Policy { return e.policy }

func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Evaluate feeds one sample and returns the triggers that fired.
func (e *Engine) Evaluate(s sampler.Sample) []Trigger {
	var out []Trigger
	for i, r := range e.policy.Rules {
		if !r.Enabled || r.IsState() {
			continue
		}
		st := &e.state[i]
		v, n := signal(s, r.Signal)
		valid := n >= r.MinCount && n > 0
		thr, base, bn := e.Effective(i)
		if valid && bn < r.MinBaseline {
			// warm-up: learn every valid window. Detection is impossible without
			// a baseline anyway; an incident already in progress at agent start
			// becomes part of the baseline (documented limitation).
			st.learn(v, r.BaselineWindow)
			continue
		}
		if valid && v >= thr {
			st.above++
			st.below = 0
		} else {
			st.above = 0
			// hysteresis: re-arm only after Consecutive VALID windows below the
			// clear level in a row. A valid window between the clear level and
			// the threshold restarts the count. An invalid window (too few
			// samples, a failed read; block completions stop during a stall)
			// is no evidence that the signal cleared: it neither counts nor
			// resets. A rule over a device that goes idle after firing
			// re-arms once healthy traffic resumes.
			if valid {
				if v < thr*r.ClearRatio {
					st.below++
				} else {
					st.below = 0
				}
			}
			if valid && st.armed {
				// below the clear level the baseline learns freely; between it
				// and the threshold (a slow-onset incident looks like this) a
				// value is learned as at most the CURRENT baseline quantile.
				// Such values can hold the baseline but never raise it, so the
				// threshold cannot ratchet up ahead of a creeping signal (the
				// earlier "+2% per value" cap compounded: ~4% per minute).
				if base > 0 && v >= thr*r.ClearRatio {
					v = min(v, base)
				}
				st.learn(v, r.BaselineWindow)
			}
		}
		if !st.armed && st.below >= r.Consecutive {
			st.armed = true
		}
		if st.armed && st.above >= r.Consecutive && bn >= r.MinBaseline {
			st.armed = false
			st.above = 0
			out = append(out, Trigger{
				ID: NewID(), TsMonoNs: s.TsMonoNs, TsWall: s.TsWall, Type: r.Name, Signal: r.Signal,
				Observed: v, Threshold: thr, AbsThreshold: r.Threshold, Baseline: base, BaselineN: bn,
				Unit: r.Unit, Consecutive: r.Consecutive, PolicyVersion: e.policy.Version(),
			})
		}
	}
	return out
}

type RuleStatus struct {
	Rule
	EffectiveThreshold float64 `json:"effective_threshold"`
	BaselineValue      float64 `json:"baseline_quantile_value"`
	BaselineSamples    int     `json:"baseline_samples"`
	Armed              bool    `json:"armed"`
	ConsecutiveAbove   int     `json:"consecutive_above"`
	Ready              bool    `json:"ready"` // enough baseline to fire
	Insensitive        bool    `json:"insensitive"`
}

// Status exposes the live evaluation state of every rule (transparency).
func (e *Engine) Status() []RuleStatus {
	out := make([]RuleStatus, len(e.policy.Rules))
	for i, r := range e.policy.Rules {
		thr, base, n := e.Effective(i)
		out[i] = RuleStatus{Rule: r, EffectiveThreshold: thr, BaselineValue: base, BaselineSamples: n,
			Armed: e.state[i].armed, ConsecutiveAbove: e.state[i].above, Ready: n >= r.MinBaseline, Insensitive: e.Insensitive(i)}
	}
	return out
}

// Manual creates an operator trigger.
func (e *Engine) Manual(note string) Trigger {
	now := event.MonoNow()
	cp := event.Observe()
	return Trigger{ID: NewID(), TsMonoNs: now, TsWall: cp.Wall.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Type: "manual", Signal: "operator", Manual: true, Note: note, PolicyVersion: e.policy.Version()}
}

// ComputeScope ranks entities in recently recorded events for the trigger type.
// iterate must call fn for each raw record in the lookback window.
func ComputeScope(trigType string, iterate func(fn func(r event.Record))) Scope {
	type agg struct {
		label string
		val   float64
		n     int
	}
	m := map[string]*agg{}
	add := func(key, label string, v float64) {
		a := m[key]
		if a == nil {
			a = &agg{label: label}
			m[key] = a
		}
		a.val += v
		a.n++
	}
	sc := Scope{Basis: "recorded events in the last 5s before the trigger (Normal-Mode filtering applies)"}
	switch trigType {
	case "cpu_psi", "cpu_saturation", "sched_latency":
		sc.Kind = "delayed_processes"
		iterate(func(r event.Record) {
			if r.Type() == event.TypeSched {
				add(fmt.Sprintf("pid:%d", r.PID()), r.Comm(), float64(r.SchedDelayNs())/1e6)
			}
		})
	case "io_psi", "disk_queue", "block_latency":
		sc.Kind = "devices"
		iterate(func(r event.Record) {
			if r.Type() == event.TypeBlock {
				d := event.DevString(r.BlockDev())
				add("dev:"+d, d, float64(r.BlockLatencyNs())/1e6)
			}
		})
	case "tcp_retransmit":
		sc.Kind = "connections"
		iterate(func(r event.Record) {
			if r.Type() == event.TypeTCPRetx {
				k := fmt.Sprintf("%s:%d->%s:%d", r.SAddr(), r.SPort(), r.DAddr(), r.DPort())
				add(k, k, 1)
			}
		})
	default:
		sc.Kind = "node"
		return sc
	}
	for k, a := range m {
		sc.Items = append(sc.Items, ScopeItem{Key: k, Label: a.label, Value: float64(int(a.val*1000)) / 1000, Events: a.n})
	}
	sort.Slice(sc.Items, func(i, j int) bool { return sc.Items[i].Value > sc.Items[j].Value })
	if len(sc.Items) > 5 {
		sc.Items = sc.Items[:5]
	}
	if len(sc.Items) == 0 {
		sc.Kind = "node"
		sc.Basis += "; no matching events recorded, scope falls back to node"
	}
	return sc
}

// Rearm re-arms a rule whose trigger the recorder could not accept (an
// incident of another kind was capturing, persisting or cooling down). Without
// it the rule would stay disarmed until its signal cleared, so a second fault
// that starts during cooldown and never subsides would never get a bundle.
// The consecutive-above count is kept: a signal still above threshold fires
// on the next evaluation.
func (e *Engine) Rearm(name string) {
	for i := range e.policy.Rules {
		if e.policy.Rules[i].Name == name {
			e.state[i].armed = true
		}
	}
}

// SetRule changes a rule at runtime (operator console). A disabled rule keeps
// its learned baseline but does not learn while disabled; on re-enable it is
// re-armed with its consecutive counters reset so stale counts cannot fire it.
// A threshold <= 0 leaves the threshold unchanged.
func (e *Engine) SetRule(name string, enabled bool, threshold float64) error {
	for i := range e.policy.Rules {
		if e.policy.Rules[i].Name != name {
			continue
		}
		r := &e.policy.Rules[i]
		if enabled && !r.Enabled {
			e.state[i].armed, e.state[i].above, e.state[i].below = true, 0, 0
		}
		r.Enabled = enabled
		if threshold > 0 {
			r.Threshold = threshold
		}
		return nil
	}
	return fmt.Errorf("unknown trigger rule %q", name)
}
