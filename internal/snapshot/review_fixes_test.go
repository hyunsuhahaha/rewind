package snapshot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"testing"

	"golang.org/x/sys/unix"
)

// The kernel drops at a listener when ack_backlog > max_ack_backlog
// (sk_acceptq_is_full): a queue exactly at the backlog is not full.
func TestListenQueueFullIsAboveTheBacklog(t *testing.T) {
	for _, c := range []struct {
		name string
		s    Socket
		full bool
	}{
		{"iter at backlog", Socket{Sk: 1, State: 10, SendQ: 128, RecvQ: 128}, false},
		{"iter over backlog", Socket{Sk: 1, State: 10, SendQ: 128, RecvQ: 129}, true},
		{"iter listen(fd, 0) with one queued", Socket{Sk: 1, State: 10, SendQ: 0, RecvQ: 1}, true},
		{"sock_diag over backlog", Socket{State: 10, SendQ: 8, RecvQ: 9}, true},
		{"procfs: no backlog known", Socket{State: 10, SendQ: 0, RecvQ: 5}, false},
	} {
		g := gauges(&Keyframe{Sockets: []Socket{c.s}}, nil)
		if got := g[iListenFul] == 1; got != c.full {
			t.Errorf("%s: full=%v, want %v", c.name, got, c.full)
		}
	}
}

func netKF(seq, ts, drops uint64) *Keyframe {
	k := kf(seq, ts, nil, nil)
	b, _ := json.Marshal(NetState{TCPExt: map[string]uint64{"ListenDrops": drops}})
	k.Components = map[string]json.RawMessage{"netstat": b}
	return k
}

func listenOvf(t *testing.T, kfs []*Keyframe, baseEnd uint64) Indicator {
	t.Helper()
	for _, i := range Compare(kfs, baseEnd, kfs[len(kfs)-1]) {
		if i.Component+"."+i.Name == iListenOvf {
			return i
		}
	}
	t.Fatal("no listen_overflows indicator")
	return Indicator{}
}

// A steady background of 2 drops per keyframe pair must not fire just
// because the fault window spans many pairs; a burst on top of it must.
func TestWindowCounterBaselineScalesWithTheWindow(t *testing.T) {
	var kfs []*Keyframe
	drops := uint64(0)
	for i := uint64(1); i <= 20; i++ { // 2 s apart, 2 drops each
		kfs = append(kfs, netKF(i, i*2e9, drops))
		drops += 2
	}
	baseEnd := uint64(10 * 2e9) // 10 pairs in the window
	steady := listenOvf(t, kfs, baseEnd)
	if steady.Value != 20 || steady.Baseline != 20 || steady.Fired {
		t.Fatalf("steady rate: %+v, want value 20 = baseline 20, not fired", steady)
	}
	burst := append([]*Keyframe(nil), kfs[:19]...)
	burst = append(burst, netKF(20, 40e9, drops+40))
	if b := listenOvf(t, burst, baseEnd); !b.Fired {
		t.Fatalf("burst over the background did not fire: %+v", b)
	}
}

func TestMemoryHighEventsArePerSecond(t *testing.T) {
	a := cgKF(1, 1e9, CgroupStat{Path: "/a", ID: 1, MemHighEvents: 100})
	b := cgKF(2, 5e9, CgroupStat{Path: "/a", ID: 1, MemHighEvents: 300})
	top := tops{}
	if r := rates(a, b, top); r[iCgMemHigh] != 50 {
		t.Fatalf("memory_high_events = %v, want 200 events / 4 s = 50", r[iCgMemHigh])
	}
	if c := top[iCgMemHigh]; len(c) != 1 || c[0].Value != 50 {
		t.Fatalf("attribution %+v, want /a at 50/s", c)
	}
}

// A pod socket read without kernel address (Sk 0) that changes state must
// not reappear as a second row in the agent's netns.
func TestPodSocketEventDoesNotDuplicateUntrackedRow(t *testing.T) {
	pod := netip.MustParseAddr("10.0.0.7")
	peer := netip.MustParseAddr("10.0.0.9")
	row := Socket{NetNS: 77, State: 1, Src: pod, SPort: 8080, Dst: peer, DPort: 40000, Full: true}
	base := kf(1, 100, nil, []Socket{row, {Sk: 5, State: 10, Src: lo, SPort: 22}})
	evs := []SockEvent{
		{Ts: 101, Sk: 0xdead, Src: pod, SPort: 8080, Dst: peer, DPort: 40000, Old: 1, New: 8},
		{Ts: 102, Sk: 0xdead, Src: pod, SPort: 8080, Dst: peer, DPort: 40000, Old: 8, New: 9},
	}
	got, info := SocketsAt([]*Keyframe{base}, evs, 103)
	if len(got) != 2 || info.Added != 0 {
		t.Fatalf("pod socket duplicated: %+v info %+v", got, info)
	}
	for _, s := range got {
		if s.SPort == 8080 && (s.NetNS != 77 || s.State != 9 || s.Source != "event_by_tuple") {
			t.Fatalf("pod row %+v, want netns 77, LAST_ACK, joined by tuple", s)
		}
	}
	evs = append(evs, SockEvent{Ts: 104, Sk: 0xdead, Old: 9, New: tcpClose})
	got, info = SocketsAt([]*Keyframe{base}, evs, 105)
	if len(got) != 1 || info.Removed != 1 {
		t.Fatalf("closed pod socket kept: %+v info %+v", got, info)
	}
}

