package snapshot

import (
	"encoding/json"
	"sync"
)

// Keyframe is the process and socket tables read at (about) one instant.
// Reading is not atomic: each section records the monotonic window it was
// read in, so consumers can see how stale/skewed a keyframe is.
type Keyframe struct {
	Seq       uint64    `json:"seq"`
	Reason    string    `json:"reason"` // periodic | trigger
	ProcStart uint64    `json:"proc_start_mono_ns"`
	ProcEnd   uint64    `json:"proc_end_mono_ns"`
	SockStart uint64    `json:"sock_start_mono_ns"`
	SockEnd   uint64    `json:"sock_end_mono_ns"`
	Method    string    `json:"method"`
	Processes []Process `json:"processes"`
	Sockets   []Socket  `json:"sockets"`
	// Error is set when a section failed; the other section may still be valid.
	Error string `json:"error,omitempty"`
	// ProcFailed/SockFailed: that section could not be read. Store.Add then
	// carries the previous keyframe's table (and its read window) forward, so
	// a transient failure does not look like every row being deleted.
	ProcFailed bool `json:"proc_failed,omitempty"`
	SockFailed bool `json:"sock_failed,omitempty"`
	// Components: node-state component name -> its JSON (see components.go).
	Components map[string]json.RawMessage `json:"components,omitempty"`
}

func componentBytes(m map[string]json.RawMessage) int {
	n := 0
	for k, v := range m {
		n += len(k) + len(v) + 32
	}
	return n
}

// Ts is the keyframe's nominal instant: the end of the later section.
func (k *Keyframe) Ts() uint64 {
	if k.SockEnd > k.ProcEnd {
		return k.SockEnd
	}
	return k.ProcEnd
}

// SkewNs is how long reading took (upper bound on intra-keyframe inconsistency).
func (k *Keyframe) SkewNs() uint64 {
	s := k.ProcStart
	if k.SockStart != 0 && (s == 0 || k.SockStart < s) {
		s = k.SockStart
	}
	return k.Ts() - s
}

// Approximate in-memory sizes of one row (Go structs incl. slice headers).
const (
	procRowBytes = 144
	sockRowBytes = 112
	idRowBytes   = 24
)

// MemBytes approximates the in-memory size of a fully materialised keyframe.
func (k *Keyframe) MemBytes() int {
	n := 256 + len(k.Processes)*procRowBytes + len(k.Sockets)*sockRowBytes + componentBytes(k.Components)
	for i := range k.Processes {
		n += len(k.Processes[i].Comm)
	}
	return n
}

func (k *Keyframe) meta() Keyframe {
	m := *k
	m.Processes, m.Sockets = nil, nil
	return m
}

// delta is a keyframe stored as row-level changes against its predecessor.
type delta struct {
	meta    Keyframe
	procUp  []Process
	procDel []ProcID
	sockUp  []Socket
	sockDel []SockID
}

func (d *delta) memBytes() int {
	n := 256 + len(d.procUp)*procRowBytes + len(d.sockUp)*sockRowBytes + (len(d.procDel)+len(d.sockDel))*idRowBytes +
		componentBytes(d.meta.Components)
	for i := range d.procUp {
		n += len(d.procUp[i].Comm)
	}
	return n
}

