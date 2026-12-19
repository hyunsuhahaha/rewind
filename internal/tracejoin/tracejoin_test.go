package tracejoin

import (
	"encoding/binary"
	"testing"

	"rewind/internal/event"
)

const otlpBody = `{"resourceSpans":[{"resource":{"attributes":[
 {"key":"service.name","value":{"stringValue":"checkout"}},
 {"key":"host.name","value":{"stringValue":"node-a"}},
 {"key":"process.pid","value":{"intValue":"4242"}}]},
 "scopeSpans":[{"spans":[
  {"traceId":"0af7651916cd43dd8448eb211c80319c","spanId":"b7ad6b7169203331","name":"GET /pay",
   "startTimeUnixNano":"1000000000","endTimeUnixNano":"1300000000",
   "attributes":[{"key":"thread.id","value":{"intValue":17}}],"status":{"code":2}},
  {"traceId":"0af7651916cd43dd8448eb211c80319c","spanId":"00f067aa0ba902b7","parentSpanId":"b7ad6b7169203331","name":"db",
   "startTimeUnixNano":1100000000,"endTimeUnixNano":1200000000},
  {"traceId":"bad","spanId":"00f067aa0ba902b7","startTimeUnixNano":"1","endTimeUnixNano":"2"}
 ]}]}]}`

func TestParseOTLPJSON(t *testing.T) {
	spans, skipped, err := ParseOTLPJSON([]byte(otlpBody))
	if err != nil || skipped != 1 || len(spans) != 2 {
		t.Fatalf("spans=%d skipped=%d err=%v", len(spans), skipped, err)
	}
	a, b := spans[0], spans[1]
	if a.Service != "checkout" || a.Host != "node-a" || a.PID != 4242 || a.TID != 17 || !a.Error || a.DurationNs() != 3e8 {
		t.Fatalf("root span: %+v", a)
	}
	if b.Parent != a.SpanID || b.TID != 0 || b.Error || b.StartNs != 11e8 {
		t.Fatalf("child span (numeric times): %+v", b)
	}
	if _, _, err := ParseOTLPJSON([]byte(`{"resourceSpans":[]}`)); err != ErrNoSpans {
		t.Fatalf("empty request: %v", err)
	}
}

func TestStore(t *testing.T) {
	s := NewStore(3)
	s.Add([]Span{{TraceID: "t1", SpanID: "a", StartNs: 10, EndNs: 20}, {TraceID: "t2", SpanID: "b", StartNs: 30, EndNs: 90}})
	if w := s.Window(15, 25); len(w) != 1 || w[0].SpanID != "a" {
		t.Fatalf("window: %+v", w)
	}
	s.Add([]Span{{TraceID: "t1", SpanID: "c", StartNs: 40, EndNs: 41}, {TraceID: "t3", SpanID: "d", StartNs: 50, EndNs: 51}})
	st := s.Stats()
	if st.Held != 3 || st.Dropped != 1 || st.Received != 4 {
		t.Fatalf("stats: %+v", st)
	}
	if tr := s.Trace("t1"); len(tr) != 1 || tr[0].SpanID != "c" { // "a" was overwritten
		t.Fatalf("trace: %+v", tr)
	}
	if sl := s.Slowest(1); sl[0].SpanID != "b" {
		t.Fatalf("slowest: %+v", sl)
	}
	s.Clear()
	if s.Stats().Held != 0 {
		t.Fatal("clear")
	}
}

func rec(typ uint32, pid, tid uint32, tsNs, lenNs uint64) event.Record {
	b := make([]byte, event.RecordSize)
	le := binary.LittleEndian
	le.PutUint64(b[0:], tsNs)
	le.PutUint32(b[24:], typ)
	le.PutUint32(b[32:], pid)
	le.PutUint32(b[36:], tid)
	le.PutUint64(b[56:], lenNs)
	return event.Record(b)
}