// SO_REUSEPORT listeners read without kernel address share netns and tuple.
func TestReuseportListenersSurviveBundleRoundTrip(t *testing.T) {
	l := func(inode uint32, q uint32) Socket {
		return Socket{NetNS: 3, State: 10, Src: lo, SPort: 8080, SendQ: 128, RecvQ: q, Inode: inode, Full: true}
	}
	in := []*Keyframe{
		kf(1, 1000, nil, []Socket{l(11, 0), l(12, 0), l(13, 0)}),
		kf(2, 2000, nil, []Socket{l(11, 5), l(12, 0), l(13, 7)}),
		kf(3, 3000, nil, []Socket{l(11, 5), l(13, 7)}),
	}
	for _, delta := range []bool{true, false} {
		var buf bytes.Buffer
		if err := Encode(&buf, in, delta); err != nil {
			t.Fatal(err)
		}
		out, err := Decode(&buf)
		if err != nil {
			t.Fatal(err)
		}
		for i := range in {
			if !sameSockSet(out[i].Sockets, in[i].Sockets) {
				t.Fatalf("delta=%v keyframe %d: got %+v, want %+v", delta, i, out[i].Sockets, in[i].Sockets)
			}
		}
	}
}

// Two containers' main processes are both pid 1 in their own namespace.
func TestContainerPIDsStayDistinctProcesses(t *testing.T) {
	a := Process{PID: 1, HostPID: 500, StartNs: 7, Comm: "nginx"}
	b := Process{PID: 1, HostPID: 600, StartNs: 7, Comm: "redis"}
	in := []*Keyframe{kf(1, 1000, []Process{a, b}, nil), kf(2, 2000, []Process{b}, nil)}
	var buf bytes.Buffer
	if err := Encode(&buf, in, true); err != nil {
		t.Fatal(err)
	}
	out, err := Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(out[0].Processes) != 2 || len(out[1].Processes) != 1 || out[1].Processes[0].Comm != "redis" {
		t.Fatalf("decoded %+v / %+v", out[0].Processes, out[1].Processes)
	}
	// a bundle written before host_pid was part of the id: deletes match on (pid, start)
	legacy := `{"type":"full","seq":1,"processes":[{"pid":1,"host_pid":500,"start_ns":7,"comm":"nginx"}]}
{"type":"delta","seq":2,"proc_delete":[{"pid":1,"start_ns":7}]}
`
	out, err = Decode(bytes.NewBufferString(legacy))
	if err != nil || len(out) != 2 || len(out[1].Processes) != 0 {
		t.Fatalf("legacy delete not applied: %v %+v", err, out)
	}
}

func TestOnlySetnsEPERMDisablesSetnsEverywhere(t *testing.T) {
	if !setnsRefused(&setnsError{unix.EPERM}) {
		t.Fatal("setns EPERM must disable setns")
	}
	for _, err := range []error{
		fmt.Errorf("open /proc/42/ns/net: %w", unix.EACCES), // one process without ptrace access
		fmt.Errorf("open /proc/42/ns/net: %w", unix.EPERM),
		&setnsError{unix.EINVAL},
		errors.New("iterator read failed"),
	} {
		if setnsRefused(err) {
			t.Errorf("%v disabled setns for every namespace", err)
		}
	}
}

func TestProcfsStartTimeIsMonotonic(t *testing.T) {
	p := &Procfs{tickNs: 1e7, bootOff: 30e9} // 30 s suspended before
	if got := p.startNs(5000); got != 50e9-30e9 {
		t.Fatalf("startNs = %d, want boot 50 s - 30 s suspend", got)
	}
	if got := p.startNs(100); got != 0 {
		t.Fatalf("start before the offset = %d, want 0", got)
	}
	// clock read jitter keeps the offset (StartNs stable across keyframes);
	// a suspend (offset moved by a tick or more) replaces it
	if got := nextBootOffset(30e9, 30e9+2000, 1e7); got != 30e9 {
		t.Fatalf("jitter changed the offset: %d", got)
	}
	if got := nextBootOffset(30e9, 45e9, 1e7); got != 45e9 {
		t.Fatalf("suspend not picked up: %d", got)
	}
}

func TestStoreCountsTheMaterialisedNewestKeyframe(t *testing.T) {
	big := make([]Process, 50)
	for i := range big {
		big[i] = Process{PID: uint32(i + 1), StartNs: 1}
	}
	full := kf(0, 1000, big, nil).MemBytes()
	s := NewStore(0, full+full/2) // room for one full table, not two
	s.Add(kf(0, 1000, big, nil))
	s.Add(kf(0, 2000, big, nil))
	st := s.Stats(2000)
	if st.Bytes+st.CurrentBytes > s.MaxBytes {
		t.Fatalf("ring %d + current %d exceed max %d", st.Bytes, st.CurrentBytes, s.MaxBytes)
	}
	if st.Keyframes != 1 || st.Evicted != 1 || st.CurrentBytes != 0 {
		t.Fatalf("want the newest keyframe folded into the base and shared: %+v", st)
	}
	if w := s.Window(0, 1<<62); len(w) != 1 || w[0] != s.Latest() {
		t.Fatalf("window should share the newest keyframe, got %d keyframes", len(w))
	}
}
