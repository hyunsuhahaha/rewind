package snapshot

import (
	"bytes"
	"net/netip"
	"reflect"
	"testing"
)

var lo = netip.MustParseAddr("127.0.0.1")

func kf(seq, ts uint64, ps []Process, ss []Socket) *Keyframe {
	return &Keyframe{Seq: seq, Reason: "periodic", Method: "test", ProcStart: ts - 10, ProcEnd: ts - 5, SockStart: ts - 4, SockEnd: ts, Processes: ps, Sockets: ss}
}

func TestDeltaRoundTrip(t *testing.T) {
	p1 := Process{PID: 1, StartNs: 10, Comm: "init", State: "S", CPUNs: 100}
	p2 := Process{PID: 2, StartNs: 20, Comm: "web", State: "R", CPUNs: 500}
	p2b := p2
	p2b.CPUNs = 900
	p3 := Process{PID: 3, StartNs: 30, Comm: "new", State: "R"}
	p2reuse := Process{PID: 2, StartNs: 99, Comm: "reused", State: "S"} // pid reuse: new identity
	s1 := Socket{Sk: 0xa, State: 1, Src: lo, SPort: 80, Dst: lo, DPort: 5000, Full: true}
	s2 := Socket{Sk: 0xb, State: 10, Src: lo, SPort: 80, Full: true}
	s1b := s1
	s1b.State = 8
	in := []*Keyframe{
		kf(1, 1000, []Process{p1, p2}, []Socket{s1, s2}),
		kf(2, 2000, []Process{p1, p2b, p3}, []Socket{s1b, s2}),
		kf(3, 3000, []Process{p1, p3}, []Socket{s2}),
		kf(4, 4000, []Process{p1, p3, p2reuse}, []Socket{s2, s1}),
	}
	for _, delta := range []bool{false, true} {
		var buf bytes.Buffer
		if err := Encode(&buf, in, delta); err != nil {
			t.Fatal(err)
		}
		out, err := Decode(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != len(in) {
			t.Fatalf("delta=%v: %d keyframes, want %d", delta, len(out), len(in))
		}
		for i := range in {
			if !sameSet(in[i].Processes, out[i].Processes) || !sameSockSet(in[i].Sockets, out[i].Sockets) {
				t.Fatalf("delta=%v keyframe %d differs:\n in  %+v\n out %+v", delta, i, in[i], out[i])
			}
		}
	}
}

func sameSet(a, b []Process) bool {
	m := map[ProcID]Process{}
	for _, p := range a {
		m[p.ID()] = p
	}
	if len(a) != len(b) {
		return false
	}
	for _, p := range b {
		if !reflect.DeepEqual(m[p.ID()], p) {
			return false
		}
	}
	return true
}

func sameSockSet(a, b []Socket) bool {
	m := map[SockID]Socket{}
	for _, s := range a {
		m[s.ID()] = s
	}
	if len(a) != len(b) {
		return false
	}
	for _, s := range b {
		if m[s.ID()] != s {
			return false
		}
	}
	return true
}

func TestDeltaIsSmallerWhenIdle(t *testing.T) {
	var ps []Process
	for i := 0; i < 500; i++ {
		ps = append(ps, Process{PID: uint32(i + 1), StartNs: uint64(i), Comm: "sleep", State: "S"})
	}
	in := []*Keyframe{kf(1, 1000, ps, nil), kf(2, 2000, ps, nil), kf(3, 3000, ps, nil)}
	var full, delta bytes.Buffer
	Encode(&full, in, false)
	Encode(&delta, in, true)
	if delta.Len()*2 > full.Len() {
		t.Fatalf("delta %d bytes, full %d bytes: expected delta < half", delta.Len(), full.Len())
	}
}

func TestSocketsAtAppliesEvents(t *testing.T) {
	listen := Socket{Sk: 1, State: 10, Src: lo, SPort: 80, Full: true}
	est := Socket{Sk: 2, State: 1, Src: lo, SPort: 80, Dst: lo, DPort: 40000, Full: true, SendQ: 7}
	k := kf(1, 1000, nil, []Socket{listen, est})
	evs := []SockEvent{
		{Ts: 990, Sk: 9, New: 1, Src: lo, SPort: 1, Dst: lo, DPort: 2},  // before the keyframe started: ignored
		{Ts: 1100, Sk: 3, New: 3, Src: lo, SPort: 80},                     // passive child: SYN_RECV, ports not yet set
		{Ts: 1110, Sk: 3, New: 1, Src: lo, SPort: 80, Dst: lo, DPort: 40001}, // -> ESTABLISHED with tuple
		{Ts: 1200, Sk: 2, New: 8, Src: lo, SPort: 80, Dst: lo, DPort: 40000}, // -> CLOSE_WAIT
		{Ts: 1300, Sk: 2, New: 7},                                          // -> CLOSE: gone
		{Ts: 5000, Sk: 4, New: 2},                                          // after t: ignored
	}
	got, info := SocketsAt([]*Keyframe{k}, evs, 1250)
	if len(got) != 3 {
		t.Fatalf("at 1250: %d sockets, want 3: %+v", len(got), got)
	}
	by := map[uint64]Socket{}
	for _, s := range got {
		by[s.Sk] = s
	}
	if by[2].State != 8 || by[2].Source != "event" || by[2].SendQ != 7 {
		t.Fatalf("sk2 = %+v, want CLOSE_WAIT from event keeping keyframe queue", by[2])
	}
	if by[3].State != 1 || by[3].DPort != 40001 || by[3].Source != "event" {
		t.Fatalf("sk3 = %+v, want ESTABLISHED added by events with full tuple", by[3])
	}
	if info.EventsApplied != 3 || info.Added != 1 || info.Changed != 2 || info.BaseSeq != 1 {
		t.Fatalf("info = %+v", info)
	}
	got, _ = SocketsAt([]*Keyframe{k}, evs, 1400)
	if len(got) != 2 {
		t.Fatalf("at 1400: %d sockets, want 2 (sk2 closed)", len(got))
	}
}

func TestStoreBounds(t *testing.T) {
	s := NewStore(3000, 1<<30)
	for i := uint64(1); i <= 6; i++ {
		s.Add(kf(0, i*1000, nil, nil))
	}
	st := s.Stats(6000)
	if st.Keyframes != 4 || st.Evicted != 2 {
		t.Fatalf("age bound: %+v", st)
	}
	w := s.Window(4500, 6000) // base (ts 4000) + 5000 + 6000
	if len(w) != 3 || w[0].Ts() != 4000 {
		t.Fatalf("window: %d keyframes, first %d", len(w), w[0].Ts())
	}
	s2 := NewStore(0, 1000)
	big := make([]Process, 20)
	s2.Add(kf(0, 1000, big, nil))
	s2.Add(kf(0, 2000, big, nil))
	if st := s2.Stats(2000); st.Keyframes != 1 || st.Evicted != 1 {
		t.Fatalf("byte bound: %+v", st)
	}
}

func TestTaskStateLetter(t *testing.T) {
	cases := map[[2]uint32]string{{0, 0}: "R", {1, 0}: "S", {2, 0}: "D", {0x402, 0}: "I", {0, 0x20}: "Z", {4, 0}: "T"}
	for in, want := range cases {
		if got := taskStateLetter(in[0], in[1]); got != want {
			t.Errorf("state %#x/%#x = %s, want %s", in[0], in[1], got, want)
		}
	}
}

func TestDeltaStoreMaterialisesExactly(t *testing.T) {
	var in []*Keyframe
	procs := []Process{{PID: 1, StartNs: 1, Comm: "a"}, {PID: 2, StartNs: 2, Comm: "b"}}
	socks := []Socket{{Sk: 10, State: 10, Src: lo, SPort: 80}}
	for i := 0; i < 40; i++ {
		ps := append([]Process(nil), procs...)
		ps[1].CPUNs = uint64(i * 100) // busy process changes every keyframe
		if i%5 == 0 {
			ps = append(ps, Process{PID: uint32(100 + i), StartNs: uint64(i), Comm: "short"})
		}
		ss := append([]Socket(nil), socks...)
		if i%3 == 0 {
			ss = append(ss, Socket{Sk: uint64(1000 + i), State: 1, Src: lo, SPort: 80, Dst: lo, DPort: uint16(40000 + i)})
		}
		in = append(in, kf(0, uint64(1000*(i+1)), ps, ss))
	}
	for _, maxBytes := range []int{1 << 30, 3000} {
		s := NewStore(0, maxBytes)
		for _, k := range in {
			c := *k
			s.Add(&c)
		}
		got := s.Window(0, 1<<62)
		off := len(in) - len(got)
		if maxBytes == 1<<30 && off != 0 {
			t.Fatalf("unbounded store dropped %d keyframes", off)
		}
		for i, k := range got {
			want := in[off+i]
			if k.Ts() != want.Ts() || !sameSet(k.Processes, want.Processes) || !sameSockSet(k.Sockets, want.Sockets) {
				t.Fatalf("max=%d keyframe %d differs after delta storage", maxBytes, off+i)
			}
		}
		if st := s.Stats(0); maxBytes == 3000 && (st.Evicted == 0 || st.Bytes > 3000+in[0].MemBytes()) {
			t.Fatalf("byte bound not enforced: %+v", st)
		}
	}
}
