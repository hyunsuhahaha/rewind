package snapshot

// FrameSource replays an immutable, time-ordered window. Each invocation starts
// at the beginning. Visitors must not mutate frames. Callers may retain
// individual frames; a WindowSnapshot materialises only adjacent tables.
type FrameSource func(visit func(*Keyframe) error) error

func Frames(kfs []*Keyframe) FrameSource {
	return func(visit func(*Keyframe) error) error {
		for _, k := range kfs {
			if err := visit(k); err != nil {
				return err
			}
		}
		return nil
	}
}

// WindowSnapshot pins compact entries that existed at FreezeWindow, independent
// of subsequent additions and evictions. Stored entries and rows are immutable.
// Pinning costs one compact window; it does not expand every delta into a table.
type WindowSnapshot struct {
	entries []entry
	start   int
	latest  *Keyframe
}

func (s *Store) FreezeWindow(from, to uint64) *WindowSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := &WindowSnapshot{}
	if from > to {
		return w
	}
	end := 0
	for i, e := range s.ring {
		if e.ts > to {
			break
		}
		end = i + 1
		if e.ts < from {
			w.start = i
		}
	}
	if end == 0 {
		return w
	}
	w.entries = append([]entry(nil), s.ring[:end]...)
	if end == len(s.ring) {
		w.latest = s.cur
	}
	return w
}

func (w *WindowSnapshot) Len() int { return len(w.entries) - w.start }

func (w *WindowSnapshot) Walk(visit func(*Keyframe) error) error {
	var prev *Keyframe
	for i, e := range w.entries {
		k := e.full
		if k == nil && i == len(w.entries)-1 && w.latest != nil {
			k = w.latest
		} else if k == nil {
			k = apply(prev, e.d)
		}
		prev = k
		if i >= w.start {
			if err := visit(k); err != nil {
				return err
			}
		}
	}
	return nil
}
