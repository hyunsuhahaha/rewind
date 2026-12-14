package snapshot

import (
	"sort"
)

// ProcRate is a process's CPU use between two keyframes.
type ProcRate struct {
	PID      uint32  `json:"pid"` // host pid (Process.HostKey): unique on the node, the pid kernel events carry
	Comm     string  `json:"comm"`
	State    string  `json:"state"`
	Cores    float64 `json:"cores"`
	RSSBytes uint64  `json:"rss_bytes"`
	Threads  uint32  `json:"threads"`
	Running  uint32  `json:"running_threads"`
	DThreads uint32  `json:"d_threads"`
}

// View summarises one keyframe for humans and the analysis engine.
type View struct {
	Seq          uint64         `json:"seq"`
	Reason       string         `json:"reason"`
	TsMonoNs     uint64         `json:"ts_mono_ns"`
	SkewNs       uint64         `json:"read_skew_ns"`
	RateWindowNs uint64         `json:"rate_window_ns"` // CPU rates are over [previous keyframe, this one]
	Processes    int            `json:"processes"`
	Threads      int            `json:"threads"`
	Running      int            `json:"running_threads"`
	DThreads     int            `json:"d_threads"`
	Zombies      int            `json:"zombies"`
	RSSBytes     uint64         `json:"rss_bytes_total"`
	Sockets      int            `json:"sockets"`
	SockStates   map[string]int `json:"socket_states"`
	SendQBytes   uint64         `json:"send_q_bytes_total"`
	RecvQBytes   uint64         `json:"recv_q_bytes_total"`
	TopCPU       []ProcRate     `json:"top_cpu"`
	TopRSS       []ProcRate     `json:"top_rss"`
	TopSendQ     []Socket       `json:"top_send_q"`
	TopRecvQ     []Socket       `json:"top_recv_q"`
	Listen       []Socket       `json:"listen_backlog"` // LISTEN sockets with a non-empty accept queue
}

// ReconCheck compares the socket table reconstructed at the trigger instant
// (previous periodic keyframe + tcp_state events) with the keyframe read
// right after the trigger. It is a per-incident self-test of reconstruction.
type ReconCheck struct {
	ReconInfo
	KeyframeSeq      uint64  `json:"compared_keyframe_seq"`
	GapNs            uint64  `json:"keyframe_after_trigger_ns"` // changes in this gap are not errors
	Compared         int     `json:"compared_sockets"`
	Match            int     `json:"match"`
	OnlyRecon        int     `json:"only_reconstructed"`
	OnlyKeyframe     int     `json:"only_keyframe"`
	StateDiff        int     `json:"state_diff"`
	ExcludedMinisock int     `json:"excluded_minisockets"` // TIME_WAIT / NEW_SYN_RECV: no events exist for them
	MatchRate        float64 `json:"match_rate"`
	Note             string  `json:"note"`
}

type Summary struct {
	Method        string      `json:"method"`
	Keyframes     int         `json:"keyframes"`
	MedianGapNs   uint64      `json:"median_interval_ns"`
	MaxSkewNs     uint64      `json:"max_read_skew_ns"`
	Baseline      *View       `json:"baseline,omitempty"` // second-oldest keyframe, with rates over the first pair (the oldest alone when there is one)
	AtTrigger     *View       `json:"at_trigger,omitempty"`
	NewProcesses  []ProcRate  `json:"new_processes"`  // present at trigger, absent at baseline
	GoneProcesses []ProcRate  `json:"gone_processes"` // present at baseline, absent at trigger
	Recon         *ReconCheck `json:"recon_check,omitempty"`
	// Changes: component indicators at the trigger vs the pre-incident
	// baseline (keyframes older than BaselineEndNs before the trigger).
	Changes       []Indicator `json:"changes,omitempty"`
	BaselineEndNs uint64      `json:"baseline_end_mono_ns,omitempty"`
	Notes         []string    `json:"notes"`
}

// BaselineGap: keyframes newer than trigger-BaselineGap are not baseline.
// Triggers need 3-4 consecutive 1 s windows above threshold, so the fault
// started at least that long before; 15 s leaves margin for slow onsets.
const BaselineGap = 15 * 1e9

func isMinisock(s *Socket) bool { return s.State == 6 || s.State == 12 }