func TestJoin(t *testing.T) {
	const ms = int64(1e6)
	// identity clock: mono ns == unix ns
	wall := func(m uint64) int64 { return int64(m) }
	spans := []Span{
		{SpanID: "thread", PID: 100, TID: 7, StartNs: 1000 * ms, EndNs: 1100 * ms}, // 100 ms
		{SpanID: "process", PID: 100, StartNs: 1000 * ms, EndNs: 1100 * ms},        // 100 ms
		{SpanID: "disk", PID: 200, TID: 9, StartNs: 2000 * ms, EndNs: 2050 * ms},   // 50 ms
		{SpanID: "nowait", PID: 300, StartNs: 3000 * ms, EndNs: 3100 * ms},         // 100 ms
		{SpanID: "elsewhere", PID: 100, Host: "node-b", StartNs: 1000 * ms, EndNs: 1100 * ms},
		{SpanID: "nopid", StartNs: 1000 * ms, EndNs: 1100 * ms},
	}
	recs := []event.Record{
		rec(event.TypeSched, 100, 7, uint64(1030*ms), uint64(40*ms)), // tid 7 waits 990..1030 -> 30 ms inside
		rec(event.TypeSched, 100, 8, uint64(1060*ms), uint64(20*ms)), // tid 8 waits 1040..1060 -> 20 ms
		rec(event.TypeBlock, 200, 9, uint64(2040*ms), uint64(30*ms)), // 2010..2040 -> 30 ms
		rec(event.TypeSched, 200, 9, uint64(2045*ms), uint64(5*ms)),  // 5 ms
		rec(event.TypeSched, 300, 5, uint64(3050*ms), uint64(1*ms)),  // 1 ms of 100: below MinExplained
		rec(event.TypeSched, 999, 1, uint64(1050*ms), uint64(50*ms)), // other process
		rec(event.TypeTCPRetx, 100, 7, uint64(1050*ms), 0),           // not a wait
	}
	j := Join(spans, "node-a", Records(recs), wall)
	got := map[string]Kernel{}
	for _, x := range j {
		got[x.SpanID] = x.Kernel
	}
	if k := got["thread"]; k.Precision != "thread" || k.CPUWaitNs != 30*ms || k.SchedEvents != 1 || k.Dominant != "cpu_wait" {
		t.Errorf("thread: %+v", k)
	}
	if k := got["process"]; k.Precision != "process" || k.CPUWaitNs != 50*ms || k.SchedEvents != 2 || k.Explained != 0.5 {
		t.Errorf("process: %+v", k)
	}
	if k := got["disk"]; k.BlockWaitNs != 30*ms || k.CPUWaitNs != 5*ms || k.Dominant != "block_io" || k.Explained != 0.7 {
		t.Errorf("disk: %+v", k)
	}
	if k := got["nowait"]; k.Dominant != "none" || k.CPUWaitNs != 1*ms {
		t.Errorf("nowait: %+v", k)
	}
	if k := got["elsewhere"]; k.Precision != "none" || k.CPUWaitNs != 0 {
		t.Errorf("other host: %+v", k)
	}
	if k := got["nopid"]; k.Precision != "none" {
		t.Errorf("no pid: %+v", k)
	}
	s := Summarize(j)
	if s.Spans != 6 || s.Joined != 4 || s.ByDominant["cpu_wait"] != 2 || s.ByDominant["block_io"] != 1 {
		t.Errorf("summary: %+v", s)
	}
}

// An app in its own pid namespace (a container, WSL) reports pid/tid as it
// sees them; the kernel events carry the init-namespace ids.
func TestResolvePIDs(t *testing.T) {
	procs := []Proc{
		{NSPID: 1, HostPID: 9001, Comm: "api", Threads: map[uint32]uint32{7: 9007}},
		{NSPID: 1, HostPID: 9100, Comm: "worker"},
		{NSPID: 452, HostPID: 6834, Comm: "tracedemo", Threads: map[uint32]uint32{460: 6842}},
	}
	spans := []Span{
		{PID: 452, TID: 460, StartNs: 100, EndNs: 200}, // mapped pid + tid
		{PID: 452, TID: 999, StartNs: 100, EndNs: 200}, // tid not in the table
		{PID: 1, Exe: "api", TID: 7},                   // shared pid, narrowed by executable name
		{PID: 1},                                       // shared pid, no executable name
		{PID: 77},                                      // unknown
	}
	ResolvePIDs(spans, procs)
	if spans[0].HostPID != 6834 || spans[0].HostTID != 6842 || spans[0].KernelTID() != 6842 {
		t.Fatalf("mapped: %+v", spans[0])
	}
	if spans[1].HostPID != 6834 || spans[1].KernelTID() != 0 {
		t.Fatalf("unmapped tid must not be used as a kernel tid: %+v", spans[1])
	}
	if spans[2].HostPID != 9001 || spans[2].HostTID != 9007 {
		t.Fatalf("exe narrowing: %+v", spans[2])
	}
	if spans[3].KernelPID() != 0 || spans[4].KernelPID() != 0 {
		t.Fatalf("ambiguous/unknown must not join: %+v %+v", spans[3], spans[4])
	}
	// join: kernel events of host tid 6842 count for span 0 (thread), span 1 falls back to process
	w := func(m uint64) int64 { return int64(m) }
	j := Join(spans[:2], "", Records([]event.Record{rec(event.TypeSched, 6834, 6842, 150, 20)}), w)
	if j[0].Kernel.Precision != "thread" || j[0].Kernel.CPUWaitNs != 20 || j[1].Kernel.Precision != "process" || j[1].Kernel.Note == "" {
		t.Fatalf("join after resolve: %+v", j)
	}
	ResolvePIDs(spans[:1], nil) // no process table: unchanged
}

