package snapshot

import "testing"

func TestReconstructionPreservesUnidentifiedSockets(t *testing.T) {
	base := kf(1, 100, nil, []Socket{
		{NetNS: 1, SPort: 9091, DPort: 10, State: 8},
		{NetNS: 1, SPort: 9091, DPort: 11, State: 8},
		{NetNS: 2, SPort: 9091, DPort: 10, State: 8},
		{Sk: 42, State: 1},
	})
	got, info := SocketsAt([]*Keyframe{base}, nil, 100)
	if len(got) != 4 || info.UntrackedSockets != 3 {
		t.Fatalf("lost base rows: sockets=%+v info=%+v", got, info)
	}
	got, info = SocketsAt([]*Keyframe{base}, []SockEvent{
		{Ts: 101, Sk: 0, New: tcpClose}, // cannot erase unidentified rows
		{Ts: 102, Sk: 42, New: tcpClose},
		// the tuple matches untracked rows in two netns: which one is unknown,
		// and adding it as a new row would duplicate a pod socket
		{Ts: 103, Sk: 43, New: 8, SPort: 9091, DPort: 10},
	}, 110)
	if len(got) != 3 || info.Removed != 1 || info.Added != 0 || info.EventsAmbiguous != 1 {
		t.Fatalf("incorrect identity join: sockets=%+v info=%+v", got, info)
	}
	for _, row := range got {
		if row.Sk == 0 && row.Source != "keyframe_untracked" {
			t.Fatalf("unknown identity advertised as reconstructed: %+v", row)
		}
	}
}
