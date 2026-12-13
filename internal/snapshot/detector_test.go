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

func TestKmsgNamesDevAsWholeWord(t *testing.T) {
	for _, c := range []struct {
		line, dev string
		want      bool
	}{
		{"Buffer I/O error on dev dm-0, logical block 0", "dm-0", true},
		{"EXT4-fs (dm-0): I/O error while writing superblock", "dm-0", true},
		{"I/O error, dev dm-10, sector 8", "dm-1", false},
		{"I/O error, dev sda1, sector 8", "sda", false},
	} {
		if got := kmsgNamesDev(c.line, c.dev); got != c.want {
			t.Errorf("%q / %s: got %v", c.line, c.dev, got)
		}
	}
}

func TestDetectorFiresOnALeakInAProcessThatStartedInTheWindow(t *testing.T) {
	d := NewDetector()
	rules := []StateRule{{Name: "rss", Indicator: iRSSGrowth, Min: 256, Consecutive: 3, Rising: true}}
	idle := Process{PID: 1, StartNs: 1, RSSBytes: 50 << 20}
	ts := uint64(0)
	var fired []StateFire
	for i := 0; i < 15; i++ {
		ts += 2e9
		fired = append(fired, d.Observe(&Keyframe{ProcEnd: ts, Processes: []Process{idle}}, rules)...)
	}
	for i := 1; i <= 6; i++ { // a new process growing 120 MB per keyframe
		ts += 2e9
		leak := Process{PID: 2, StartNs: 99, Comm: "memleak", RSSBytes: uint64(i) * 120 << 20}
		fired = append(fired, d.Observe(&Keyframe{ProcEnd: ts, Processes: []Process{idle, leak}}, rules)...)
	}
	if len(fired) != 1 || fired[0].Top[0].Name != "memleak" {
		t.Fatalf("want one fire naming memleak, got %+v", fired)
	}
}