// apply materialises d on top of base, keeping row order stable.
func apply(base *Keyframe, d *delta) *Keyframe {
	k := d.meta
	procDel := make(map[ProcID]bool, len(d.procDel))
	for _, id := range d.procDel {
		procDel[id] = true
	}
	procUp := make(map[ProcID]int, len(d.procUp))
	for i := range d.procUp {
		procUp[d.procUp[i].ID()] = i
	}
	k.Processes = make([]Process, 0, len(base.Processes)+len(d.procUp))
	for _, p := range base.Processes {
		id := p.ID()
		if procDel[id] {
			continue
		}
		if i, ok := procUp[id]; ok {
			p = d.procUp[i]
			delete(procUp, id)
		}
		k.Processes = append(k.Processes, p)
	}
	for i := range d.procUp {
		if _, ok := procUp[d.procUp[i].ID()]; ok {
			k.Processes = append(k.Processes, d.procUp[i])
		}
	}
	sockDel := make(map[SockID]bool, len(d.sockDel))
	for _, id := range d.sockDel {
		sockDel[id] = true
	}
	sockUp := make(map[SockID]int, len(d.sockUp))
	for i := range d.sockUp {
		sockUp[d.sockUp[i].ID()] = i
	}
	k.Sockets = make([]Socket, 0, len(base.Sockets)+len(d.sockUp))
	for _, s := range base.Sockets {
		id := s.ID()
		if sockDel[id] {
			continue
		}
		if i, ok := sockUp[id]; ok {
			s = d.sockUp[i]
			delete(sockUp, id)
		}
		k.Sockets = append(k.Sockets, s)
	}
	for i := range d.sockUp {
		if _, ok := sockUp[d.sockUp[i].ID()]; ok {
			k.Sockets = append(k.Sockets, d.sockUp[i])
		}
	}
	return &k
}

// entry is either a full keyframe (only the oldest entry) or a delta.
type entry struct {
	ts    uint64
	full  *Keyframe
	d     *delta
	bytes int
}

// Store keeps recent keyframes, bounded by age and memory, like the event
// rolling buffer. Only the oldest keyframe is held in full; every later one
// is held as row-level changes against its predecessor (experiment I: on a
// mostly idle node the changes are a small fraction of the table). Evicting
// the oldest entry folds its successor into a new full base. Evictions are
// counted, never silent. MaxBytes bounds the ring plus the materialised
// newest keyframe (cur). Frozen exports pin compact entries outside that
// budget until persistence completes; they replay full tables one at a time.
type Store struct {
	mu       sync.Mutex
	ring     []entry
	cur      *Keyframe // newest keyframe, materialised (diff base, Latest)
	bytes    int
	curBytes int // cur's size when it is not also the ring's full entry
	MaxAgeNs uint64
	MaxBytes int
	// Delta=false stores every keyframe in full (comparison baseline).
	Delta   bool
	seq     uint64
	Evicted uint64
	// Failed: keyframes not stored because no section could be read and
	// there was no earlier keyframe to carry forward
	Failed uint64
}

func NewStore(maxAgeNs uint64, maxBytes int) *Store {
	return &Store{MaxAgeNs: maxAgeNs, MaxBytes: maxBytes, Delta: true}
}

func (s *Store) Add(k *Keyframe) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		if k.ProcFailed {
			k.Processes, k.ProcStart, k.ProcEnd = s.cur.Processes, s.cur.ProcStart, s.cur.ProcEnd
			k.Error += " (previous process table kept)"
		}
		if k.SockFailed {
			k.Sockets, k.SockStart, k.SockEnd = s.cur.Sockets, s.cur.SockStart, s.cur.SockEnd
			k.Error += " (previous socket table kept)"
		}
	}
	if k.Ts() == 0 {
		// nothing was read and there is nothing to carry: storing it would
		// put a zero timestamp in the ring, and the age check below would
		// then evict the whole history
		s.Failed++
		return
	}
	s.seq++
	k.Seq = s.seq
	e := entry{ts: k.Ts()}
	if len(s.ring) == 0 || !s.Delta {
		e.full, e.bytes = k, k.MemBytes()
	} else {
		d := &delta{meta: k.meta()}
		d.procUp, d.procDel, d.sockUp, d.sockDel = Diff(s.cur, k)
		e.d, e.bytes = d, d.memBytes()
	}
	s.ring = append(s.ring, e)
	s.bytes += e.bytes
	s.cur = k
	s.curBytes = 0
	if e.full != k {
		s.curBytes = k.MemBytes()
	}
	for len(s.ring) > 1 && (s.bytes+s.curBytes > s.MaxBytes || (s.MaxAgeNs > 0 && e.ts > s.ring[0].ts && e.ts-s.ring[0].ts > s.MaxAgeNs)) {
		s.evictOldest()
	}
}

