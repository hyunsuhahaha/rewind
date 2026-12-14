package snapshot

import (
	"net/netip"
	"sort"
)

// SockEvent is a TCP state transition from the kernel event stream
// (tp_btf/inet_sock_set_state), reduced to what reconstruction needs.
type SockEvent struct {
	Ts     uint64
	Sk     uint64
	Family uint8
	Src    netip.Addr
	SPort  uint16
	Dst    netip.Addr
	DPort  uint16
	Old    uint8
	New    uint8
}

const tcpClose = 7

// ReconInfo says how a reconstructed table was obtained and how far to trust it.
type ReconInfo struct {
	At            uint64 `json:"at_mono_ns"`
	BaseSeq       uint64 `json:"base_keyframe_seq"`
	BaseAgeNs     uint64 `json:"base_age_ns"` // At - base keyframe instant
	EventsApplied int    `json:"events_applied"`
	Added         int    `json:"sockets_added_by_events"`
	Removed       int    `json:"sockets_removed_by_events"`
	Changed       int    `json:"sockets_changed_by_events"`
	// Event gaps make the result a lower bound; set by the caller from source counters.
	EventsSampledOut uint64 `json:"events_sampled_out,omitempty"`
	EventsLost       uint64 `json:"events_lost,omitempty"`
	// Procfs rows have no kernel address and cannot be joined to SockEvent.Sk.
	// Preserve them as observations, never merge them under the zero key.
	UntrackedSockets int `json:"untracked_sockets,omitempty"`
	// Events of a kernel socket whose 4-tuple matched several untracked rows
	// (same tuple in several pods): not applied, so no host row is invented.
	EventsAmbiguous int `json:"events_ambiguous,omitempty"`
}

// SocketsAt reconstructs the TCP socket table at instant t from the newest
// keyframe at or before t plus the state transitions recorded after the
// keyframe started reading sockets. Events must be sorted by Ts.
//
// What events cannot carry: queue sizes, RTT and cwnd of sockets that changed
// state after the keyframe keep their keyframe values (Source = "event" marks
// them; "event_by_tuple" for rows without a kernel address that were joined
// to an event by 4-tuple); TIME_WAIT minisockets never emit transitions, so they are carried
// from the keyframe until the next keyframe.
func SocketsAt(kfs []*Keyframe, evs []SockEvent, t uint64) ([]Socket, ReconInfo) {
	info := ReconInfo{At: t}
	var base *Keyframe
	for _, k := range kfs {
		if k.SockEnd != 0 && k.SockEnd <= t {
			base = k
		}
	}
	tbl := map[uint64]Socket{}
	var untracked []Socket
	var order []uint64
	from := uint64(0)
	if base != nil {
		info.BaseSeq, info.BaseAgeNs = base.Seq, t-base.SockEnd
		from = base.SockStart
		for _, s := range base.Sockets {
			if s.Sk == 0 {
				s.Source = "keyframe_untracked"
				untracked = append(untracked, s)
				continue
			}
			tbl[s.Sk] = s
			order = append(order, s.Sk)
		}
	}
	info.UntrackedSockets = len(untracked)
	// Untracked rows (pod sockets read via /proc/<pid>/net/tcp, the whole
	// sock_diag fallback) are real kernel sockets too, and node-wide events
	// carry their sk. An event whose sk is unknown but whose 4-tuple matches
	// an untracked row is that row's socket: it updates (or removes) the row
	// instead of adding a duplicate attributed to the agent's netns.
	byTuple := map[Key][]int{}
	for j := range untracked {
		k := untracked[j].Key()
		byTuple[k] = append(byTuple[k], j)
	}
	bound := map[uint64]int{} // sk -> untracked row
	gone := make([]bool, len(untracked))
	i := sort.Search(len(evs), func(i int) bool { return evs[i].Ts > from })
	for ; i < len(evs) && evs[i].Ts <= t; i++ {
		e := evs[i]
		if e.Sk == 0 {
			continue // no identity: cannot update or delete any known socket
		}
		s, ok := tbl[e.Sk]
		if !ok && len(untracked) > 0 {
			j, isBound := bound[e.Sk]
			if !isBound {
				var amb bool
				j, isBound, amb = matchUntracked(untracked, byTuple, gone, e)
				if amb {
					info.EventsAmbiguous++
					continue
				}
			}
			if isBound {
				info.EventsApplied++
				u := &untracked[j]
				if e.New == tcpClose {
					gone[j] = true
					delete(bound, e.Sk)
					info.Removed++
					continue
				}
				bound[e.Sk] = j
				if u.State != e.New {
					u.State, u.Source = e.New, "event_by_tuple"
					info.Changed++
				}
				continue
			}
		}
		info.EventsApplied++
		if e.New == tcpClose {
			if ok {
				delete(tbl, e.Sk)
				info.Removed++
			}
			continue
		}
		if !ok {
			s = Socket{Sk: e.Sk, Family: e.Family, Full: true, Source: "event"}
			order = append(order, e.Sk)
			info.Added++
		} else if s.State != e.New {
			s.Source = "event"
			info.Changed++
		}
		s.State = e.New
		// A passive child reports SYN_RECV before its ports are filled in
		// (inet_csk_clone_lock); only take the tuple once it is complete.
		if e.DPort != 0 || e.New == 10 {
			s.Src, s.SPort, s.Dst, s.DPort = e.Src, e.SPort, e.Dst, e.DPort
		}
		tbl[e.Sk] = s
	}
	out := make([]Socket, 0, len(tbl))
	for _, sk := range order {
		if s, ok := tbl[sk]; ok {
			out = append(out, s)
			delete(tbl, sk) // order may hold an sk twice after close+reuse
		}
	}
	for j := range untracked {
		if !gone[j] {
			out = append(out, untracked[j])
		}
	}
	return out, info
}

// matchUntracked finds the untracked row of an event's socket by 4-tuple
// (events carry no netns). Several candidates (the same tuple in several
// pods) are narrowed by the event's old state; if that leaves more than one,
// the event is ambiguous.
func matchUntracked(rows []Socket, byTuple map[Key][]int, gone []bool, e SockEvent) (int, bool, bool) {
	if e.DPort == 0 && e.New != 10 {
		return 0, false, false // passive child before its tuple is filled in
	}
	var live []int
	for _, j := range byTuple[Key{e.Src, e.SPort, e.Dst, e.DPort}] {
		if !gone[j] {
			live = append(live, j)
		}
	}
	if len(live) > 1 {
		var same []int
		for _, j := range live {
			if rows[j].State == e.Old {
				same = append(same, j)
			}
		}
		if len(same) == 1 {
			return same[0], true, false
		}
		return 0, false, true
	}
	if len(live) == 1 {
		return live[0], true, false
	}
	return 0, false, false
}

// NearestKeyframe returns the socket table of the newest keyframe at or before
// t, without events: the baseline that reconstruction is compared against.
func NearestKeyframe(kfs []*Keyframe, t uint64) []Socket {
	var base *Keyframe
	for _, k := range kfs {
		if k.SockEnd != 0 && k.SockEnd <= t {
			base = k
		}
	}
	if base == nil {
		return nil
	}
	return base.Sockets
}
