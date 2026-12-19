package rolling

import (
	"fmt"
	"io"
)

// RecordSize is the fixed size of every record in the snapshot.
func (s *Snapshot) RecordSize() int { return s.recordSize }

// RecordBytes is the number of record bytes the snapshot holds (not the
// capacity of its chunks).
func (s *Snapshot) RecordBytes() int64 {
	var n int64
	for _, c := range s.Chunks {
		n += int64(c.n * s.recordSize)
	}
	return n
}

// WriteRecords writes the records as they sit in the chunks, in order, with
// no per-record work: one Write per chunk. This is the raw-seal path.
func (s *Snapshot) WriteRecords(w io.Writer) (int64, error) {
	var total int64
	for _, c := range s.Chunks {
		n, err := w.Write(c.buf[:c.n*s.recordSize])
		total += int64(n)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// SnapshotFromBytes rebuilds a read-only snapshot over records written by
// WriteRecords. It is not owned by any Buffer: never Release it.
func SnapshotFromBytes(recordSize int, data []byte, firstTs, lastTs uint64) (*Snapshot, error) {
	if len(data) == 0 {
		return &Snapshot{recordSize: recordSize}, nil
	}
	if recordSize <= 0 || len(data)%recordSize != 0 {
		return nil, fmt.Errorf("rolling: %d record bytes are not a multiple of the record size %d", len(data), recordSize)
	}
	n := len(data) / recordSize
	s := &Snapshot{Events: n, FirstTs: firstTs, LastTs: lastTs, recordSize: recordSize}
	if n > 0 {
		s.Chunks = []*Chunk{{buf: data, n: n, FirstTs: firstTs, LastTs: lastTs}}
	}
	return s, nil
}
