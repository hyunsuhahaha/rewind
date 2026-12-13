package capture

import (
	"strings"
	"testing"
)

func TestFocusIsAnAuditedControl(t *testing.T) {
	c := baseControls()
	n, diff, warn, err := c.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "narrow to api pod",
		FocusCgroup: ptr(uint64(4242)), FocusTgid: ptr(uint32(77))})
	if err != nil {
		t.Fatal(err)
	}
	if n.FocusCgroup != 4242 || n.FocusTgid != 77 || len(diff) != 2 || n.Version != 4 {
		t.Fatalf("focus not applied: %+v diff=%v", n, diff)
	}
	found := false
	for _, w := range warn {
		found = found || strings.Contains(w, "focus is set")
	}
	if !found {
		t.Fatalf("no warning that other workloads lose event evidence: %v", warn)
	}
	cleared, diff, warn, err := n.apply(ControlPatch{BaseVersion: 4, Actor: "op", Reason: "done",
		FocusCgroup: ptr(uint64(0)), FocusTgid: ptr(uint32(0))})
	if err != nil || cleared.FocusCgroup != 0 || cleared.FocusTgid != 0 || len(diff) != 2 {
		t.Fatalf("focus not cleared: %+v %v %v", cleared, diff, err)
	}
	for _, w := range warn {
		if strings.Contains(w, "focus") {
			t.Fatalf("stale focus warning: %v", warn)
		}
	}
}

func TestGovernorKeepsFocusOutOfPolicyDefaults(t *testing.T) {
	p := DefaultPolicy()
	kc := p.Kernel(p.Normal, 2)
	if kc.FocusTgid != 0 || kc.FocusCgroup != 0 {
		t.Fatalf("policy alone must not set a focus: %+v", kc)
	}
}
