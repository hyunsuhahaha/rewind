package rolling

import (
	"cmp"
	"encoding/binary"
	"slices"
)

// SnapshotBuilder makes a Snapshot from records copied out of another store
// (the kernel history ring). The records are kept in one flat buffer, sorted
// by timestamp (the first 8 bytes, little endian), and exposed as chunk
// views into it. The snapshot does not use any Buffer's chunk pool.
type SnapshotBuilder struct {
	recordSize int
	chunkBytes int
	flat       []byte
}

func NewSnapshotBuilder(recordSize, chunkBytes int) *SnapshotBuilder {
	return &SnapshotBuilder{recordSize: recordSize, chunkBytes: max(chunkBytes, recordSize)}
}

// Grow reserves room for n more records.
func (b *SnapshotBuilder) Grow(n int) { b.flat = slices.Grow(b.flat, n*b.recordSize) }

// Add copies one record.
func (b *SnapshotBuilder) Add(rec []byte) { b.flat = append(b.flat, rec[:b.recordSize]...) }

// Len is the number of records added.
func (b *SnapshotBuilder) Len() int { return len(b.flat) / b.recordSize }

// Snapshot sorts the records by timestamp and returns them as a snapshot.
// The builder must not be used afterwards.
func (b *SnapshotBuilder) Snapshot() *Snapshot {
	b.sortByTs()
	s := &Snapshot{recordSize: b.recordSize, external: true}
	per := b.chunkBytes / b.recordSize
	n := b.Len()
	for i := 0; i < n; i += per {
		j := min(n, i+per)
		c := &Chunk{buf: b.flat[i*b.recordSize : j*b.recordSize], n: j - i}
		c.FirstTs = binary.LittleEndian.Uint64(c.buf)
		c.LastTs = binary.LittleEndian.Uint64(c.buf[(c.n-1)*b.recordSize:])
		s.Chunks = append(s.Chunks, c)
	}
	s.Events = n
	if n > 0 {
		s.FirstTs = s.Chunks[0].FirstTs
		s.LastTs = s.Chunks[len(s.Chunks)-1].LastTs
	}
	b.flat = nil
	return s
}

// sortByTs orders the records by timestamp, stable (records of one CPU keep
// their ring order on equal stamps). Sorts an index, then gathers once: the
// records are 100+ bytes, swapping them in place would move far more data.
func (b *SnapshotBuilder) sortByTs() {
	n := b.Len()
	type key struct {
		ts uint64
		i  int32
	}
	idx := make([]key, n)
	sorted := true
	for i := range idx {
		idx[i] = key{binary.LittleEndian.Uint64(b.flat[i*b.recordSize:]), int32(i)}
		if i > 0 && idx[i].ts < idx[i-1].ts {
			sorted = false
		}
	}
	if sorted {
		return
	}
	slices.SortStableFunc(idx, func(x, y key) int { return cmp.Compare(x.ts, y.ts) })
	out := make([]byte, len(b.flat))
	for j, k := range idx {
		copy(out[j*b.recordSize:(j+1)*b.recordSize], b.flat[int(k.i)*b.recordSize:])
	}
	b.flat = out
}
