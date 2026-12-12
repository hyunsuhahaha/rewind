package snapshot

import (
	"math"
	"sort"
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
}

type Detector struct {
	hist   []detPoint
	prev   *Keyframe
	streak map[string]int
	armed  map[string]bool
	series map[string][]float64 // values over the current streak (for Rising)
	// BaselineGap: newest points excluded from the baseline (the fault itself);
	// Window: history kept; MinBaseline: points needed before any rule can fire.
	BaselineGap, Window uint64
	MinBaseline         int
}

func NewDetector() *Detector {
	return &Detector{streak: map[string]int{}, armed: map[string]bool{}, series: map[string][]float64{},
		BaselineGap: 15e9, Window: 120e9, MinBaseline: 5}
}

// counters: per-interval counts whose normal value is zero; compared as is.
var detCounters = map[string]bool{iOOM: true, iCgOOM: true, iListenOvf: true, iKmsgErr: true}

// Observe feeds the newest periodic keyframe and returns the rules that fired.
func (d *Detector) Observe(k *Keyframe, rules []StateRule) []StateFire {
	if k == nil {
		return nil
	}
	vals := gauges(k, nil)
	var top tops
	if d.prev != nil && k.Ts() > d.prev.Ts() {
		for n, v := range rates(d.prev, k, nil) {
			vals[n] = v
		}
	}
	n, _ := kmsgCauseCount(k)
	vals[iKmsgErr] = n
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
	d.hist = append(d.hist, detPoint{now, vals})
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
