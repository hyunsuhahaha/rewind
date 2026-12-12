package event

import (
	"sort"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// MonoNow returns CLOCK_MONOTONIC in ns, the same clock as bpf_ktime_get_ns().
func MonoNow() uint64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint64(ts.Sec)*1e9 + uint64(ts.Nsec)
}

// ClockPair is one (monotonic, wall) observation taken back to back.
type ClockPair struct {
	MonoNs   uint64    `json:"mono_ns"`
	Wall     time.Time `json:"wall"`
	UncertNs int64     `json:"uncertainty_ns"` // time between the two reads
}

// ClockMap converts monotonic timestamps to wall clock using the most recent
// pair taken at or before the event. Wall jumps (NTP step) therefore only
// affect events after the jump; ordering inside a bundle always uses mono.
type ClockMap struct {
	mu    sync.Mutex
	pairs []ClockPair
	max   int
}

func NewClockMap(max int) *ClockMap { return &ClockMap{max: max} }

func Observe() ClockPair {
	m1 := MonoNow()
	w := time.Now()
	m2 := MonoNow()
	return ClockPair{MonoNs: m1 + (m2-m1)/2, Wall: w.Round(0), UncertNs: int64(m2 - m1)}
}

func (c *ClockMap) Add(p ClockPair) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pairs = append(c.pairs, p)
	if len(c.pairs) > c.max {
		c.pairs = append(c.pairs[:0], c.pairs[len(c.pairs)-c.max:]...)
	}
}

// Snapshot returns pairs whose mono time lies in [from, to] plus one before.
func (c *ClockMap) Snapshot(from, to uint64) []ClockPair {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []ClockPair
	for i, p := range c.pairs {
		if p.MonoNs >= from && p.MonoNs <= to || (i+1 < len(c.pairs) && c.pairs[i+1].MonoNs >= from && p.MonoNs < from) {
			out = append(out, p)
		}
	}
	return out
}

// Converter is an immutable converter built from a set of pairs.
type Converter struct{ pairs []ClockPair }

func NewConverter(pairs []ClockPair) *Converter {
	p := append([]ClockPair(nil), pairs...)
	sort.Slice(p, func(i, j int) bool { return p[i].MonoNs < p[j].MonoNs })
	return &Converter{pairs: p}
}

func (cv *Converter) Wall(mono uint64) time.Time {
	if len(cv.pairs) == 0 {
		return time.Time{}
	}
	i := sort.Search(len(cv.pairs), func(i int) bool { return cv.pairs[i].MonoNs > mono }) - 1
	if i < 0 {
		i = 0
	}
	p := cv.pairs[i]
	return p.Wall.Add(time.Duration(int64(mono) - int64(p.MonoNs)))
}

func (cv *Converter) WallString(mono uint64) string {
	t := cv.Wall(mono)
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
