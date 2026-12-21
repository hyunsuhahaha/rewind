// Package rolling implements the fixed-budget user-space history buffer.
//
// Design (chunk ownership transfer, not copying):
//
//   - A pool of fixed-size chunks (default 256 KiB) is the ONLY memory used
//     for event history. Chunks are allocated lazily up to the total budget
//     (pre + post) and never freed back to the Go heap; RSS is bounded.
//   - Normal operation appends raw records to the active chunk; sealed
//     chunks form the "ring". The ring is bounded both by bytes (pre budget)
//     and by age (retention). Oldest chunks are recycled first.
//   - Freeze() moves every ring chunk into a Snapshot in O(#chunks) pointer
//     moves. New events can never overwrite snapshot data because the
//     snapshot owns those chunks until Release().
//   - While capturing, records go to a separate post-incident chunk list
//     bounded by the post budget. A reserve of chunks is always kept free so
//     the ring can resume while the incident is being persisted.
//
// The trade-off versus copying the whole buffer at freeze time: no 32 MiB
// copy / allocation spike and no stall of the reader goroutine, at the cost
// of a smaller ring for the *next* incident until the persister releases the
// chunks (covered by the cooldown period).
package rolling

import (
	"sync"
	"time"
)

type Config struct {
	RecordSize      int
	ChunkBytes      int
	PreBudgetBytes  int
	PostBudgetBytes int
	Retention       time.Duration
	// ReserveChunks are kept free during capture so history can resume
	// while a snapshot is still owned by the persister.
	ReserveChunks int
}

func DefaultConfig(recordSize int) Config {
	return Config{
		RecordSize:      recordSize,
		ChunkBytes:      256 << 10,
		PreBudgetBytes:  32 << 20,
		PostBudgetBytes: 32 << 20,
		Retention:       120 * time.Second,
		ReserveChunks:   4,
	}
}

type Chunk struct {
	buf     []byte
	n       int
	FirstTs uint64
	LastTs  uint64
}

func (c *Chunk) Len() int { return c.n }

// Record returns the i-th raw record (a view; valid while the chunk is owned).
func (c *Chunk) Record(i, size int) []byte { return c.buf[i*size : (i+1)*size] }

func (c *Chunk) reset() { c.n, c.FirstTs, c.LastTs = 0, 0, 0 }

// Snapshot is a set of chunks owned by an incident.
type Snapshot struct {
	Chunks     []*Chunk
	Events     int
	FirstTs    uint64
	LastTs     uint64
	recordSize int
	// external: built from copied records (kernel history ring), not from
	// this package's chunk pool; Release does not return its chunks
	external bool
}

func (s *Snapshot) Bytes() int {
	n := 0
	for _, c := range s.Chunks {
		n += len(c.buf)
	}
	return n
}

// Each calls fn for every record in order. Records within the buffer are in
// arrival order; arrival order across CPUs is approximately but not strictly
// timestamp order (ring buffer submission order), so consumers sort by ts.
func (s *Snapshot) Each(fn func(rec []byte)) {
	for _, c := range s.Chunks {
		for i := 0; i < c.n; i++ {
			fn(c.Record(i, s.recordSize))
		}
	}
}

type Stats struct {
	RingBytes          int     `json:"ring_bytes"`
	RingEvents         int     `json:"ring_events"`
	OwnedBytes         int     `json:"owned_by_incident_bytes"`
	AllocatedBytes     int     `json:"allocated_bytes"`
	BudgetBytes        int     `json:"budget_bytes"`
	OldestTs           uint64  `json:"oldest_ts_mono_ns"`
	NewestTs           uint64  `json:"newest_ts_mono_ns"`
	Appended           uint64  `json:"appended_total"`
	EvictedEvents      uint64  `json:"evicted_events_total"`
	EvictedByAge       uint64  `json:"evicted_by_age_events_total"`
	EvictedByBudget    uint64  `json:"evicted_by_budget_events_total"`
	DroppedNoChunk     uint64  `json:"dropped_no_chunk_total"`
	PostDropped        uint64  `json:"post_budget_dropped_total"`
	// LateAfterEnd: records stamped at or before a capture's end that were
	// read only after EndCaptureAt (still in the BPF ring buffer), so they
	// went to history instead of the incident's post window
	LateAfterEnd       uint64  `json:"late_after_capture_end_total"`
	Capturing          bool    `json:"capturing"`
	PostEvents         int     `json:"post_events"`
	PostBytes          int     `json:"post_bytes"`
	RetainedSeconds    float64 `json:"retained_seconds"`
}

