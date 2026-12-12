package snapshot

import "testing"

func kfWith(ts uint64, closeWait int) *Keyframe {
	socks := []Socket{{State: 10, SPort: 8080, SendQ: 128}}
	for i := 0; i < closeWait; i++ {
		socks = append(socks, Socket{State: 8, SPort: 8080, DPort: uint16(40000 + i)})
	}
	return &Keyframe{ProcEnd: ts, SockEnd: ts, Sockets: socks}
}

func TestDetectorNeedsBaselineThenFiresOnceOnRisingCloseWait(t *testing.T) {
	d := NewDetector()
	rules := []StateRule{{Name: "cw", Indicator: iCloseWait, Min: 20, Consecutive: 3, Rising: true}}
	var fired []StateFire
	ts := uint64(0)
	step := func(n int) {
		ts += 2e9
		fired = append(fired, d.Observe(kfWith(ts, n), rules)...)
	}
	for i := 0; i < 15; i++ { // 30 s of a quiet node
		step(0)
	}
	if len(fired) != 0 {
		t.Fatalf("fired on a quiet baseline: %+v", fired)
	}
	for _, n := range []int{30, 60, 90, 120, 150, 180} {
		step(n)
	}
	if len(fired) != 1 {
		t.Fatalf("want exactly one fire for one leak, got %d", len(fired))
	}
	if fired[0].Value < 20 || len(fired[0].Top) == 0 || fired[0].Top[0].Name != "local port 8080" {
		t.Fatalf("unexpected fire: %+v", fired[0])
	}
}

func TestDetectorIgnoresAStableHighLevel(t *testing.T) {
	d := NewDetector()
	rules := []StateRule{{Name: "cw", Indicator: iCloseWait, Min: 20, Consecutive: 3, Rising: true}}
	ts := uint64(0)
	for i := 0; i < 40; i++ { // a service that always holds ~100 CLOSE_WAIT
		ts += 2e9
		if f := d.Observe(kfWith(ts, 100), rules); len(f) != 0 {
			t.Fatalf("a constant level is the baseline, not a leak: %+v", f)
		}
	}
}
