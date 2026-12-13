package bundle

import (
	"path/filepath"
	"testing"
	"time"

	"rewind/internal/event"
)

// The compressed-size cap is checked while encoding oldest first. It must
// still drop the OLDEST pre events, never the ones next to the trigger.
func TestByteCapKeepsNewestPre(t *testing.T) {
	base := uint64(1e12)
	n := 20000
	var recs []event.Record
	for i := 0; i < n; i++ {
		// varied delays so the stream does not compress to nothing
		recs = append(recs, event.Record(synthRecord(base+uint64(i)*1e6, uint32(100+i%97), uint64(i*7919%100003))))
	}
	cv := event.NewConverter([]event.ClockPair{{MonoNs: base, Wall: time.Unix(1_800_000_000, 0)}})
	path := filepath.Join(t.TempDir(), "pre-events.jsonl.gz")
	fe, win, trunc, err := writeEvents(path, recs, cv, n, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	if trunc == 0 || win.Events == 0 || win.Events+trunc != n {
		t.Fatalf("events %d truncated %d, want a split of %d", win.Events, trunc, n)
	}
	if fe.Bytes > 64<<10+(256<<10) {
		t.Fatalf("file %d bytes, far over the cap", fe.Bytes)
	}
	var first, last uint64
	ReadEvents(path, func(e event.JSON) bool {
		if first == 0 {
			first = e.TsMonoNs
		}
		last = e.TsMonoNs
		return true
	})
	if want := base + uint64(n-1)*1e6; last != want {
		t.Fatalf("newest pre event dropped: last kept %d, want %d", last, want)
	}
	if first == base {
		t.Fatal("oldest pre event kept although the cap truncated")
	}
}

// Post keeps its oldest events (closest to the trigger) under the byte cap.
func TestByteCapKeepsOldestPost(t *testing.T) {
	base := uint64(1e12)
	var recs []event.Record
	for i := 0; i < 20000; i++ {
		recs = append(recs, event.Record(synthRecord(base+uint64(i)*1e6, uint32(100+i%97), uint64(i*7919%100003))))
	}
	cv := event.NewConverter([]event.ClockPair{{MonoNs: base, Wall: time.Unix(1_800_000_000, 0)}})
	path := filepath.Join(t.TempDir(), "post-events.jsonl.gz")
	_, _, trunc, err := writeEvents(path, recs, cv, len(recs), 64<<10)
	if err != nil || trunc == 0 {
		t.Fatalf("err %v truncated %d", err, trunc)
	}
	var first uint64
	ReadEvents(path, func(e event.JSON) bool { first = e.TsMonoNs; return false })
	if first != base {
		t.Fatalf("post kept from %d, want the first event %d", first, base)
	}
}
