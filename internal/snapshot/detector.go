package snapshot

import (
	"math"
	"sort"
	"sync/atomic"
	"time"
)

// Detector evaluates state rules on each periodic keyframe, so faults that
// never move the per-second signals (PSI, run-queue, block latency,
// retransmits) can still trigger a capture: OOM kills, memory.high stalls,
// connection leaks, pid/fd limits, filesystems filling up (experiment M:
// these were captured only by a manual trigger).
//
// Cost: indicators are computed once per keyframe (the new keyframe's gauges
// and its rates against the previous keyframe) and cached; the baseline is a
// median over the cached values. Nothing is recomputed over the window.

type StateRule struct {
	Name        string
	Indicator   string  // component.name, see indicators.go
	Min         float64 // absolute floor (overrides the indicator's own min when > 0)
	Consecutive int     // keyframes in a row
	Rising      bool    // also require the value to grow over the streak
}

type StateFire struct {
	Rule      string
	Indicator string
	Value     float64
	Threshold float64
	Baseline  float64
	Unit      string
	Streak    int
	TsMonoNs  uint64
	Top       []Contrib
}

type detPoint struct {
	ts   uint64
	vals map[string]float64
	rss  map[procKey]uint64 // per-process RSS, for growth over the window
}

type Detector struct {
	hist   []detPoint
	prev   *Keyframe
	streak map[string]int
	armed  map[string]bool
	series map[string][]float64 // values over the current streak (for Rising)
	// RSS when a process was first seen: the growth base for processes that
	// started inside the window (a leak that starts with its process; found
	// after the validation run, where memory_leak was never triggered)
	firstRSS map[procKey]uint64
	// BaselineGap: newest points excluded from the baseline (the fault itself);
	// Window: history kept; MinBaseline: points needed before any rule can fire.
	BaselineGap, Window uint64
	MinBaseline         int
	// cost accounting (read by the status API from another goroutine)
	evals, totalNs, maxNs atomic.Uint64
}

// DetectorStats: CPU-bound cost of evaluating the state rules, per keyframe.
type DetectorStats struct {
	Evaluations uint64  `json:"evaluations"`
	MeanUs      float64 `json:"mean_us"`
	MaxUs       float64 `json:"max_us"`
}

func (d *Detector) Stats() DetectorStats {
	n := d.evals.Load()
	s := DetectorStats{Evaluations: n, MaxUs: float64(d.maxNs.Load()) / 1e3}
	if n > 0 {
		s.MeanUs = math.Round(float64(d.totalNs.Load())/float64(n)/10) / 100
	}
	return s
}

func NewDetector() *Detector {
	return &Detector{streak: map[string]int{}, armed: map[string]bool{}, series: map[string][]float64{}, firstRSS: map[procKey]uint64{},
		BaselineGap: 15e9, Window: 120e9, MinBaseline: 5}
}

// Rearm re-arms a state rule whose trigger was not accepted (see
// trigger.Engine.Rearm). A streak still at or above Consecutive fires on the
// next keyframe that stays above threshold.
func (d *Detector) Rearm(name string) {
	if _, ok := d.armed[name]; ok {
		d.armed[name] = true
	}
}

// counters: counts over one keyframe interval (rates() of the previous and
// the new keyframe) whose normal value is zero; compared as is, without a
// baseline ("drops per keyframe"). Compare (incident view) instead sums them
// over the fault window against a baseline scaled to that window.
var detCounters = map[string]bool{iOOM: true, iCgOOM: true, iListenOvf: true, iKmsgErr: true}