func procRates(prev, cur *Keyframe) map[ProcID]ProcRate {
	out := make(map[ProcID]ProcRate, len(cur.Processes))
	var dt float64
	pm := map[ProcID]uint64{}
	if prev != nil && cur.ProcEnd > prev.ProcEnd {
		dt = float64(cur.ProcEnd-prev.ProcEnd) / 1e9
		for _, p := range prev.Processes {
			pm[p.ID()] = p.CPUNs
		}
	}
	for _, p := range cur.Processes {
		r := ProcRate{PID: p.HostKey(), Comm: p.Comm, State: p.State, RSSBytes: p.RSSBytes, Threads: p.Threads, Running: p.RunningThreads, DThreads: p.DThreads}
		if old, ok := pm[p.ID()]; ok && dt > 0 && p.CPUNs >= old {
			r.Cores = float64(int64((float64(p.CPUNs-old)/1e9/dt)*1000)) / 1000
		}
		out[p.ID()] = r
	}
	return out
}

func view(prev, k *Keyframe) *View {
	v := &View{Seq: k.Seq, Reason: k.Reason, TsMonoNs: k.Ts(), SkewNs: k.SkewNs(), SockStates: map[string]int{}}
	if prev != nil {
		v.RateWindowNs = k.ProcEnd - prev.ProcEnd
	}
	rates := procRates(prev, k)
	all := make([]ProcRate, 0, len(rates))
	for _, p := range k.Processes {
		v.Processes++
		v.Threads += int(p.Threads)
		v.Running += int(p.RunningThreads)
		v.DThreads += int(p.DThreads)
		v.RSSBytes += p.RSSBytes
		if p.State == "Z" {
			v.Zombies++
		}
		all = append(all, rates[p.ID()])
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Cores > all[j].Cores })
	for _, r := range all {
		if r.Cores < 0.01 || len(v.TopCPU) == 10 {
			break
		}
		v.TopCPU = append(v.TopCPU, r)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].RSSBytes > all[j].RSSBytes })
	v.TopRSS = append([]ProcRate{}, all[:min(10, len(all))]...)

	conn := make([]Socket, 0, len(k.Sockets))
	for _, s := range k.Sockets {
		v.Sockets++
		v.SockStates[StateName(s.State)]++
		if s.State == 10 {
			if s.RecvQ > 0 {
				v.Listen = append(v.Listen, s)
			}
			continue
		}
		v.SendQBytes += uint64(s.SendQ)
		v.RecvQBytes += uint64(s.RecvQ)
		conn = append(conn, s)
	}
	top := func(less func(a, b *Socket) bool, keep func(*Socket) bool) []Socket {
		sort.Slice(conn, func(i, j int) bool { return less(&conn[i], &conn[j]) })
		var out []Socket
		for i := range conn {
			if !keep(&conn[i]) || len(out) == 10 {
				break
			}
			out = append(out, conn[i])
		}
		return out
	}
	v.TopSendQ = top(func(a, b *Socket) bool { return a.SendQ > b.SendQ }, func(s *Socket) bool { return s.SendQ > 0 })
	v.TopRecvQ = top(func(a, b *Socket) bool { return a.RecvQ > b.RecvQ }, func(s *Socket) bool { return s.RecvQ > 0 })
	sort.Slice(v.Listen, func(i, j int) bool { return v.Listen[i].RecvQ > v.Listen[j].RecvQ })
	return v
}

// Summarize builds the state summary of a bundle. kfs must be in time order;
// evs are the bundle's tcp_state events sorted by time; trigTs is the trigger
// instant.
func Summarize(kfs []*Keyframe, evs []SockEvent, trigTs uint64, sampledOut, lost uint64) Summary {
	result, _ := SummarizeSource(Frames(kfs), evs, trigTs, sampledOut, lost)
	return result
}

