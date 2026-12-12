package capture

import (
	"errors"
	"strings"
	"testing"
)

func baseControls() Controls {
	return Controls{Version: 3, Sources: map[string]bool{"sched": true, "tcp_state": true}, AutoTrigger: true,
		Triggers: map[string]bool{"cpu_psi": true}, Keyframes: true, KeyframeEvery: 2,
		Components: map[string]string{"memory": "keyframe", "slab": "trigger"}}
}

func ptr[T any](v T) *T { return &v }

func TestControlApply(t *testing.T) {
	c := baseControls()
	n, diff, warn, err := c.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "test",
		Sources: map[string]bool{"tcp_state": false}, Components: map[string]string{"slab": "off"}, KeyframeEvery: ptr(5)})
	if err != nil {
		t.Fatal(err)
	}
	if n.Version != 4 || n.Sources["tcp_state"] || n.Components["slab"] != "off" || n.KeyframeEvery != 5 || len(diff) != 3 {
		t.Fatalf("unexpected result %+v diff=%v", n, diff)
	}
	if c.Sources["tcp_state"] != true {
		t.Fatal("apply mutated the original")
	}
	if len(warn) == 0 || !strings.Contains(warn[0], "tcp_state") {
		t.Fatalf("expected reconstruction warning, got %v", warn)
	}
}

func TestControlApplyRejects(t *testing.T) {
	c := baseControls()
	cases := map[string]ControlPatch{
		"stale":     {BaseVersion: 2, Actor: "op", Reason: "x", AutoTrigger: ptr(false)},
		"no actor":  {BaseVersion: 3, Reason: "x", AutoTrigger: ptr(false)},
		"bad src":   {BaseVersion: 3, Actor: "op", Reason: "x", Sources: map[string]bool{"nope": true}},
		"bad mode":  {BaseVersion: 3, Actor: "op", Reason: "x", Components: map[string]string{"memory": "always"}},
		"bad every": {BaseVersion: 3, Actor: "op", Reason: "x", KeyframeEvery: ptr(-1)},
		"bad rule":  {BaseVersion: 3, Actor: "op", Reason: "x", Triggers: map[string]bool{"nope": false}},
	}
	for name, p := range cases {
		if _, _, _, err := c.apply(p); err == nil {
			t.Errorf("%s: accepted", name)
		} else if name == "stale" && !errors.Is(err, ErrConflict) {
			t.Errorf("stale: want ErrConflict, got %v", err)
		}
	}
	// no-op patch: no new version
	n, diff, _, err := c.apply(ControlPatch{BaseVersion: 3, Actor: "op", Reason: "x", AutoTrigger: ptr(true)})
	if err != nil || len(diff) != 0 || n.Version != 3 {
		t.Fatalf("no-op changed version: %v %v %d", err, diff, n.Version)
	}
}

func TestControlLogPersists(t *testing.T) {
	dir := t.TempDir()
	l := &controlLog{dir: dir}
	c := baseControls()
	for i := 1; i <= 3; i++ {
		c.Version = uint64(i)
		if err := l.record(c, ControlChange{Version: uint64(i), Actor: "op", Reason: "r", Changes: []string{"x"}}); err != nil {
			t.Fatal(err)
		}
	}
	l2 := &controlLog{dir: dir}
	cur, hist := l2.load()
	if cur == nil || cur.Version != 3 || len(hist) != 3 {
		t.Fatalf("reload: %+v %d", cur, len(hist))
	}
	if h := l2.history(2); len(h) != 2 || h[0].Version != 3 {
		t.Fatalf("history not newest-first: %+v", h)
	}
}
