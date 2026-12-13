package snapshot

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
)

func TestNetNamespacesNamesThePodNotItsPauseProcess(t *testing.T) {
	procs := []Process{
		{HostPID: 1, PID: 1, Comm: "systemd", NetNS: 100},
		{HostPID: 500, PID: 1, Comm: "pause", NetNS: 200},
		{HostPID: 510, PID: 7, Comm: "nginx", NetNS: 200},
		{HostPID: 520, PID: 8, Comm: "worker", NetNS: 200},
		{HostPID: 600, Comm: "exiting", NetNS: 0},
	}
	refs := NetNamespaces(procs)
	if len(refs) != 2 {
		t.Fatalf("refs = %+v, want 2 namespaces", refs)
	}
	pod := refs[1]
	if pod.Inode != 200 || pod.PID != 500 || pod.NsPID != 1 || pod.Comm != "nginx" {
		t.Fatalf("pod ref = %+v, want entered via pause (500/1), named nginx", pod)
	}
}

func TestSocketsOfTwoPodsWithTheSameTupleStayDistinct(t *testing.T) {
	lo := netip.MustParseAddr("127.0.0.1")
	a := Socket{Src: lo, SPort: 8080, Dst: lo, DPort: 40000, NetNS: 1}
	b := a
	b.NetNS = 2
	if a.ID() == b.ID() {
		t.Fatalf("same tuple in two netns share an id: %+v", a.ID())
	}
}

func TestPodNetstatCountersAddUpAndAPodThatLeavesDoesNotGoNegative(t *testing.T) {
	ns := func(lo, retr uint64, pods ...NSCounters) NetState {
		return NetState{TCP: map[string]uint64{"RetransSegs": retr}, TCPExt: map[string]uint64{"ListenOverflows": lo}, NS: pods}
	}
	pod := func(inode uint32, lo, retr uint64) NSCounters {
		return NSCounters{Inode: inode, Owner: "app", PID: 9, TCP: map[string]uint64{"RetransSegs": retr}, TCPExt: map[string]uint64{"ListenOverflows": lo}}
	}
	kf := func(seq uint64, s NetState) *Keyframe {
		b, _ := json.Marshal(s)
		return &Keyframe{Seq: seq, ProcEnd: seq * 2e9, Components: map[string]json.RawMessage{"netstat": b}}
	}
	// pod 7 overflows 50 times; pod 8 had a large counter and disappears
	a := kf(1, ns(10, 100, pod(7, 0, 0), pod(8, 900, 900)))
	b := kf(2, ns(10, 100, pod(7, 50, 20)))
	top := tops{}
	r := rates(a, b, top)
	if r[iListenOvf] != 50 || r[iRetrans] != 10 {
		t.Fatalf("listen overflows %v (want 50), retrans/s %v (want 10)", r[iListenOvf], r[iRetrans])
	}
	if c := top[iListenOvf]; len(c) == 0 || !strings.Contains(c[0].Name, "netns of app") {
		t.Fatalf("overflow attribution %+v, want the pod's netns", c)
	}
}