// An fsync request mostly sleeps waiting for the journal commit that jbd2
// issues: its own block I/O is short, the io_sleep event carries the wait.
func TestJoinIOSleep(t *testing.T) {
	const ms = uint64(1e6)
	wall := func(m uint64) int64 { return int64(m) }
	sp := []Span{{TraceID: "a", SpanID: "b", PID: 10, TID: 11, StartNs: int64(100 * ms), EndNs: int64(150 * ms)}}
	recs := []event.Record{
		rec(event.TypeBlock, 10, 11, 120*ms, 4*ms),    // own write: 4 ms
		rec(event.TypeIOSleep, 10, 11, 145*ms, 40*ms), // slept 105..145
		rec(event.TypeIOSleep, 10, 12, 145*ms, 40*ms), // another thread: not this span
		rec(event.TypeSched, 10, 11, 147*ms, 2*ms),
	}
	k := Join(sp, "", Records(recs), wall)[0].Kernel
	if k.IOSleepNs != int64(40*ms) || k.IOSleeps != 1 || k.IOWaitNs() != int64(40*ms) || k.Dominant != "block_io" || k.Explained != 0.84 {
		t.Fatalf("%+v", k)
	}
}

func TestRingWaits(t *testing.T) {
	const ms = uint64(1e6)
	r := Ring{Waits: []RingWait{
		{EndMono: 95 * ms, LenNs: uint32(10 * ms), Kind: 1},  // 85..95: 5 ms inside [90,150]
		{EndMono: 120 * ms, LenNs: uint32(20 * ms), Kind: 3}, // 100..120 sleep
		{EndMono: 160 * ms, LenNs: uint32(5 * ms), Kind: 1},  // after the span
	}}
	var w Waits
	w.Add(r, 90*ms, 150*ms)
	if w.CPUWaitNs != int64(5*ms) || w.IOSleepNs != int64(20*ms) || w.RunQWaits != 1 || w.IOSleeps != 1 || w.Truncated || w.Threads != 1 {
		t.Fatalf("%+v", w)
	}
	r.Full = true // the oldest kept wait starts after the span: earlier ones were overwritten
	var w2 Waits
	w2.Add(r, 80*ms, 150*ms)
	if !w2.Truncated {
		t.Fatal("truncation not flagged")
	}
	// Join takes ring waits instead of sched/io_sleep events, keeps block events
	sp := []Span{{TraceID: "a", SpanID: "b", PID: 10, TID: 11, StartNs: int64(90 * ms), EndNs: int64(150 * ms), Waits: &w}}
	recs := []event.Record{rec(event.TypeSched, 10, 11, 140*ms, 30*ms), rec(event.TypeBlock, 10, 11, 130*ms, 25*ms)}
	k := Join(sp, "", Records(recs), func(m uint64) int64 { return int64(m) })[0].Kernel
	if k.CPUWaitNs != int64(5*ms) || k.IOSleepNs != int64(20*ms) || k.BlockWaitNs != int64(25*ms) || k.IOWaitNs() != int64(25*ms) || k.Dominant != "block_io" {
		t.Fatalf("%+v", k)
	}
}

func TestRingGapsAndSearch(t *testing.T) {
	const ms = uint64(1e6)
	r := Ring{Waits: []RingWait{
		{EndMono: 10 * ms, LenNs: uint32(2 * ms), Kind: 1},
		{EndMono: 50 * ms, LenNs: uint32(30 * ms), Kind: 2}, // 20..50
		{EndMono: 60 * ms, LenNs: uint32(1 * ms), Kind: 1},
		{EndMono: 200 * ms, LenNs: uint32(1 * ms), Kind: 1},
	}, MaxLen: uint32(30 * ms), Gaps: []Gap{{From: 100 * ms, To: 120 * ms}}}
	var w Waits
	w.Add(r, 30*ms, 70*ms)
	if w.IOSleepNs != int64(20*ms) || w.CPUWaitNs != int64(1*ms) || w.Truncated {
		t.Fatalf("%+v", w)
	}
	var g Waits
	g.Add(r, 90*ms, 110*ms)
	if !g.Truncated || g.CPUWaitNs != 0 {
		t.Fatalf("gap: %+v", g)
	}
}
