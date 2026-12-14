package snapshot

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

// ProcID identifies a process across pid reuse. PID alone is the pid in the
// process's own pid namespace (iterator): every container has a pid 1, so
// the host pid is part of the id. Bundles written before HostPID was part of
// it carry ids without host_pid; Decode matches those on (pid, start).
type ProcID struct {
	PID     uint32 `json:"pid"`
	StartNs uint64 `json:"start_ns"`
	HostPID uint32 `json:"host_pid,omitempty"`
}

func (p *Process) ID() ProcID { return ProcID{p.PID, p.StartNs, p.HostPID} }

// SockID identifies a socket: the kernel address when known (iterator),
// otherwise netns + 4-tuple + socket inode.
type SockID struct {
	Sk  uint64 `json:"sk,omitempty"`
	Key string `json:"key,omitempty"`
}

func (s *Socket) ID() SockID {
	if s.Sk != 0 {
		return SockID{Sk: s.Sk}
	}
	// two pods can both have 127.0.0.1:8080: the netns is part of the tuple.
	// SO_REUSEPORT listeners share netns and tuple: the inode tells them apart
	// (0 only for TIME_WAIT/request socks, whose tuple is unique in a netns).
	k := fmt.Sprintf("%d/%s:%d>%s:%d", s.NetNS, s.Src, s.SPort, s.Dst, s.DPort)
	if s.Inode != 0 {
		k += fmt.Sprintf("#%d", s.Inode)
	}
	return SockID{Key: k}
}

// Frame is one line of state/keyframes.jsonl. The first frame is "full";
// later frames are "delta" (row-level: rows that are new or changed, and ids
// that disappeared) or "full" when encoded without deltas.
type Frame struct {
	Type      string `json:"type"` // full | delta
	Seq       uint64 `json:"seq"`
	Reason    string `json:"reason"`
	Method    string `json:"method"`
	ProcStart uint64 `json:"proc_start_mono_ns"`
	ProcEnd   uint64 `json:"proc_end_mono_ns"`
	SockStart uint64 `json:"sock_start_mono_ns"`
	SockEnd   uint64 `json:"sock_end_mono_ns"`
	Error     string `json:"error,omitempty"`
	// Node-state components are small and stored whole in every frame.
	Components map[string]json.RawMessage `json:"components,omitempty"`

	Processes []Process `json:"processes,omitempty"` // full
	Sockets   []Socket  `json:"sockets,omitempty"`   // full

	ProcUpsert []Process `json:"proc_upsert,omitempty"` // delta
	ProcDelete []ProcID  `json:"proc_delete,omitempty"`
	SockUpsert []Socket  `json:"sock_upsert,omitempty"`
	SockDelete []SockID  `json:"sock_delete,omitempty"`
}

func header(k *Keyframe, typ string) Frame {
	return Frame{Type: typ, Seq: k.Seq, Reason: k.Reason, Method: k.Method, ProcStart: k.ProcStart, ProcEnd: k.ProcEnd,
		SockStart: k.SockStart, SockEnd: k.SockEnd, Error: k.Error, Components: k.Components}
}

// Encode writes keyframes as JSON lines; delta=false writes every keyframe in full.
func Encode(w io.Writer, kfs []*Keyframe, delta bool) error {
	return EncodeSource(w, Frames(kfs), delta)
}

// EncodeSource preserves the existing on-disk full/delta format without
// retaining a materialised table for every frame in the window.
func EncodeSource(w io.Writer, source FrameSource, delta bool) error {
	enc := json.NewEncoder(w)
	var prev *Keyframe
	return source(func(k *Keyframe) error {
		var f Frame
		if prev == nil || !delta {
			f = header(k, "full")
			f.Processes, f.Sockets = k.Processes, k.Sockets
		} else {
			f = header(k, "delta")
			f.ProcUpsert, f.ProcDelete = diffProcs(prev.Processes, k.Processes)
			f.SockUpsert, f.SockDelete = diffSocks(prev.Sockets, k.Sockets)
		}
		if err := enc.Encode(f); err != nil {
			return err
		}
		prev = k
		return nil
	})
}