// SummarizeSource preserves the summary semantics while keeping only the
// baseline, trigger neighbours and reconstruction base materialised.
func SummarizeSource(source FrameSource, evs []SockEvent, trigTs uint64, sampledOut, lost uint64) (Summary, error) {
	s := Summary{Notes: []string{
		"keyframes are read section by section (processes, then sockets); read_skew_ns bounds how far apart in time the rows of one keyframe may be",
		"CPU rates are averages between consecutive keyframes, not instantaneous values",
	}}
	var first, previous, last, lastPrev, tk, triggerPrev, reconBase *Keyframe
	var gaps []uint64
	trig := -1
	err := source(func(k *Keyframe) error {
		if first == nil {
			first = k
			s.Method = k.Method
			s.Baseline = view(nil, k)
		} else {
			gaps = append(gaps, k.Ts()-previous.Ts())
			if s.Keyframes == 1 {
				s.Baseline = view(first, k)
			}
		}
		if k.SkewNs() > s.MaxSkewNs {
			s.MaxSkewNs = k.SkewNs()
		}
		if tk == nil {
			if k.Ts() >= trigTs {
				tk, triggerPrev, trig = k, previous, s.Keyframes
			} else if k.SockEnd != 0 && k.SockEnd <= trigTs {
				reconBase = k
			}
		}
		lastPrev, last = previous, k
		previous = k
		s.Keyframes++
		return nil
	})
	if err != nil {
		return s, err
	}
	if s.Keyframes == 0 {
		s.Notes = append(s.Notes, "no keyframes in this bundle")
		return s, nil
	}
	if len(gaps) > 0 {
		sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
		s.MedianGapNs = gaps[len(gaps)/2]
	}
	if tk == nil {
		tk, triggerPrev, trig = last, lastPrev, s.Keyframes-1
		s.Notes = append(s.Notes, "no keyframe after the trigger; at_trigger is the newest keyframe before it")
	}
	s.AtTrigger = view(triggerPrev, tk)
	if trigTs > BaselineGap {
		s.BaselineEndNs = trigTs - BaselineGap
		s.Changes, err = CompareSource(source, s.BaselineEndNs, tk)
		if err != nil {
			return s, err
		}
	}
	base := map[ProcID]bool{}
	for _, p := range first.Processes {
		base[p.ID()] = true
	}
	now := map[ProcID]bool{}
	rates := procRates(triggerPrev, tk)
	for _, p := range tk.Processes {
		now[p.ID()] = true
		if !base[p.ID()] {
			s.NewProcesses = append(s.NewProcesses, rates[p.ID()])
		}
	}
	for _, p := range first.Processes {
		if !now[p.ID()] {
			s.GoneProcesses = append(s.GoneProcesses, ProcRate{PID: p.HostKey(), Comm: p.Comm, State: p.State, RSSBytes: p.RSSBytes, Threads: p.Threads})
		}
	}
	sort.Slice(s.NewProcesses, func(i, j int) bool { return s.NewProcesses[i].Cores > s.NewProcesses[j].Cores })
	if len(s.NewProcesses) > 50 {
		s.NewProcesses = s.NewProcesses[:50]
	}
	if len(s.GoneProcesses) > 50 {
		s.GoneProcesses = s.GoneProcesses[:50]
	}

	// Reconstruction self-check: rebuild the table at the trigger from the
	// keyframes before it, and compare with the keyframe read after it.
	if tk.Ts() >= trigTs && trig > 0 {
		var bases []*Keyframe
		if reconBase != nil {
			bases = []*Keyframe{reconBase}
		}
		recon, info := SocketsAt(bases, evs, trigTs)
		info.EventsSampledOut, info.EventsLost = sampledOut, lost
		rc := &ReconCheck{ReconInfo: info, KeyframeSeq: tk.Seq, GapNs: tk.SockStart - min(tk.SockStart, trigTs),
			Note: "differences include real changes during keyframe_after_trigger_ns; a lower bound on accuracy"}
		truth := map[SockID]uint8{}
		for i := range tk.Sockets {
			if isMinisock(&tk.Sockets[i]) {
				rc.ExcludedMinisock++
				continue
			}
			truth[tk.Sockets[i].ID()] = tk.Sockets[i].State
		}
		for i := range recon {
			if isMinisock(&recon[i]) {
				continue
			}
			st, ok := truth[recon[i].ID()]
			switch {
			case !ok:
				rc.OnlyRecon++
			case st != recon[i].State:
				rc.StateDiff++
				delete(truth, recon[i].ID())
			default:
				rc.Match++
				delete(truth, recon[i].ID())
			}
		}
		rc.OnlyKeyframe = len(truth)
		rc.Compared = rc.Match + rc.StateDiff + rc.OnlyRecon + rc.OnlyKeyframe
		if rc.Compared > 0 {
			rc.MatchRate = float64(int64(float64(rc.Match)/float64(rc.Compared)*10000)) / 10000
		}
		s.Recon = rc
	}
	return s, nil
}

// ViewAt summarises the newest keyframe at or before t (CPU rates against
// the keyframe before it). Returns nil when no keyframe precedes t.
func ViewAt(kfs []*Keyframe, t uint64) *View {
	idx := -1
	for i, k := range kfs {
		if k.Ts() <= t {
			idx = i
		}
	}
	if idx < 0 {
		return nil
	}
	var prev *Keyframe
	if idx > 0 {
		prev = kfs[idx-1]
	}
	return view(prev, kfs[idx])
}

// FiredChanges returns the indicators that left their normal range (nil-safe).
func (s *Summary) FiredChanges() []Indicator {
	if s == nil {
		return nil
	}
	var out []Indicator
	for _, i := range s.Changes {
		if i.Fired {
			out = append(out, i)
		}
	}
	return out
}
