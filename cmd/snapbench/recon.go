package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"rewind/internal/bundle"
	"rewind/internal/snapshot"
)

// truthRow is one ground-truth socket table, read by a process independent
// of the agent.
type truthRow struct {
	Start   uint64      `json:"start_mono_ns"`
	End     uint64      `json:"end_mono_ns"`
	Sockets [][2]uint64 `json:"sockets"` // [sk, state]
}

func writeTruth(it *snapshot.Iter, path string) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	defer w.Flush()
	enc := json.NewEncoder(w)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	for {
		ss, c, err := it.Sockets()
		if err == nil {
			row := truthRow{Start: c.StartNs, End: c.EndNs}
			for _, s := range ss {
				row.Sockets = append(row.Sockets, [2]uint64{s.Sk, uint64(s.State)})
			}
			enc.Encode(row)
		}
		select {
		case <-sig:
			return
		case <-time.After(time.Duration(300+rand.Intn(1400)) * time.Millisecond):
		}
	}
}

type score struct{ match, stateDiff, onlyA, onlyTruth int }

func (s score) rate() float64 {
	n := s.match + s.stateDiff + s.onlyA + s.onlyTruth
	if n == 0 {
		return 1
	}
	return float64(s.match) / float64(n)
}

func compare(got []snapshot.Socket, truth [][2]uint64) score {
	tm := map[uint64]uint8{}
	for _, t := range truth {
		if st := uint8(t[1]); st != 6 && st != 12 {
			tm[t[0]] = st
		}
	}
	var sc score
	for _, s := range got {
		if s.State == 6 || s.State == 12 {
			continue
		}
		st, ok := tm[s.Sk]
		switch {
		case !ok:
			sc.onlyA++
		case st != s.State:
			sc.stateDiff++
			delete(tm, s.Sk)
		default:
			sc.match++
			delete(tm, s.Sk)
		}
	}
	sc.onlyTruth = len(tm)
	return sc
}

// evalRecon scores, at every ground-truth instant inside the bundle's event
// window, (a) the nearest earlier keyframe alone and (b) keyframe + events.
func evalRecon(dir, truthPath, label string) error {
	kfs, err := bundle.ReadKeyframes(dir)
	if err != nil {
		return err
	}
	evs, evFirst, err := bundle.ReadSockEvents(dir)
	if err != nil {
		return err
	}
	tf, err := os.Open(truthPath)
	if err != nil {
		return err
	}
	defer tf.Close()
	type point struct {
		AgeMs        float64 `json:"base_age_ms"`
		Truth        int     `json:"truth_sockets"`
		KeyframeOnly float64 `json:"keyframe_only"`
		WithEvents   float64 `json:"keyframe_plus_events"`
		KfOnlyMiss   int     `json:"kf_only_wrong"`
		EvMiss       int     `json:"events_wrong"`
		Applied      int     `json:"events_applied"`
	}
	var pts []point
	sc := bufio.NewScanner(tf)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	lastEv := uint64(0)
	if len(evs) > 0 {
		lastEv = evs[len(evs)-1].Ts
	}
	for sc.Scan() {
		var t truthRow
		if json.Unmarshal(sc.Bytes(), &t) != nil {
			continue
		}
		at := t.Start
		// only where both a keyframe base and complete event coverage exist
		if len(kfs) == 0 || at < kfs[0].SockEnd || at < evFirst || at > lastEv || at < kfs[0].SockStart {
			continue
		}
		base := kfs[0]
		for _, k := range kfs {
			if k.SockEnd <= at {
				base = k
			}
		}
		if base.SockStart < evFirst { // events before the base are needed from base.SockStart on
			continue
		}
		rec, info := snapshot.SocketsAt(kfs, evs, at)
		a := compare(snapshot.NearestKeyframe(kfs, at), t.Sockets)
		b := compare(rec, t.Sockets)
		pts = append(pts, point{AgeMs: float64(info.BaseAgeNs) / 1e6, Truth: a.match + a.stateDiff + a.onlyTruth,
			KeyframeOnly: a.rate(), WithEvents: b.rate(), KfOnlyMiss: a.stateDiff + a.onlyA + a.onlyTruth,
			EvMiss: b.stateDiff + b.onlyA + b.onlyTruth, Applied: info.EventsApplied})
	}
	var ka, ea []float64
	for _, p := range pts {
		ka = append(ka, p.KeyframeOnly)
		ea = append(ea, p.WithEvents)
	}
	med := func(v []float64) float64 {
		if len(v) == 0 {
			return 0
		}
		s := append([]float64(nil), v...)
		sort.Float64s(s)
		return s[len(s)/2]
	}
	mn := func(v []float64) float64 {
		m := 1.0
		for _, x := range v {
			m = min(m, x)
		}
		return m
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"label": label, "bundle": filepath.Base(dir), "keyframes": len(kfs), "tcp_state_events": len(evs), "points": len(pts),
		"keyframe_only_median": med(ka), "keyframe_only_min": mn(ka),
		"with_events_median": med(ea), "with_events_min": mn(ea), "detail": pts,
	})
}
