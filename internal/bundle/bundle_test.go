package bundle

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"rewind/internal/event"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/trigger"
)

// synthRecord builds a sched event record (SYNTHETIC test data).
func synthRecord(ts uint64, pid uint32, delay uint64) []byte {
	b := make([]byte, event.RecordSize)
	binary.LittleEndian.PutUint64(b[0:], ts)
	binary.LittleEndian.PutUint32(b[24:], event.TypeSched)
	binary.LittleEndian.PutUint32(b[32:], pid)
	binary.LittleEndian.PutUint32(b[36:], pid)
	copy(b[40:], "synthetic")
	binary.LittleEndian.PutUint64(b[56:], delay)
	binary.LittleEndian.PutUint32(b[64:], 1)
	return b
}

func makeInput(t *testing.T, n int) (Input, *rolling.Buffer) {
	t.Helper()
	cfg := rolling.DefaultConfig(event.RecordSize)
	cfg.Retention = time.Hour
	buf := rolling.New(cfg)
	base := uint64(1e12)
	// deliberately append out of order to check that the writer sorts by ts
	for i := n - 1; i >= 0; i-- {
		buf.Append(synthRecord(base+uint64(i)*1e6, uint32(100+i%5), uint64(i)*1000), base+uint64(i)*1e6)
	}
	pre := buf.Freeze()
	freeze := base + uint64(n)*1e6
	for i := 0; i < n/2; i++ {
		ts := freeze + uint64(i+1)*1e6
		buf.Append(synthRecord(ts, 200, 5e6), ts)
	}
	post := buf.EndCapture()
	end := freeze + uint64(n/2+2)*1e6
	return Input{
		ID: trigger.NewID(), DataOrigin: OriginSynthetic, Trigger: trigger.Trigger{Type: "manual", TsMonoNs: freeze},
		Pre: pre, Post: post, FreezeMono: freeze, EndMono: end, EndReason: "test",
		Samples: []sampler.Sample{{TsMonoNs: freeze, IntervalSec: 1}},
		Clock:   []event.ClockPair{{MonoNs: base, Wall: time.Unix(1_800_000_000, 0)}},
	}, buf
}

func lim(t *testing.T) Limits {
	l := DefaultLimits(t.TempDir())
	l.MinFreeBytes, l.MinFreeRatio = 0, 0
	return l
}

func TestWriteVerifyRoundTrip(t *testing.T) {
	in, _ := makeInput(t, 1000)
	l := lim(t)
	dir, m, err := Write(l, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != StatusComplete || m.DataOrigin != OriginSynthetic {
		t.Fatalf("manifest %+v", m)
	}
	if m.Observation.Pre.Events != 1000 || m.Observation.Post.Events != 500 {
		t.Fatalf("event counts %+v", m.Observation)
	}
	v := Verify(dir)
	if !v.OK {
		t.Fatalf("verify failed: %+v", v.Checks)
	}
	// tamper -> verify must fail
	f := filepath.Join(dir, "metrics.json")
	b, _ := os.ReadFile(f)
	os.WriteFile(f, append(b, ' '), 0o640)
	if Verify(dir).OK {
		t.Fatal("verify passed on tampered bundle")
	}
	if _, err := os.Stat(filepath.Join(l.Dir, ".tmp-incident-"+in.ID)); !os.IsNotExist(err) {
		t.Fatal("temp dir left behind")
	}
}

func TestPerIncidentCapKeepsNewestPre(t *testing.T) {
	in, _ := makeInput(t, 2000)
	l := lim(t)
	l.MaxIncidentBytes = 4<<20 + 64*400 // leaves room for ~200 pre events
	dir, m, err := Write(l, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Loss.TruncatedPreEvents == 0 {
		t.Fatal("expected truncation")
	}
	var first uint64
	ReadEvents(filepath.Join(dir, "pre-events.jsonl.gz"), func(e event.JSON) bool { first = e.TsMonoNs; return false })
	// oldest events were dropped, so the first kept event is not the very first one
	if first == in.Pre.FirstTs {
		t.Fatal("truncation dropped the newest instead of the oldest pre events")
	}
	if !Verify(dir).OK {
		t.Fatal("truncated bundle must still verify")
	}
}

func TestLowDiskSkips(t *testing.T) {
	in, _ := makeInput(t, 10)
	l := lim(t)
	l.MinFreeBytes = 1 << 62
	if _, _, err := Write(l, in, nil); err == nil {
		t.Fatal("expected ErrLowDisk")
	}
	if ents, _ := os.ReadDir(l.Dir); len(ents) != 0 {
		t.Fatalf("low-disk path wrote files: %v", ents)
	}
}

func TestRetentionAndRecover(t *testing.T) {
	l := lim(t)
	l.MaxCount = 2
	for i := 0; i < 4; i++ {
		in, _ := makeInput(t, 50)
		if _, _, err := Write(l, in, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(List(l.Dir)); n != 2 {
		t.Fatalf("retention kept %d bundles, want 2", n)
	}
	// crash simulation: half-written temp dir
	os.MkdirAll(filepath.Join(l.Dir, ".tmp-incident-11111111-2222-4333-8444-555555555555"), 0o750)
	rec := RecoverPartial(l.Dir)
	if len(rec) != 1 {
		t.Fatalf("recovered %v", rec)
	}
	found := false
	for _, s := range List(l.Dir) {
		if s.Status == StatusIncomplete {
			found = true
		}
	}
	if !found {
		t.Fatal("recovered bundle not listed as incomplete")
	}
}

func TestValidID(t *testing.T) {
	for _, bad := range []string{"../etc", "", "x/../../y", "11111111-2222-4333-8444-55555555555/"} {
		if ValidID(bad) {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestLateEventsReassignedByTimestamp(t *testing.T) {
	cfg := rolling.DefaultConfig(event.RecordSize)
	cfg.Retention = time.Hour
	buf := rolling.New(cfg)
	base := uint64(1e12)
	for i := 0; i < 10; i++ {
		buf.Append(synthRecord(base+uint64(i)*1e6, 1, 1), base+uint64(i)*1e6)
	}
	freeze := base + 20e6
	pre := buf.Freeze()
	// stamped before the freeze but delivered after it (ring buffer delay)
	buf.Append(synthRecord(freeze-1e3, 2, 1), freeze+5e6)
	buf.Append(synthRecord(freeze+1e6, 3, 1), freeze+6e6)
	post := buf.EndCapture()
	in := Input{ID: trigger.NewID(), DataOrigin: OriginSynthetic, Trigger: trigger.Trigger{Type: "manual", TsMonoNs: freeze},
		Pre: pre, Post: post, FreezeMono: freeze, EndMono: freeze + 10e6, EndReason: "test",
		Clock: []event.ClockPair{{MonoNs: base, Wall: time.Unix(1_800_000_000, 0)}}}
	dir, m, err := Write(lim(t), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Observation.Pre.Events != 11 || m.Observation.Post.Events != 1 {
		t.Fatalf("pre=%d post=%d", m.Observation.Pre.Events, m.Observation.Post.Events)
	}
	if v := Verify(dir); !v.OK {
		t.Fatalf("verify: %+v", v.Checks)
	}
}
