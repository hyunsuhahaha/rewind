package snapshot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func sourceFixture(i uint64) *Keyframe {
	return kf(0, i*2e9, []Process{{PID: 1, HostPID: 11, StartNs: 1, CPUNs: i * 1e8, Comm: "worker"}},
		[]Socket{{Sk: 1, State: 1, Src: lo, SPort: 80, RecvQ: uint32(i)}, {Sk: 100 + i, State: 8, Src: lo, SPort: 90}})
}

func TestStreamingComparisonKeepsKernelLogDetailBound(t *testing.T) {
	var frames []*Keyframe
	for i := 1; i <= 8; i++ {
		k := sourceFixture(uint64(i))
		var records []KmsgRecord
		for j := 0; j < 2; j++ {
			records = append(records, KmsgRecord{Prio: 2, Message: fmt.Sprintf("error-%d-%d", i, j)})
		}
		data, err := json.Marshal(KmsgState{Records: records})
		if err != nil {
			t.Fatal(err)
		}
		k.Components = map[string]json.RawMessage{"kmsg": data}
		frames = append(frames, k)
	}
	result, err := CompareSource(Frames(frames), 6e9, frames[7])
	if err != nil {
		t.Fatal(err)
	}
	for _, indicator := range result {
		if indicator.Component == "kmsg" && indicator.Name == "kernel_warnings" {
			if indicator.Value != 10 || indicator.Detail != "error-4-0 | error-4-1 | error-5-0 | error-5-1 | error-6-0" || len(strings.Split(indicator.Detail, " | ")) != 5 {
				t.Fatalf("changed kernel-log count/detail: %+v", indicator)
			}
			return
		}
	}
	t.Fatal("missing kernel-log indicator")
}

func TestFrozenWindowMatchesMaterialisedWindow(t *testing.T) {
	for _, delta := range []bool{true, false} {
		store := NewStore(0, 1<<30)
		store.Delta = delta
		for i := uint64(1); i <= 12; i++ {
			store.Add(sourceFixture(i))
		}
		for _, bounds := range [][2]uint64{{0, 30e9}, {7e9, 19e9}, {30e9, 40e9}, {0, 1}, {8e9, 8e9}} {
			want := store.Window(bounds[0], bounds[1])
			frozen := store.FreezeWindow(bounds[0], bounds[1])
			var got []*Keyframe
			if err := frozen.Walk(func(k *Keyframe) error { got = append(got, k); return nil }); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) || frozen.Len() != len(want) {
				t.Fatalf("delta=%v bounds=%v: got %d want %d", delta, bounds, len(got), len(want))
			}
			for _, encodeDelta := range []bool{true, false} {
				var b bytes.Buffer
				if err := EncodeSource(&b, frozen.Walk, encodeDelta); err != nil {
					t.Fatal(err)
				}
				decoded, err := Decode(&b)
				if err != nil {
					t.Fatal(err)
				}
				if len(decoded) != len(want) {
					t.Fatal("encoded window lost frames")
				}
				for i := range decoded {
					if !reflect.DeepEqual(decoded[i].Processes, want[i].Processes) || !reflect.DeepEqual(decoded[i].Sockets, want[i].Sockets) {
						t.Fatalf("delta roundtrip changed frame %d", i)
					}
				}
			}
		}
	}
}

func TestStreamingSummarySelectsTriggerNeighbours(t *testing.T) {
	store := NewStore(0, 1<<20)
	for i := uint64(1); i <= 4; i++ {
		store.Add(sourceFixture(i))
	}
	for _, test := range []struct {
		trigger, at, base uint64
		fallback          bool
	}{{1e9, 1, 0, false}, {4e9, 2, 1, false}, {5e9, 3, 2, false}, {9e9, 4, 0, true}} {
		sum, err := SummarizeSource(store.FreezeWindow(0, 10e9).Walk, nil, test.trigger, 7, 9)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Keyframes != 4 || sum.Baseline.Seq != 2 || sum.AtTrigger.Seq != test.at || sum.MedianGapNs != 2e9 {
			t.Fatalf("trigger=%d: wrong anchors: %+v", test.trigger, sum)
		}
		if test.base == 0 {
			if sum.Recon != nil {
				t.Fatal("reconstruction without a preceding trigger frame")
			}
		} else if sum.Recon == nil || sum.Recon.BaseSeq != test.base || sum.Recon.EventsSampledOut != 7 || sum.Recon.EventsLost != 9 {
			t.Fatalf("trigger=%d: wrong reconstruction base: %+v", test.trigger, sum.Recon)
		}
		fallback := strings.Contains(strings.Join(sum.Notes, " "), "no keyframe after the trigger")
		if fallback != test.fallback {
			t.Fatal("trigger fallback note changed")
		}
	}
	var empty []*Keyframe
	sum, err := SummarizeSource(Frames(empty), nil, 5e9, 0, 0)
	if err != nil || sum.Keyframes != 0 || sum.AtTrigger != nil || !strings.Contains(strings.Join(sum.Notes, " "), "no keyframes") {
		t.Fatalf("empty source: %+v %v", sum, err)
	}
}

func TestFrozenWindowSurvivesConcurrentEviction(t *testing.T) {
	s := NewStore(8e9, 1<<20)
	for i := uint64(1); i <= 10; i++ {
		s.Add(sourceFixture(i))
	}
	want := s.Window(0, 20e9)
	frozen := s.FreezeWindow(0, 20e9)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := uint64(11); i < 100; i++ {
			s.Add(sourceFixture(i))
		}
	}()
	for repeat := 0; repeat < 10; repeat++ {
		var got []*Keyframe
		if err := frozen.Walk(func(k *Keyframe) error { got = append(got, k); return nil }); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatal("live-store eviction changed frozen export")
		}
	}
	wg.Wait()
}

func TestFrameSourcePropagatesErrors(t *testing.T) {
	s := NewStore(0, 1<<20)
	s.Add(sourceFixture(1))
	s.Add(sourceFixture(2))
	stop := errors.New("stop export")
	calls := 0
	err := s.FreezeWindow(0, 10e9).Walk(func(*Keyframe) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatal("visitor error did not stop export")
	}
	broken := FrameSource(func(visit func(*Keyframe) error) error {
		if err := visit(sourceFixture(1)); err != nil {
			return err
		}
		return stop
	})
	if _, err := SummarizeSource(broken, nil, 20e9, 0, 0); !errors.Is(err, stop) {
		t.Fatal("summary swallowed source failure")
	}
	if _, err := CompareSource(broken, 10e9, sourceFixture(20)); !errors.Is(err, stop) {
		t.Fatal("comparison swallowed source failure")
	}
}
