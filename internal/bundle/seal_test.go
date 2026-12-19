package bundle

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"rewind/internal/event"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
	"rewind/internal/tracejoin"
	"rewind/internal/trigger"
)

// tcpRecord builds a tcp_state event (SYNTHETIC test data).
func tcpRecord(ts, sk uint64, oldSt, newSt uint8) []byte {
	b := make([]byte, event.RecordSize)
	binary.LittleEndian.PutUint64(b[0:], ts)
	binary.LittleEndian.PutUint32(b[24:], event.TypeTCPState)
	binary.LittleEndian.PutUint32(b[32:], 300)
	binary.LittleEndian.PutUint64(b[56:], sk)
	copy(b[64:], []byte{10, 0, 0, 1})
	copy(b[80:], []byte{10, 0, 0, 2})
	binary.LittleEndian.PutUint16(b[96:], 8080)
	binary.LittleEndian.PutUint16(b[98:], 40000)
	b[100], b[101], b[102] = 2, oldSt, newSt
	return b
}

// field order differs from alphabetical order on purpose: a sealed policy
// must come back byte-identical, not re-sorted as a map
type testPolicy struct {
	Zeta  int               `json:"zeta"`
	Alpha string            `json:"alpha"`
	Mid   map[string]uint64 `json:"mid"`
}

func sealInput(t *testing.T) Input {
	t.Helper()
	cfg := rolling.DefaultConfig(event.RecordSize)
	cfg.Retention = time.Hour
	buf := rolling.New(cfg)
	base := uint64(1e12)
	n := 3000
	for i := n - 1; i >= 0; i-- { // out of order on purpose
		ts := base + uint64(i)*1e6
		if i%50 == 0 {
			buf.Append(tcpRecord(ts, uint64(1+i%3), 1, 8), ts)
			continue
		}
		buf.Append(synthRecord(ts, uint32(100+i%5), uint64(i)*1000), ts)
	}
	pre := buf.Freeze()
	freeze := base + uint64(n)*1e6
	for i := 0; i < n/2; i++ {
		ts := freeze + uint64(i+1)*1e6
		buf.Append(synthRecord(ts, 200, 5e6), ts)
	}
	post := buf.EndCapture()
	in := Input{
		ID: trigger.NewID(), DataOrigin: OriginSynthetic, Trigger: trigger.Trigger{Type: "manual", TsMonoNs: freeze},
		Pre: pre, Post: post, FreezeMono: freeze, EndMono: freeze + uint64(n/2+2)*1e6, EndReason: "test",
		Samples: []sampler.Sample{{TsMonoNs: freeze, IntervalSec: 1}},
		Clock:   []event.ClockPair{{MonoNs: base, Wall: time.Unix(1_800_000_000, 123456789)}},
	}
	store := snapshot.NewStore(0, 8<<20)
	a := netip.MustParseAddr("10.0.0.1")
	for i := uint64(0); i < 30; i++ {
		ts := base - 20e9 + i*2e9
		k := &snapshot.Keyframe{Reason: "periodic", Method: "synthetic", ProcStart: ts - 2, ProcEnd: ts - 1, SockStart: ts - 1, SockEnd: ts,
			Processes:  []snapshot.Process{{PID: 1, HostPID: 11, StartNs: 1, CPUNs: i * 1e8, Comm: "worker"}, {PID: 2, StartNs: 5, Comm: "idle"}},
			Sockets:    []snapshot.Socket{{Sk: 1, State: 1, Src: a, SPort: 80, Dst: a, DPort: 40000 + uint16(i%3), RecvQ: uint32(i)}},
			Components: map[string]json.RawMessage{"cgroup": json.RawMessage(fmt.Sprintf(`{"throttled":%d}`, i%10))}}
		if i%7 == 3 {
			k.Sockets = []snapshot.Socket{} // empty but not nil
		}
		if i%11 == 5 {
			k.Processes = append(k.Processes, snapshot.Process{PID: uint32(100 + i), StartNs: i, Comm: "short-lived"})
		}
		store.Add(k)
	}
	in.FrozenKeyframes = store.FreezeWindow(base-10e9, 2e12)
	in.KeyframeDelta = true
	// spans (trace_ingest): pid 100 is a sched-event pid above; wall of mono base is the clock pair
	w0 := time.Unix(1_800_000_000, 123456789).UnixNano()
	in.Spans = []tracejoin.Span{
		{TraceID: "0af7651916cd43dd8448eb211c80319c", SpanID: "b7ad6b7169203331", Name: "GET /pay", PID: 100, StartNs: w0 + 100e6, EndNs: w0 + 400e6},
		{TraceID: "0af7651916cd43dd8448eb211c80319c", SpanID: "00f067aa0ba902b7", Name: "other host", PID: 100, Host: "elsewhere", StartNs: w0, EndNs: w0 + 1e9},
	}
	in.Host = "node-a"
	in.Policy = testPolicy{Zeta: 3, Alpha: "a", Mid: map[string]uint64{"b": 2, "a": 1}}
	in.CaptureStats = map[string]any{"z": 1, "a": []int{1, 2}}
	in.Loss = Loss{KernelLost: map[string]uint64{"sched": 0}, KernelFiltered: map[string]uint64{}, Notes: []string{"n"}}
	in.Related = []trigger.Trigger{{Type: "disk_queue", TsMonoNs: freeze + 1}}
	return in
}

