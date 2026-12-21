package rolling

import (
	"encoding/binary"
	"testing"
)

func TestSnapshotBuilderSortsAndIsExternal(t *testing.T) {
	const rs = 16
	b := NewSnapshotBuilder(rs, 3*rs) // 3 records per chunk
	for i, ts := range []uint64{50, 10, 40, 10, 30, 20, 60} {
		rec := make([]byte, rs)
		binary.LittleEndian.PutUint64(rec, ts)
		binary.LittleEndian.PutUint64(rec[8:], uint64(i))
		b.Add(rec)
	}
	s := b.Snapshot()
	if s.Events != 7 || len(s.Chunks) != 3 || s.FirstTs != 10 || s.LastTs != 60 {
		t.Fatalf("snapshot: events %d chunks %d first %d last %d", s.Events, len(s.Chunks), s.FirstTs, s.LastTs)
	}
	var got []uint64
	var order []uint64
	s.Each(func(rec []byte) {
		got = append(got, binary.LittleEndian.Uint64(rec))
		order = append(order, binary.LittleEndian.Uint64(rec[8:]))
	})
	want := []uint64{10, 10, 20, 30, 40, 50, 60}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
	if order[0] != 1 || order[1] != 3 {
		t.Fatalf("equal stamps must keep insertion order: %v", order)
	}
	// Release must not hand foreign chunks to a buffer's pool
	buf := New(DefaultConfig(rs))
	before := buf.Stats()
	buf.Release(s)
	if after := buf.Stats(); after.AllocatedBytes != before.AllocatedBytes {
		t.Fatalf("external snapshot changed the pool: %+v -> %+v", before, after)
	}
	if s.Chunks != nil {
		t.Fatal("Release must drop the chunks")
	}
}
