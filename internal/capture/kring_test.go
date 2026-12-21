package capture

import (
	"strings"
	"testing"
)

func TestHistoryControlsApply(t *testing.T) {
	c := baseControls()
	c.History = defaultHistory()
	n, diff, warn, err := c.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "x",
		History: &HistoryPatch{Store: ptr(HistoryKernel), Record: ptr(RecordFull), KernelMB: ptr(64)}})
	if err != nil {
		t.Fatal(err)
	}
	if n.History != (HistoryControls{Store: HistoryKernel, Record: RecordFull, KernelMB: 64, Trigger: defaultHistory().Trigger}) || len(diff) != 3 || n.Version != 4 {
		t.Fatalf("got %+v diff %v", n.History, diff)
	}
	if !strings.Contains(strings.Join(warn, "\n"), "full recording") {
		t.Fatalf("expected a full-recording warning, got %v", warn)
	}
	// partial patch keeps the other fields
	n2, diff, _, err := n.apply(ControlPatch{BaseVersion: 4, Actor: "op", Reason: "x", History: &HistoryPatch{KernelMB: ptr(8)}})
	if err != nil || n2.History.Record != RecordFull || n2.History.KernelMB != 8 || len(diff) != 1 {
		t.Fatalf("partial patch: %v %+v %v", err, n2.History, diff)
	}
}

func TestHistoryControlsRejects(t *testing.T) {
	c := baseControls()
	c.History = defaultHistory()
	cases := map[string]HistoryPatch{
		"full needs kernel":    {Record: ptr(RecordFull)},
		"auto needs kernel":    {Record: ptr(RecordAuto)},
		"bad store":            {Store: ptr("disk")},
		"bad record":           {Store: ptr(HistoryKernel), Record: ptr("all")},
		"zero size":            {Store: ptr(HistoryKernel), KernelMB: ptr(0)},
		"too large":            {Store: ptr(HistoryKernel), KernelMB: ptr(maxKernelMB + 1)},
		"trigger needs kernel": {Trigger: &KernelTrigger{On: true, SchedUs: 1000, Count: 1, WindowMs: 10}},
		"trigger no source":    {Store: ptr(HistoryKernel), Trigger: &KernelTrigger{On: true, Count: 1, WindowMs: 10}},
		"trigger zero count":   {Store: ptr(HistoryKernel), Trigger: &KernelTrigger{On: true, SchedUs: 1000, WindowMs: 10}},
		"trigger zero window":  {Store: ptr(HistoryKernel), Trigger: &KernelTrigger{On: true, SchedUs: 1000, Count: 1}},
		"trigger negative":     {Store: ptr(HistoryKernel), Trigger: &KernelTrigger{On: true, SchedUs: -1, BlockUs: 10, Count: 1, WindowMs: 10}},
	}
	for name, h := range cases {
		if _, _, _, err := c.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "x", History: &h}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// leaving the kernel store must also leave full recording
	k := c
	k.History = HistoryControls{Store: HistoryKernel, Record: RecordFull, KernelMB: 32}
	if _, _, _, err := k.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "x", History: &HistoryPatch{Store: ptr(HistoryUser)}}); err == nil {
		t.Error("store user with record full: accepted")
	}
}

func TestKernelTriggerPatch(t *testing.T) {
	c := baseControls()
	c.History = defaultHistory()
	kt := KernelTrigger{On: true, SchedUs: 20_000, BlockUs: 0, Count: 5, WindowMs: 50}
	n, diff, warn, err := c.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "x",
		History: &HistoryPatch{Store: ptr(HistoryKernel), Trigger: &kt}})
	if err != nil {
		t.Fatal(err)
	}
	if n.History.Trigger != kt || len(diff) != 2 {
		t.Fatalf("got %+v diff %v", n.History, diff)
	}
	if !strings.Contains(strings.Join(diff, "\n"), "5 × run-queue wait ≥ 20000 µs within 50 ms") {
		t.Fatalf("diff does not describe the trigger: %v", diff)
	}
	if !strings.Contains(strings.Join(warn, "\n"), "in-kernel trigger on") {
		t.Fatalf("expected an in-kernel trigger warning, got %v", warn)
	}
	got := kt.kbpf()
	if !got.On || got.SchedNs != 20_000_000 || got.BlockNs != 0 || got.Count != 5 || got.Window.Milliseconds() != 50 {
		t.Fatalf("kbpf config %+v", got)
	}
	if (KernelTrigger{SchedUs: 1}).kbpf().On {
		t.Fatal("an off trigger must install nothing")
	}
	// back to the user store with the trigger still on is refused
	if _, _, _, err := n.apply(ControlPatch{BaseVersion: 4, Actor: "op", Reason: "x", History: &HistoryPatch{Store: ptr(HistoryUser)}}); err == nil {
		t.Fatal("user store with the in-kernel trigger on must be refused")
	}
}
