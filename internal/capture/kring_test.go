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
	if n.History != (HistoryControls{Store: HistoryKernel, Record: RecordFull, KernelMB: 64}) || len(diff) != 3 || n.Version != 4 {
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
		"full needs kernel": {Record: ptr(RecordFull)},
		"auto needs kernel": {Record: ptr(RecordAuto)},
		"bad store":         {Store: ptr("disk")},
		"bad record":        {Store: ptr(HistoryKernel), Record: ptr("all")},
		"zero size":         {Store: ptr(HistoryKernel), KernelMB: ptr(0)},
		"too large":         {Store: ptr(HistoryKernel), KernelMB: ptr(maxKernelMB + 1)},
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
