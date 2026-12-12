package rolling

import (
	"encoding/binary"
	"testing"
	"time"
)

const rs = 104

func rec(ts uint64) []byte {
	b := make([]byte, rs)
	binary.LittleEndian.PutUint64(b, ts)
	return b
}

func small() Config {
	return Config{RecordSize: rs, ChunkBytes: rs * 10, PreBudgetBytes: rs * 10 * 4, PostBudgetBytes: rs * 10 * 4,
		Retention: time.Hour, ReserveChunks: 1}
}

func TestBudgetEvictionKeepsNewest(t *testing.T) {
	b := New(small())
	for i := 1; i <= 1000; i++ {
		b.Append(rec(uint64(i)), uint64(i))
	}
	s := b.Stats()
	if s.RingBytes > 4*10*rs+10*rs { // ring + active chunk
		t.Fatalf("ring exceeded budget: %d", s.RingBytes)
	}
	if s.NewestTs != 1000 {
		t.Fatalf("newest = %d", s.NewestTs)
	}
	if s.EvictedByBudget == 0 || s.EvictedEvents+uint64(s.RingEvents) != 1000 {
		t.Fatalf("accounting broken: %+v", s)
	}
	if s.AllocatedBytes > s.BudgetBytes {
		t.Fatalf("allocated %d > budget %d", s.AllocatedBytes, s.BudgetBytes)
	}
}

func TestAgeEviction(t *testing.T) {
	c := small()
	c.Retention = 100
	b := New(c)
	for i := 1; i <= 35; i++ {
		b.Append(rec(uint64(i)), uint64(i))
	}
	b.Trim(1000)
	if s := b.Stats(); s.EvictedByAge == 0 {
		t.Fatalf("expected age eviction: %+v", s)
	}
}

func TestFreezeOwnershipNotOverwritten(t *testing.T) {
	b := New(small())
	for i := 1; i <= 35; i++ {
		b.Append(rec(uint64(i)), uint64(i))
	}
	snap := b.Freeze()
	if snap.Events != 35 || snap.FirstTs != 1 || snap.LastTs != 35 {
		t.Fatalf("snapshot = %+v", snap)
	}
	// flood far beyond every budget
	for i := 100; i < 10000; i++ {
		b.Append(rec(uint64(i)), uint64(i))
	}
	var got []uint64
	snap.Each(func(r []byte) { got = append(got, binary.LittleEndian.Uint64(r)) })
	for i, v := range got {
		if v != uint64(i+1) {
			t.Fatalf("snapshot record %d overwritten: %d", i, v)
		}
	}
	full, at := b.PostFull()
	if !full || at == 0 {
		t.Fatalf("expected post budget to be hit")
	}
	post := b.EndCapture()
	if post.Events == 0 || post.FirstTs != 100 {
		t.Fatalf("post = %+v", post)
	}
	// ring resumed after post budget filled
	if s := b.Stats(); s.RingEvents == 0 {
		t.Fatalf("ring did not resume: %+v", s)
	}
	b.Release(snap)
	b.Release(post)
	if s := b.Stats(); s.OwnedBytes != 0 {
		t.Fatalf("owned not released: %+v", s)
	}
}

func TestReserveKeepsHistoryDuringPersist(t *testing.T) {
	b := New(small())
	for i := 1; i <= 100; i++ { // fill ring to budget
		b.Append(rec(uint64(i)), uint64(i))
	}
	snap := b.Freeze()
	for i := 200; i < 400; i++ { // fill post to its limit
		b.Append(rec(uint64(i)), uint64(i))
	}
	post := b.EndCapture()
	for i := 500; i < 600; i++ { // persister still owns snap+post
		b.Append(rec(uint64(i)), uint64(i))
	}
	s := b.Stats()
	if s.RingEvents == 0 {
		t.Fatalf("no history while persisting: %+v", s)
	}
	if s.AllocatedBytes > s.BudgetBytes {
		t.Fatalf("budget exceeded: %+v", s)
	}
	b.Release(snap)
	b.Release(post)
}

func TestNoAllocAfterWarmup(t *testing.T) {
	b := New(small())
	r := rec(1)
	for i := 0; i < 1000; i++ {
		b.Append(r, uint64(i))
	}
	n := testing.AllocsPerRun(1000, func() { b.Append(r, 5000) })
	if n > 0 {
		t.Fatalf("Append allocates %v per op after warmup", n)
	}
}

func BenchmarkAppend(bm *testing.B) {
	b := New(DefaultConfig(rs))
	r := rec(1)
	bm.ReportAllocs()
	for i := 0; i < bm.N; i++ {
		b.Append(r, uint64(i))
	}
}