type Buffer struct {
	cfg        Config
	perChunk   int
	maxChunks  int // total pool size
	maxRing    int
	maxPost    int
	retention  uint64

	mu        sync.Mutex
	free      []*Chunk
	allocated int
	owned     int // chunks owned by snapshots
	ring      []*Chunk
	active    *Chunk

	capturing  bool
	post       []*Chunk
	postActive *Chunk
	postLimit  int
	postFullAt uint64

	// newest record timestamp appended so far (reader progress)
	newestTs uint64
	// set by EndCaptureAt: records with ts <= lateUntil arriving afterwards
	// missed the post window; late counts them for the last capture only
	lateUntil, late uint64

	appended, evAge, evBudget, dropNoChunk, postDropped, lateTotal uint64
}

func New(cfg Config) *Buffer {
	b := &Buffer{cfg: cfg}
	b.perChunk = cfg.ChunkBytes / cfg.RecordSize
	b.maxRing = max(1, cfg.PreBudgetBytes/cfg.ChunkBytes)
	b.maxPost = max(1, cfg.PostBudgetBytes/cfg.ChunkBytes)
	b.maxChunks = b.maxRing + b.maxPost
	b.retention = uint64(cfg.Retention)
	return b
}

func (b *Buffer) getChunk() *Chunk {
	if n := len(b.free); n > 0 {
		c := b.free[n-1]
		b.free = b.free[:n-1]
		return c
	}
	if b.allocated < b.maxChunks {
		b.allocated++
		return &Chunk{buf: make([]byte, b.perChunk*b.cfg.RecordSize)}
	}
	return nil
}

func (b *Buffer) availableChunks() int { return len(b.free) + (b.maxChunks - b.allocated) }

func (b *Buffer) evictOldest(byAge bool) {
	c := b.ring[0]
	b.ring = b.ring[1:]
	if byAge {
		b.evAge += uint64(c.n)
	} else {
		b.evBudget += uint64(c.n)
	}
	c.reset()
	b.free = append(b.free, c)
}

func (b *Buffer) trimAge(now uint64) {
	for len(b.ring) > 0 && now > b.retention && b.ring[0].LastTs < now-b.retention {
		b.evictOldest(true)
	}
}

// ringChunk returns a writable chunk for history, recycling as needed.
func (b *Buffer) ringChunk(now uint64) *Chunk {
	if b.active != nil && b.active.n < b.perChunk {
		return b.active
	}
	if b.active != nil {
		b.ring = append(b.ring, b.active)
		b.active = nil
	}
	b.trimAge(now)
	for len(b.ring) >= b.maxRing {
		b.evictOldest(false)
	}
	c := b.getChunk()
	if c == nil && len(b.ring) > 0 {
		b.evictOldest(false)
		c = b.getChunk()
	}
	b.active = c
	return c
}

func (b *Buffer) postChunk() *Chunk {
	if b.postActive != nil && b.postActive.n < b.perChunk {
		return b.postActive
	}
	if b.postActive != nil {
		b.post = append(b.post, b.postActive)
		b.postActive = nil
	}
	if len(b.post) >= b.postLimit {
		return nil
	}
	c := b.getChunk()
	b.postActive = c
	return c
}

func put(c *Chunk, rec []byte, size int, ts uint64) {
	copy(c.buf[c.n*size:], rec[:size])
	if c.n == 0 {
		c.FirstTs = ts
	}
	c.LastTs = ts
	c.n++
}

// Append copies one raw record. ts is the record's monotonic timestamp.
// It never blocks on I/O and never allocates after the pool is warm.
func (b *Buffer) Append(rec []byte, ts uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.appended++
	b.newestTs = max(b.newestTs, ts)
	if !b.capturing && ts <= b.lateUntil {
		b.late++
		b.lateTotal++
	}
	if b.capturing {
		if c := b.postChunk(); c != nil {
			put(c, rec, b.cfg.RecordSize, ts)
			return
		}
		// post budget exhausted: stop capturing, continue rolling history
		b.postDropped++
		b.capturing = false
		b.postFullAt = ts
	}
	c := b.ringChunk(ts)
	if c == nil {
		b.dropNoChunk++
		return
	}
	put(c, rec, b.cfg.RecordSize, ts)
}

// Trim applies age-based eviction without an append (low event rates).
func (b *Buffer) Trim(now uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trimAge(now)
}

