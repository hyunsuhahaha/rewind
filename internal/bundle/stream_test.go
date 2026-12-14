package bundle

import (
	"os"
	"path/filepath"
	"testing"

	"rewind/internal/snapshot"
)

func TestFrozenExportKeepsEvidenceAndSummaryIdentical(t *testing.T) {
	in, _ := makeInput(t, 100)
	store := snapshot.NewStore(0, 1<<20)
	for i := uint64(0); i < 20; i++ {
		ts := uint64(1e12) - 20e9 + i*2e9
		store.Add(&snapshot.Keyframe{Reason: "periodic", Method: "synthetic", ProcStart: ts - 2, ProcEnd: ts - 1, SockStart: ts - 1, SockEnd: ts,
			Processes: []snapshot.Process{{PID: 1, HostPID: 11, StartNs: 1, CPUNs: i * 1e8, Comm: "worker"}},
			Sockets:   []snapshot.Socket{{Sk: 1, State: 1, RecvQ: uint32(i)}}})
	}
	in.Keyframes = store.Window(0, 2e12)
	in.KeyframeDelta = true
	frozen := store.FreezeWindow(0, 2e12)
	baseline, _, err := Write(lim(t), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	in.FrozenKeyframes = frozen
	in.Keyframes = nil
	stream, _, err := Write(lim(t), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"state-keyframes.jsonl.gz", "state-summary.json", "pre-events.jsonl.gz", "post-events.jsonl.gz"} {
		a, err := os.ReadFile(filepath.Join(baseline, name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(stream, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(a) != string(b) {
			t.Fatalf("streaming changed %s", name)
		}
	}
	if !Verify(stream).OK {
		t.Fatal("streamed bundle failed verification")
	}
}