func diffProcs(a, b []Process) ([]Process, []ProcID) {
	old := make(map[ProcID]*Process, len(a))
	for i := range a {
		old[a[i].ID()] = &a[i]
	}
	var up []Process
	for i := range b {
		id := b[i].ID()
		if o, ok := old[id]; !ok || *o != b[i] {
			up = append(up, b[i])
		}
		delete(old, id)
	}
	del := make([]ProcID, 0, len(old))
	for id := range old {
		del = append(del, id)
	}
	return up, del
}

func diffSocks(a, b []Socket) ([]Socket, []SockID) {
	old := make(map[SockID]*Socket, len(a))
	for i := range a {
		old[a[i].ID()] = &a[i]
	}
	var up []Socket
	for i := range b {
		id := b[i].ID()
		if o, ok := old[id]; !ok || *o != b[i] {
			up = append(up, b[i])
		}
		delete(old, id)
	}
	del := make([]SockID, 0, len(old))
	for id := range old {
		del = append(del, id)
	}
	return up, del
}

// Decode rebuilds full keyframes from JSON lines (full or delta).
func Decode(r io.Reader) ([]*Keyframe, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	var out []*Keyframe
	var procs map[ProcID]Process
	var socks map[SockID]Socket
	var porder []ProcID
	var sorder []SockID
	for sc.Scan() {
		var f Frame
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			return out, err
		}
		switch f.Type {
		case "full":
			procs, socks = map[ProcID]Process{}, map[SockID]Socket{}
			porder, sorder = porder[:0], sorder[:0]
			for _, p := range f.Processes {
				procs[p.ID()] = p
				porder = append(porder, p.ID())
			}
			for _, s := range f.Sockets {
				socks[s.ID()] = s
				sorder = append(sorder, s.ID())
			}
		case "delta":
			if procs == nil {
				return out, fmt.Errorf("keyframes: delta frame %d without a full frame", f.Seq)
			}
			for _, id := range f.ProcDelete {
				if _, ok := procs[id]; !ok && id.HostPID == 0 {
					id = legacyProcID(procs, id)
				}
				delete(procs, id)
			}
			porder = compact(porder, procs)
			for _, p := range f.ProcUpsert {
				if _, ok := procs[p.ID()]; !ok {
					porder = append(porder, p.ID())
				}
				procs[p.ID()] = p
			}
			for _, id := range f.SockDelete {
				delete(socks, id)
			}
			sorder = compact(sorder, socks)
			for _, s := range f.SockUpsert {
				if _, ok := socks[s.ID()]; !ok {
					sorder = append(sorder, s.ID())
				}
				socks[s.ID()] = s
			}
		default:
			return out, fmt.Errorf("keyframes: unknown frame type %q", f.Type)
		}
		k := &Keyframe{Seq: f.Seq, Reason: f.Reason, Method: f.Method, ProcStart: f.ProcStart, ProcEnd: f.ProcEnd,
			SockStart: f.SockStart, SockEnd: f.SockEnd, Error: f.Error, Components: f.Components}
		np := porder[:0]
		for _, id := range porder {
			if p, ok := procs[id]; ok {
				k.Processes = append(k.Processes, p)
				np = append(np, id)
			}
		}
		porder = np
		ns := sorder[:0]
		for _, id := range sorder {
			if s, ok := socks[id]; ok {
				k.Sockets = append(k.Sockets, s)
				ns = append(ns, id)
			}
		}
		sorder = ns
		out = append(out, k)
	}
	return out, sc.Err()
}

// legacyProcID resolves a delete id from a bundle that did not record
// host_pid: the live process with the same (pid, start).
func legacyProcID(procs map[ProcID]Process, id ProcID) ProcID {
	for k := range procs {
		if k.PID == id.PID && k.StartNs == id.StartNs {
			return k
		}
	}
	return id
}

// compact drops ids that are no longer present, keeping order.
func compact[K comparable, V any](order []K, m map[K]V) []K {
	out := order[:0]
	for _, id := range order {
		if _, ok := m[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// Diff returns the row-level changes from a to b.
func Diff(a, b *Keyframe) (procUp []Process, procDel []ProcID, sockUp []Socket, sockDel []SockID) {
	procUp, procDel = diffProcs(a.Processes, b.Processes)
	sockUp, sockDel = diffSocks(a.Sockets, b.Sockets)
	return
}
