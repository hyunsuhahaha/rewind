package snapshot

import (
	"encoding/gob"
	"errors"
	"io"
)

// Raw seal of a frozen keyframe window: the compact entries (one full base,
// then row-level deltas) are written as they are held in memory. No delta is
// applied and no table is materialised, so sealing costs about the size of
// the compact window, not frames x table size. Replay (Walk) happens later,
// when the sealed incident is materialised into a bundle.

type sealedDelta struct {
	Meta    Keyframe
	ProcUp  []Process
	ProcDel []ProcID
	SockUp  []Socket
	SockDel []SockID
}

type sealedFrame struct {
	K *Keyframe
	// gob does not tell a nil slice from an empty one; JSON does (null vs
	// []), so emptiness is carried explicitly to keep bundles identical
	ProcsEmpty, SocksEmpty bool
}

type sealedEntry struct {
	Ts    uint64
	Bytes int
	Full  *sealedFrame
	Delta *sealedDelta
}

type sealedWindow struct {
	Version int
	Start   int
	Entries []sealedEntry
	Latest  *sealedFrame
}

const sealedWindowVersion = 1

func sealFrame(k *Keyframe) *sealedFrame {
	if k == nil {
		return nil
	}
	return &sealedFrame{K: k, ProcsEmpty: k.Processes != nil && len(k.Processes) == 0,
		SocksEmpty: k.Sockets != nil && len(k.Sockets) == 0}
}

func (f *sealedFrame) open() *Keyframe {
	if f == nil {
		return nil
	}
	k := f.K
	if k == nil {
		k = &Keyframe{}
	}
	if f.ProcsEmpty && k.Processes == nil {
		k.Processes = []Process{}
	}
	if f.SocksEmpty && k.Sockets == nil {
		k.Sockets = []Socket{}
	}
	return k
}

// EncodeSealed writes the pinned compact window. Rows are immutable once
// stored, so this is safe while the live store keeps adding and evicting.
func (w *WindowSnapshot) EncodeSealed(out io.Writer) error {
	sw := sealedWindow{Version: sealedWindowVersion, Start: w.start, Latest: sealFrame(w.latest),
		Entries: make([]sealedEntry, len(w.entries))}
	for i, e := range w.entries {
		se := sealedEntry{Ts: e.ts, Bytes: e.bytes, Full: sealFrame(e.full)}
		if e.d != nil {
			se.Delta = &sealedDelta{Meta: e.d.meta, ProcUp: e.d.procUp, ProcDel: e.d.procDel, SockUp: e.d.sockUp, SockDel: e.d.sockDel}
		}
		sw.Entries[i] = se
	}
	return gob.NewEncoder(out).Encode(&sw)
}

// DecodeSealedWindow reads a window written by EncodeSealed.
func DecodeSealedWindow(in io.Reader) (*WindowSnapshot, error) {
	var sw sealedWindow
	if err := gob.NewDecoder(in).Decode(&sw); err != nil {
		return nil, err
	}
	if sw.Version != sealedWindowVersion {
		return nil, errors.New("snapshot: unknown sealed window version")
	}
	w := &WindowSnapshot{start: sw.Start, latest: sw.Latest.open(), entries: make([]entry, len(sw.Entries))}
	for i, se := range sw.Entries {
		e := entry{ts: se.Ts, bytes: se.Bytes, full: se.Full.open()}
		if se.Delta != nil {
			e.d = &delta{meta: se.Delta.Meta, procUp: se.Delta.ProcUp, procDel: se.Delta.ProcDel, sockUp: se.Delta.SockUp, sockDel: se.Delta.SockDel}
		}
		if e.full == nil && e.d == nil {
			return nil, errors.New("snapshot: sealed entry has neither a base nor a delta")
		}
		w.entries[i] = e
	}
	if w.start > len(w.entries) {
		return nil, errors.New("snapshot: sealed window start out of range")
	}
	return w, nil
}

// EncodeSealedFrames seals fully materialised keyframes (the non-frozen
// export path, kept for tests and comparison runs).
func EncodeSealedFrames(out io.Writer, kfs []*Keyframe) error {
	fs := make([]*sealedFrame, len(kfs))
	for i, k := range kfs {
		fs[i] = sealFrame(k)
	}
	return gob.NewEncoder(out).Encode(fs)
}

// DecodeSealedFrames reads keyframes written by EncodeSealedFrames.
func DecodeSealedFrames(in io.Reader) ([]*Keyframe, error) {
	var fs []*sealedFrame
	if err := gob.NewDecoder(in).Decode(&fs); err != nil {
		return nil, err
	}
	kfs := make([]*Keyframe, len(fs))
	for i, f := range fs {
		kfs[i] = f.open()
	}
	return kfs, nil
}