func filesOf(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = b
	}
	return out
}

func normManifest(t *testing.T, b []byte) Manifest {
	t.Helper()
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m.CreatedAt, m.Seal = time.Time{}, nil
	return m
}

func TestSealMaterializeIdenticalToWrite(t *testing.T) {
	for _, compress := range []bool{false, true} {
		in := sealInput(t)
		base, _, err := Write(lim(t), in, nil)
		if err != nil {
			t.Fatal(err)
		}
		l := lim(t)
		p, info, err := Seal(l, in, SealOptions{Compress: compress})
		if err != nil {
			t.Fatal(err)
		}
		if st, _ := os.Stat(p); st == nil || st.Size() != info.SealBytes {
			t.Fatalf("seal bytes %d do not match the file", info.SealBytes)
		}
		dir, m, err := Materialize(l, p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if m.Seal == nil || m.Seal.Compressed != compress || m.Seal.SealBytes != info.SealBytes {
			t.Fatalf("manifest seal info = %+v", m.Seal)
		}
		if !Verify(dir).OK {
			t.Fatalf("materialised bundle failed verification: %+v", Verify(dir))
		}
		var tr Traces
		if err := ReadJSON(filepath.Join(dir, "traces.json"), &tr); err != nil {
			t.Fatalf("traces.json: %v", err)
		}
		if len(tr.Spans) != 2 || tr.Spans[0].Kernel.Precision != "process" || tr.Spans[0].Kernel.CPUWaitNs <= 0 || tr.Spans[1].Kernel.Precision != "none" {
			t.Fatalf("joined spans after seal: %+v", tr.Spans)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("seal not removed after materialisation")
		}
		want, got := filesOf(t, base), filesOf(t, dir)
		names := func(m map[string][]byte) []string {
			var s []string
			for k := range m {
				s = append(s, k)
			}
			sort.Strings(s)
			return s
		}
		if a, b := names(want), names(got); len(a) != len(b) {
			t.Fatalf("files differ: %v vs %v", a, b)
		}
		for name, wb := range want {
			gb, ok := got[name]
			if !ok {
				t.Fatalf("materialised bundle lacks %s", name)
			}
			if name == "manifest.json" {
				wm, gm := normManifest(t, wb), normManifest(t, gb)
				wj, _ := json.Marshal(wm)
				gj, _ := json.Marshal(gm)
				if string(wj) != string(gj) {
					t.Fatalf("manifest differs (compress=%v):\n%s\n%s", compress, wj, gj)
				}
				continue
			}
			if string(wb) != string(gb) {
				t.Fatalf("%s differs between Write and Seal+Materialize (compress=%v)", name, compress)
			}
		}
	}
}

func TestSealCorruptIsRejectedAndKept(t *testing.T) {
	l := lim(t)
	p, _, err := Seal(l, sealInput(t), SealOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(p, b, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Materialize(l, p, nil); !errors.Is(err, ErrSealCorrupt) {
		t.Fatalf("want ErrSealCorrupt, got %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("a seal that failed to materialise must be kept")
	}
	// truncated (no trailer)
	if err := os.WriteFile(p, b[:len(b)-10], 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadSeal(p); !errors.Is(err, ErrSealCorrupt) {
		t.Fatalf("truncated seal: want ErrSealCorrupt, got %v", err)
	}
}

func TestSealListFindLateSignalsAndPrune(t *testing.T) {
	l := lim(t)
	in := sealInput(t)
	p, _, err := Seal(l, in, SealOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Find(l.Dir, in.ID); ok {
		t.Fatal("a pending seal is not a bundle")
	}
	if q, ok := FindSealed(l.Dir, in.ID); !ok || q != p {
		t.Fatalf("FindSealed = %q %v", q, ok)
	}
	ls := List(l.Dir)
	if len(ls) != 1 || ls[0].Status != StatusSealed || ls[0].ID != in.ID || ls[0].Events != in.Pre.Events+in.Post.Events || ls[0].TriggerType != "manual" {
		t.Fatalf("list = %+v", ls)
	}
	if err := os.WriteFile(LateSignalsPath(p), []byte("{\"type\":\"late\"}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	dir, _, err := Materialize(l, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "late-signals.jsonl")); err != nil || string(b) != "{\"type\":\"late\"}\n" {
		t.Fatalf("late signals not moved: %q %v", b, err)
	}
	if _, err := os.Stat(LateSignalsPath(p)); !os.IsNotExist(err) {
		t.Fatal("late-signals sidecar left behind")
	}
	ls = List(l.Dir)
	if len(ls) != 1 || ls[0].Status != StatusComplete {
		t.Fatalf("list after materialise = %+v", ls)
	}
	// prune: count cap 1 with one bundle and one newer seal keeps the seal
	in2 := sealInput(t)
	if _, _, err := Seal(l, in2, SealOptions{}); err != nil {
		t.Fatal(err)
	}
	l.MaxCount = 1
	Prune(l, 0)
	if _, ok := FindSealed(l.Dir, in2.ID); !ok {
		t.Fatal("prune removed the newer pending seal")
	}
	if _, ok := Find(l.Dir, in.ID); ok {
		t.Fatal("prune kept the older bundle over the count cap")
	}
}

func TestConcurrentMaterializeOnce(t *testing.T) {
	l := lim(t)
	p, _, err := Seal(l, sealInput(t), SealOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	dirs := make([]string, 4)
	errs := make([]error, 4)
	for i := range dirs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dirs[i], _, errs[i] = Materialize(l, p, nil)
		}(i)
	}
	wg.Wait()
	for i := range dirs {
		if errs[i] != nil || dirs[i] != dirs[0] {
			t.Fatalf("call %d: %q %v (first %q)", i, dirs[i], errs[i], dirs[0])
		}
	}
}

func TestRecoverRemovesInterruptedSeal(t *testing.T) {
	l := lim(t)
	tmp := filepath.Join(l.Dir, sealTmpPrefix+trigger.NewID())
	if err := os.WriteFile(tmp, []byte(sealMagic), 0o640); err != nil {
		t.Fatal(err)
	}
	RecoverPartial(l.Dir)
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("interrupted seal left behind")
	}
}

func TestSealLowDiskSkips(t *testing.T) {
	l := lim(t)
	l.MinFreeBytes = 1 << 62
	if _, _, err := Seal(l, sealInput(t), SealOptions{}); !errors.Is(err, ErrLowDisk) {
		t.Fatalf("want ErrLowDisk, got %v", err)
	}
}

func TestSealDecisionReachesManifest(t *testing.T) {
	l := lim(t)
	p, _, err := Seal(l, sealInput(t), SealOptions{Compress: true, Mode: "compress", Reason: "disk saturated; deadline", HeldSeconds: 12.5})
	if err != nil {
		t.Fatal(err)
	}
	_, m, err := Materialize(l, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Seal == nil || m.Seal.Mode != "compress" || m.Seal.Reason != "disk saturated; deadline" || m.Seal.HeldSeconds != 12.5 || !m.Seal.Compressed {
		t.Fatalf("seal decision lost: %+v", m.Seal)
	}
}