func (s *Store) evictOldest() {
	old := s.ring[0]
	s.bytes -= old.bytes
	if len(s.ring) > 1 && s.ring[1].d != nil {
		var nb *Keyframe
		if len(s.ring) == 2 {
			// the successor is the newest keyframe: cur already is its
			// materialisation, so share it instead of holding two copies
			nb, s.curBytes = s.cur, 0
		} else {
			nb = apply(old.full, s.ring[1].d)
		}
		s.bytes -= s.ring[1].bytes
		s.ring[1].full, s.ring[1].d, s.ring[1].bytes = nb, nil, nb.MemBytes()
		s.bytes += s.ring[1].bytes
	}
	s.ring[0] = entry{}
	s.ring = s.ring[1:]
	s.Evicted++
}

// Window returns materialised keyframes with Ts in [from, to], plus the last
// keyframe before `from` (the base needed to reconstruct state at `from`).
// Every returned keyframe is a full copy (the newest one is shared with the
// store): while the caller holds them, memory grows by about one full table
// per keyframe in the window, beyond MaxBytes (docs/limitations.md).
func (s *Store) Window(from, to uint64) []*Keyframe {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Keyframe
	var prev, base *Keyframe
	for i, e := range s.ring {
		k := e.full
		if k == nil && i == len(s.ring)-1 {
			k = s.cur // already materialised
		} else if k == nil {
			k = apply(prev, e.d)
		}
		prev = k
		if e.ts < from {
			base = k
			continue
		}
		if e.ts > to {
			break
		}
		out = append(out, k)
	}
	if base != nil {
		out = append([]*Keyframe{base}, out...)
	}
	return out
}

func (s *Store) Latest() *Keyframe {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

type StoreStats struct {
	Keyframes int    `json:"keyframes"`
	Bytes     int    `json:"bytes"`
	MaxBytes  int    `json:"max_bytes"`
	Evicted   uint64 `json:"evicted"`
	OldestAge uint64 `json:"oldest_age_ns"`
	Delta     bool   `json:"delta"`
	// The newest keyframe is also kept materialised (diff base); not in
	// Bytes, but counted against MaxBytes together with it.
	CurrentBytes int `json:"current_bytes"`
}

func (s *Store) Stats(now uint64) StoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := StoreStats{Keyframes: len(s.ring), Bytes: s.bytes, MaxBytes: s.MaxBytes, Evicted: s.Evicted, Delta: s.Delta}
	st.CurrentBytes = s.curBytes
	if len(s.ring) > 0 && now > s.ring[0].ts {
		st.OldestAge = now - s.ring[0].ts
	}
	return st
}

// Collector is any keyframe source.
type Collector interface {
	Processes() ([]Process, Cost, error)
	Sockets() ([]Socket, Cost, error)
}

// Take reads one keyframe.
func Take(c Collector, method, reason string) *Keyframe {
	k := &Keyframe{Reason: reason, Method: method}
	ps, pc, err := c.Processes()
	k.Processes, k.ProcStart, k.ProcEnd = ps, pc.StartNs, pc.EndNs
	if err != nil {
		k.Error = "processes: " + err.Error()
		k.ProcFailed = true
	}
	ss, sc, err := c.Sockets()
	k.Sockets, k.SockStart, k.SockEnd = ss, sc.StartNs, sc.EndNs
	if err != nil {
		k.Error += " sockets: " + err.Error()
		k.SockFailed = true
	}
	return k
}

// procfsDiag is the fallback collector when BPF iterators are unavailable:
// procfs for processes, sock_diag for sockets (both cheaper than the other
// non-BPF options in experiment H).
type procfsDiag struct {
	p *Procfs
	d *Diag
}

func (f procfsDiag) Processes() ([]Process, Cost, error) { return f.p.Processes() }
func (f procfsDiag) Sockets() ([]Socket, Cost, error)    { return f.d.Sockets() }

// Fallback returns a procfs (processes) + sock_diag (sockets) collector.
func Fallback() Collector { return procfsDiag{NewProcfs(), NewDiag()} }