// Observe feeds the newest periodic keyframe and returns the rules that fired.
func (d *Detector) Observe(k *Keyframe, rules []StateRule) []StateFire {
	if k == nil {
		return nil
	}
	t0 := time.Now()
	defer func() {
		ns := uint64(time.Since(t0))
		d.evals.Add(1)
		d.totalNs.Add(ns)
		for m := d.maxNs.Load(); ns > m && !d.maxNs.CompareAndSwap(m, ns); m = d.maxNs.Load() {
		}
	}()
	vals := gauges(k, nil)
	var top tops
	if d.prev != nil && k.Ts() > d.prev.Ts() {
		for n, v := range rates(d.prev, k, nil) {
			vals[n] = v
		}
	}
	n, _ := kmsgCauseCount(k)
	vals[iKmsgErr] = n
	rss := make(map[procKey]uint64, len(k.Processes))
	for _, p := range k.Processes {
		rss[p.key()] = p.RSSBytes
	}
	// RSS growth of one process since the oldest point in the window
	// (same definition as Compare's max_rss_growth_mb)
	growTop := ""
	for key := range d.firstRSS {
		if _, live := rss[key]; !live {
			delete(d.firstRSS, key)
		}
	}
	for key, v := range rss {
		if _, seen := d.firstRSS[key]; !seen {
			d.firstRSS[key] = v
		}
	}
	if len(d.hist) > 0 && len(k.Processes) > 0 {
		old := d.hist[0].rss
		var g float64
		for _, p := range k.Processes {
			key := p.key()
			r0, ok := old[key]
			if !ok {
				r0, ok = d.firstRSS[key]
			}
			if ok && p.RSSBytes > r0 {
				if v := float64(p.RSSBytes-r0) / (1 << 20); v > g {
					g, growTop = v, p.Comm
				}
			}
		}
		vals[iRSSGrowth] = g
	}
	d.prev = k
	now := k.Ts()
	// baseline from cached points older than the gap
	base := map[string][]float64{}
	nb := 0
	for _, p := range d.hist {
		if p.ts+d.BaselineGap <= now {
			nb++
			for n, v := range p.vals {
				base[n] = append(base[n], v)
			}
		}
	}
	if sb, ok := vals["_slab"]; ok && len(base["_slab"]) > 0 {
		vals[iSlabMem] = sb - median(base["_slab"])
	}
	d.hist = append(d.hist, detPoint{now, vals, rss})
	for len(d.hist) > 0 && d.hist[0].ts+d.Window < now {
		d.hist = d.hist[1:]
	}
	if nb < d.MinBaseline {
		return nil
	}
	var out []StateFire
	for _, r := range rules {
		sp, ok := specs[r.Indicator]
		v, have := vals[r.Indicator]
		if !ok || !have {
			d.streak[r.Name], d.series[r.Name] = 0, nil
			continue
		}
		b := 0.0
		if !detCounters[r.Indicator] && r.Indicator != iSlabMem {
			b = median(base[r.Indicator])
		}
		min := sp.min
		if r.Min > 0 {
			min = r.Min
		}
		thr := math.Max(min, b*sp.factor+sp.add)
		if detCounters[r.Indicator] || r.Indicator == iSlabMem {
			thr = math.Max(min, sp.add)
		}
		if _, seen := d.armed[r.Name]; !seen {
			d.armed[r.Name] = true
		}
		if v >= thr {
			d.streak[r.Name]++
			d.series[r.Name] = append(d.series[r.Name], v)
		} else {
			d.streak[r.Name], d.series[r.Name] = 0, nil
			if v < thr*0.7 {
				d.armed[r.Name] = true // re-arm only once clearly back below
			}
			continue
		}
		cons := max(1, r.Consecutive)
		if !d.armed[r.Name] || d.streak[r.Name] < cons {
			continue
		}
		if r.Rising && !rising(d.series[r.Name], sp.add) {
			continue
		}
		d.armed[r.Name] = false
		if top == nil {
			top = tops{}
			gauges(k, top) // attribution only for the keyframe that fired
			if growTop != "" {
				top[iRSSGrowth] = []Contrib{{Name: growTop, Value: round3(vals[iRSSGrowth])}}
			}
		}
		out = append(out, StateFire{Rule: r.Name, Indicator: r.Indicator, Value: round3(v), Threshold: round3(thr),
			Baseline: round3(b), Unit: sp.unit, Streak: d.streak[r.Name], TsMonoNs: now, Top: top[r.Indicator]})
	}
	return out
}

// rising: non-decreasing over the streak and grew by at least `by` (or 1).
func rising(v []float64, by float64) bool {
	if len(v) < 2 {
		return false
	}
	for i := 1; i < len(v); i++ {
		if v[i] < v[i-1] {
			return false
		}
	}
	return v[len(v)-1]-v[0] >= math.Max(by, 1)
}

// kmsgCauseCount: kernel log records in one keyframe that match a known
// failure pattern (OOM, hung task, lockup, I/O error, conntrack full ...).
// Priority alone is not used for triggering: drivers log at err level often.
func kmsgCauseCount(k *Keyframe) (float64, []string) {
	s, ok := comp[KmsgState](k, "kmsg")
	if !ok {
		return 0, nil
	}
	var n float64
	var lines []string
	for _, r := range s.Records {
		if kmsgCause.MatchString(r.Message) {
			n++
			if len(lines) < 3 {
				lines = append(lines, r.Message)
			}
		}
	}
	return n, lines
}

// IndicatorKeys lists every indicator a state rule may reference.
func IndicatorKeys() []string {
	var k []string
	for n := range specs {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}