// Freeze transfers ownership of all history to a snapshot and starts capture.
func (b *Buffer) Freeze() *Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active != nil && b.active.n > 0 {
		b.ring = append(b.ring, b.active)
	} else if b.active != nil {
		b.free = append(b.free, b.active)
	}
	b.active = nil
	s := &Snapshot{Chunks: b.ring, recordSize: b.cfg.RecordSize}
	b.ring = nil
	for _, c := range s.Chunks {
		s.Events += c.n
	}
	if len(s.Chunks) > 0 {
		s.FirstTs = s.Chunks[0].FirstTs
		s.LastTs = s.Chunks[len(s.Chunks)-1].LastTs
	}
	b.owned += len(s.Chunks)
	b.capturing = true
	b.lateUntil, b.late = 0, 0
	b.post = nil
	b.postActive = nil
	b.postFullAt = 0
	b.postLimit = min(b.maxPost, b.availableChunks()-b.cfg.ReserveChunks)
	if b.postLimit < 0 {
		b.postLimit = 0
	}
	return s
}

// PostFull reports whether capture ended early because the post budget was hit.
func (b *Buffer) PostFull() (bool, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.postFullAt != 0, b.postFullAt
}

// EndCapture stops capture and returns the post-incident snapshot.
func (b *Buffer) EndCapture() *Snapshot {
	s, _ := b.EndCaptureAt(nil)
	return s
}

// EndCaptureAt is EndCapture with late-arrival accounting: now is read under
// the buffer lock, so every record in the returned snapshot was appended
// before the returned end time. Records stamped at or before end that are
// appended afterwards (still in flight in the kernel ring buffer) go to
// history and are counted by LateSinceEnd.
func (b *Buffer) EndCaptureAt(now func() uint64) (*Snapshot, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var end uint64
	if now != nil {
		end = now()
	}
	b.lateUntil, b.late = end, 0
	if b.postActive != nil {
		if b.postActive.n > 0 {
			b.post = append(b.post, b.postActive)
		} else {
			b.free = append(b.free, b.postActive)
		}
	}
	b.postActive = nil
	s := &Snapshot{Chunks: b.post, recordSize: b.cfg.RecordSize}
	b.post = nil
	b.capturing = false
	for _, c := range s.Chunks {
		s.Events += c.n
	}
	if len(s.Chunks) > 0 {
		s.FirstTs = s.Chunks[0].FirstTs
		s.LastTs = s.Chunks[len(s.Chunks)-1].LastTs
	}
	b.owned += len(s.Chunks)
	return s, end
}

// LateSinceEnd returns how many records stamped at or before the last
// capture's end were appended after EndCaptureAt.
func (b *Buffer) LateSinceEnd() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.late
}

// NewestTs returns the newest record timestamp appended so far.
func (b *Buffer) NewestTs() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.newestTs
}

// Release returns a snapshot's chunks to the pool.
func (b *Buffer) Release(s *Snapshot) {
	if s == nil {
		return
	}
	if s.external {
		s.Chunks = nil
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range s.Chunks {
		c.reset()
		b.free = append(b.free, c)
	}
	b.owned -= len(s.Chunks)
	s.Chunks = nil
}

// Recent calls fn for history records with ts >= since (newest chunks only).
func (b *Buffer) Recent(since uint64, fn func(rec []byte)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	size := b.cfg.RecordSize
	visit := func(c *Chunk) {
		if c == nil || c.n == 0 || c.LastTs < since {
			return
		}
		for i := 0; i < c.n; i++ {
			r := c.Record(i, size)
			fn(r)
		}
	}
	for _, c := range b.ring {
		visit(c)
	}
	visit(b.active)
	if b.capturing {
		for _, c := range b.post {
			visit(c)
		}
		visit(b.postActive)
	}
}

func (b *Buffer) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := Stats{
		Appended: b.appended, EvictedByAge: b.evAge, EvictedByBudget: b.evBudget,
		EvictedEvents: b.evAge + b.evBudget, DroppedNoChunk: b.dropNoChunk, PostDropped: b.postDropped, LateAfterEnd: b.lateTotal,
		Capturing: b.capturing, AllocatedBytes: b.allocated * b.cfg.ChunkBytes,
		BudgetBytes: b.maxChunks * b.cfg.ChunkBytes, OwnedBytes: b.owned * b.cfg.ChunkBytes,
	}
	all := b.ring
	if b.active != nil && b.active.n > 0 {
		all = append(all[:len(all):len(all)], b.active)
	}
	for _, c := range all {
		s.RingBytes += len(c.buf)
		s.RingEvents += c.n
	}
	if len(all) > 0 {
		s.OldestTs = all[0].FirstTs
		s.NewestTs = all[len(all)-1].LastTs
		s.RetainedSeconds = float64(s.NewestTs-s.OldestTs) / 1e9
	}
	for _, c := range b.post {
		s.PostEvents += c.n
		s.PostBytes += len(c.buf)
	}
	if b.postActive != nil {
		s.PostEvents += b.postActive.n
		s.PostBytes += len(b.postActive.buf)
	}
	return s
}
