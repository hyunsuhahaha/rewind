package bundle

// Raw seal: persist an incident's evidence at incident time without decoding
// it, and turn it into a bundle later (materialise).
//
// Write does all the work of a bundle at once, on the node, right after the
// capture: every 104-byte kernel record becomes a JSON line with a wall-clock
// time, everything is gzip'd, each file is fsync'd, keyframe deltas are
// replayed several times, and the investigation engine runs. The node is
// usually still in the incident at that point (docs/design.md 2.8, 2.9).
//
// Seal writes what the agent already holds in memory, as it is: the frozen
// event chunks (fixed-size binary records), the compact keyframe window (one
// base table plus row deltas), and the small metadata (samples, clock pairs,
// policy, loss counters) as JSON. One file, one fsync, one rename. Decoding,
// keyframe replay, summaries and analysis happen in Materialize, which runs
// when the node is quiet, when the incident is first opened, or on another
// machine (`rewind materialize`). Materialize calls Write on the sealed input,
// so a materialised bundle is the bundle Write would have produced.
//
// File layout (little endian):
//
//	"RWSEAL01" | flags u8 (bit 0: body is DEFLATE-compressed)
//	body: sections { kind u8 | len u64 | bytes }..., kind 0 ends the body
//	trailer: "RWSEALEND" | sha256 of every byte before the trailer

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rewind/internal/event"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
	"rewind/internal/sysinfo"
	"rewind/internal/trigger"
)

const (
	sealMagic      = "RWSEAL01"
	sealTrailer    = "RWSEALEND"
	sealPrefix     = "sealed-incident-"
	sealSuffix     = ".rwseal"
	sealTmpPrefix  = ".tmp-sealed-incident-"
	sealLateSuffix = ".late-signals.jsonl"
	flagDeflate    = 1

	secEnd       = 0
	secMeta      = 1
	secPre       = 2
	secPost      = 3
	secWindow    = 4 // frozen keyframe window (compact entries)
	secKeyframes = 5 // materialised keyframes (non-frozen path)
	secSpans     = 6 // trace spans (JSON), feature trace_ingest
)

// SealInfo describes the raw seal a bundle was materialised from.
type SealInfo struct {
	SealedAt       time.Time `json:"sealed_at"`
	SealBytes      int64     `json:"seal_bytes"`
	Compressed     bool      `json:"compressed"`
	MaterializedAt time.Time `json:"materialized_at"`
	// dynamic seal: the mode chosen for this incident, why, and how long the
	// evidence was held in memory before it was written (disk saturated)
	Mode        string  `json:"mode,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	HeldSeconds float64 `json:"held_seconds,omitempty"`
}

// SealOptions: Compress trades CPU at incident time for fewer bytes on disk
// (DEFLATE level 1 over the binary records; still no per-record decoding).
type SealOptions struct {
	Compress bool
	// recorded in the seal and the bundle manifest (see SealInfo)
	Mode        string
	Reason      string
	HeldSeconds float64
}

// sealMeta is everything in Input except the bulk sections.
type sealMeta struct {
	ID            string            `json:"id"`
	SealedAt      time.Time         `json:"sealed_at"`
	DataOrigin    string            `json:"data_origin"`
	Node          sysinfo.NodeInfo  `json:"node"`
	AgentVersion  string            `json:"agent_version"`
	Trigger       trigger.Trigger   `json:"trigger"`
	Related       []trigger.Trigger `json:"related"`
	FreezeMono    uint64            `json:"freeze_mono"`
	EndMono       uint64            `json:"end_mono"`
	EndReason     string            `json:"end_reason"`
	Samples       []sampler.Sample  `json:"samples"`
	Clock         []event.ClockPair `json:"clock"`
	Policy        json.RawMessage   `json:"policy"`
	CaptureStats  json.RawMessage   `json:"capture_stats"`
	Loss          Loss              `json:"loss"`
	KeyframeDelta bool              `json:"keyframe_delta"`
	RecordSize    int               `json:"record_size"`
	Pre           snapMeta          `json:"pre"`
	Post          snapMeta          `json:"post"`
	Mode          string            `json:"mode,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	HeldSeconds   float64           `json:"held_seconds,omitempty"`
	Host          string            `json:"host,omitempty"`
}

type snapMeta struct {
	Events  int    `json:"events"`
	FirstTs uint64 `json:"first_ts"`
	LastTs  uint64 `json:"last_ts"`
}

func metaOf(s *rolling.Snapshot) snapMeta {
	if s == nil {
		return snapMeta{}
	}
	return snapMeta{Events: s.Events, FirstTs: s.FirstTs, LastTs: s.LastTs}
}

// SealPath is where the raw seal of incident id lives under dir.
func SealPath(dir, id string) string { return filepath.Join(dir, sealPrefix+id+sealSuffix) }

// LateSignalsPath: signals that arrive after the seal (cooldown) are appended
// here and moved into the bundle when it is materialised.
func LateSignalsPath(sealPath string) string { return sealPath + sealLateSuffix }

// IsSealPath tells a raw seal from a bundle directory.
func IsSealPath(p string) bool {
	b := filepath.Base(p)
	return strings.HasPrefix(b, sealPrefix) && strings.HasSuffix(b, sealSuffix)
}

// FindSealed resolves an incident id to its raw seal, if one is pending.
func FindSealed(root, id string) (string, bool) {
	if !ValidID(id) {
		return "", false
	}
	p := SealPath(root, id)
	if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
		return p, true
	}
	return "", false
}

// PendingSeals lists raw seals not yet materialised, oldest first.
func PendingSeals(root string) []string {
	ents, _ := os.ReadDir(root)
	var out []string
	for _, e := range ents {
		if e.Type().IsRegular() && IsSealPath(e.Name()) {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	// names are random ids; order by modification time
	sortByMtime(out)
	return out
}

func sortByMtime(paths []string) {
	mt := make(map[string]time.Time, len(paths))
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			mt[p] = st.ModTime()
		}
	}
	for i := 1; i < len(paths); i++ {
		for j := i; j > 0 && mt[paths[j]].Before(mt[paths[j-1]]); j-- {
			paths[j], paths[j-1] = paths[j-1], paths[j]
		}
	}
}

func sealDiskNeed(in Input) uint64 {
	n := uint64(1 << 20) // metadata + keyframe window, generously
	for _, s := range []*rolling.Snapshot{in.Pre, in.Post} {
		if s != nil {
			n += uint64(s.RecordBytes())
		}
	}
	return n
}

// Seal writes the raw evidence of one incident. It does no per-record work:
// the cost is the bytes held in memory plus one fsync.
func Seal(lim Limits, in Input, opt SealOptions) (path string, info SealInfo, err error) {
	if err = os.MkdirAll(lim.Dir, 0o750); err != nil {
		return "", info, err
	}
	if !ValidID(in.ID) {
		return "", info, fmt.Errorf("seal: invalid incident id %q", in.ID)
	}
	free, total, derr := sysinfo.DiskFree(lim.Dir)
	if derr != nil {
		return "", info, derr
	}
	need := sealDiskNeed(in)
	if free < need+lim.MinFreeBytes || (total > 0 && float64(free-min(free, need))/float64(total) < lim.MinFreeRatio) {
		return "", info, fmt.Errorf("%w (free=%d total=%d need~%d)", ErrLowDisk, free, total, need)
	}

	info = SealInfo{SealedAt: time.Now().UTC(), Compressed: opt.Compress, Mode: opt.Mode, Reason: opt.Reason, HeldSeconds: opt.HeldSeconds}
	meta := sealMeta{
		ID: in.ID, SealedAt: info.SealedAt, DataOrigin: in.DataOrigin, Node: in.Node, AgentVersion: in.AgentVersion,
		Trigger: in.Trigger, Related: in.Related, FreezeMono: in.FreezeMono, EndMono: in.EndMono, EndReason: in.EndReason,
		Samples: in.Samples, Clock: in.Clock, Loss: in.Loss, KeyframeDelta: in.KeyframeDelta,
		RecordSize: event.RecordSize, Pre: metaOf(in.Pre), Post: metaOf(in.Post),
		Mode: opt.Mode, Reason: opt.Reason, HeldSeconds: opt.HeldSeconds, Host: in.Host,
	}
	if in.Pre != nil && in.Pre.RecordSize() > 0 {
		meta.RecordSize = in.Pre.RecordSize()
	}
	if meta.Policy, err = json.Marshal(in.Policy); err != nil {
		return "", info, fmt.Errorf("seal policy: %w", err)
	}
	if meta.CaptureStats, err = json.Marshal(in.CaptureStats); err != nil {
		return "", info, fmt.Errorf("seal capture stats: %w", err)
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return "", info, err
	}
	var kf bytes.Buffer
	kfKind := 0
	switch {
	case in.FrozenKeyframes != nil:
		kfKind = secWindow
		err = in.FrozenKeyframes.EncodeSealed(&kf)
	case len(in.Keyframes) > 0:
		kfKind = secKeyframes
		err = snapshot.EncodeSealedFrames(&kf, in.Keyframes)
	}
	if err != nil {
		return "", info, fmt.Errorf("seal keyframes: %w", err)
	}

	tmp := filepath.Join(lim.Dir, sealTmpPrefix+in.ID)
	final := SealPath(lim.Dir, in.ID)
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return "", info, err
	}
	fail := func(e error) (string, SealInfo, error) {
		f.Close()
		_ = os.Remove(tmp)
		return "", info, e
	}
	h := sha256.New()
	disk := &countWriter{w: io.MultiWriter(f, h)}
	if _, err := disk.Write(append([]byte(sealMagic), flagsOf(opt))); err != nil {
		return fail(err)
	}
	var fw *flate.Writer
	var body io.Writer = disk
	if opt.Compress {
		fw, _ = flate.NewWriter(disk, flate.BestSpeed)
		body = fw
	}
	bw := bufio.NewWriterSize(body, 1<<20)
	sw := sectionWriter{w: bw}
	sw.bytes(secMeta, metaJSON)
	sw.snapshot(secPre, in.Pre)
	sw.snapshot(secPost, in.Post)
	if kfKind != 0 {
		sw.bytes(kfKind, kf.Bytes())
	}
	if len(in.Spans) > 0 {
		b, err := json.Marshal(in.Spans)
		if err != nil {
			return fail(err)
		}
		sw.bytes(secSpans, b)
	}
	sw.header(secEnd, 0)
	if sw.err != nil {
		return fail(sw.err)
	}
	if err := bw.Flush(); err != nil {
		return fail(err)
	}
	if fw != nil {
		if err := fw.Close(); err != nil {
			return fail(err)
		}
	}
	if _, err := f.Write(append([]byte(sealTrailer), h.Sum(nil)...)); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", info, err
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return "", info, err
	}
	_ = syncDir(lim.Dir)
	info.SealBytes = disk.n + int64(len(sealTrailer)+sha256.Size)
	return final, info, nil
}

func flagsOf(opt SealOptions) byte {
	if opt.Compress {
		return flagDeflate
	}
	return 0
}

type sectionWriter struct {
	w   io.Writer
	err error
}

func (s *sectionWriter) header(kind int, n int64) {
	if s.err != nil {
		return
	}
	var h [9]byte
	h[0] = byte(kind)
	binary.LittleEndian.PutUint64(h[1:], uint64(n))
	_, s.err = s.w.Write(h[:])
}

func (s *sectionWriter) bytes(kind int, b []byte) {
	s.header(kind, int64(len(b)))
	if s.err == nil {
		_, s.err = s.w.Write(b)
	}
}

func (s *sectionWriter) snapshot(kind int, snap *rolling.Snapshot) {
	if snap == nil {
		s.header(kind, 0)
		return
	}
	s.header(kind, snap.RecordBytes())
	if s.err == nil {
		_, s.err = snap.WriteRecords(s.w)
	}
}

// ErrSealCorrupt: the seal's checksum or structure does not match.
var ErrSealCorrupt = errors.New("raw seal is corrupt or truncated")

// ReadSeal verifies a raw seal and rebuilds the Input it was written from.
func ReadSeal(path string) (Input, SealInfo, error) {
	var in Input
	var info SealInfo
	raw, err := os.ReadFile(path)
	if err != nil {
		return in, info, err
	}
	tl := len(sealTrailer) + sha256.Size
	if len(raw) < len(sealMagic)+1+tl || string(raw[:len(sealMagic)]) != sealMagic {
		return in, info, ErrSealCorrupt
	}
	payload, trailer := raw[:len(raw)-tl], raw[len(raw)-tl:]
	sum := sha256.Sum256(payload)
	if string(trailer[:len(sealTrailer)]) != sealTrailer || !bytes.Equal(trailer[len(sealTrailer):], sum[:]) {
		return in, info, ErrSealCorrupt
	}
	flags := payload[len(sealMagic)]
	body := payload[len(sealMagic)+1:]
	if flags&flagDeflate != 0 {
		if body, err = io.ReadAll(flate.NewReader(bytes.NewReader(body))); err != nil {
			return in, info, fmt.Errorf("%w: %v", ErrSealCorrupt, err)
		}
	}
	secs, err := parseSections(body)
	if err != nil {
		return in, info, err
	}
	var meta sealMeta
	if err := json.Unmarshal(secs[secMeta], &meta); err != nil {
		return in, info, fmt.Errorf("%w: meta: %v", ErrSealCorrupt, err)
	}
	if in.Pre, err = rolling.SnapshotFromBytes(meta.RecordSize, secs[secPre], meta.Pre.FirstTs, meta.Pre.LastTs); err != nil {
		return in, info, err
	}
	if in.Post, err = rolling.SnapshotFromBytes(meta.RecordSize, secs[secPost], meta.Post.FirstTs, meta.Post.LastTs); err != nil {
		return in, info, err
	}
	if in.Pre.Events != meta.Pre.Events || in.Post.Events != meta.Post.Events {
		return in, info, fmt.Errorf("%w: event counts do not match the metadata", ErrSealCorrupt)
	}
	if b, ok := secs[secWindow]; ok {
		if in.FrozenKeyframes, err = snapshot.DecodeSealedWindow(bytes.NewReader(b)); err != nil {
			return in, info, fmt.Errorf("%w: keyframes: %v", ErrSealCorrupt, err)
		}
	}
	if b, ok := secs[secKeyframes]; ok {
		if in.Keyframes, err = snapshot.DecodeSealedFrames(bytes.NewReader(b)); err != nil {
			return in, info, fmt.Errorf("%w: keyframes: %v", ErrSealCorrupt, err)
		}
	}
	in.ID, in.DataOrigin, in.Node, in.AgentVersion = meta.ID, meta.DataOrigin, meta.Node, meta.AgentVersion
	in.Trigger, in.Related, in.FreezeMono, in.EndMono, in.EndReason = meta.Trigger, meta.Related, meta.FreezeMono, meta.EndMono, meta.EndReason
	in.Samples, in.Clock, in.Loss, in.KeyframeDelta = meta.Samples, meta.Clock, meta.Loss, meta.KeyframeDelta
	in.Policy, in.CaptureStats, in.Host = meta.Policy, meta.CaptureStats, meta.Host
	if b, ok := secs[secSpans]; ok {
		if err := json.Unmarshal(b, &in.Spans); err != nil {
			return in, info, fmt.Errorf("%w: spans: %v", ErrSealCorrupt, err)
		}
	}
	info.SealedAt, info.SealBytes, info.Compressed = meta.SealedAt, int64(len(raw)), flags&flagDeflate != 0
	info.Mode, info.Reason, info.HeldSeconds = meta.Mode, meta.Reason, meta.HeldSeconds
	in.Seal = &info
	return in, info, nil
}

func parseSections(body []byte) (map[int][]byte, error) {
	secs := map[int][]byte{}
	for {
		if len(body) < 9 {
			return nil, fmt.Errorf("%w: section header", ErrSealCorrupt)
		}
		kind, n := int(body[0]), binary.LittleEndian.Uint64(body[1:9])
		body = body[9:]
		if kind == secEnd {
			if _, ok := secs[secMeta]; !ok {
				return nil, fmt.Errorf("%w: no metadata", ErrSealCorrupt)
			}
			return secs, nil
		}
		if n > uint64(len(body)) {
			return nil, fmt.Errorf("%w: section %d length", ErrSealCorrupt, kind)
		}
		secs[kind] = body[:n:n]
		body = body[n:]
	}
}

// readSealMeta reads only the metadata section (for listings).
func readSealMeta(path string) (sealMeta, error) {
	var meta sealMeta
	f, err := os.Open(path)
	if err != nil {
		return meta, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	hdr := make([]byte, len(sealMagic)+1)
	if _, err := io.ReadFull(br, hdr); err != nil || string(hdr[:len(sealMagic)]) != sealMagic {
		return meta, ErrSealCorrupt
	}
	var r io.Reader = br
	if hdr[len(sealMagic)]&flagDeflate != 0 {
		r = flate.NewReader(br)
	}
	var sh [9]byte
	if _, err := io.ReadFull(r, sh[:]); err != nil || sh[0] != secMeta {
		return meta, ErrSealCorrupt
	}
	n := binary.LittleEndian.Uint64(sh[1:])
	if n > 64<<20 {
		return meta, ErrSealCorrupt
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return meta, ErrSealCorrupt
	}
	err = json.Unmarshal(b, &meta)
	return meta, err
}

func sealSummary(path string) Summary {
	s := Summary{Dir: path, Status: StatusSealed}
	if st, err := os.Stat(path); err == nil {
		s.Bytes = st.Size()
	}
	meta, err := readSealMeta(path)
	if err != nil {
		s.ID = strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), sealPrefix), sealSuffix)
		s.Status, s.Error = StatusIncomplete, err.Error()
		return s
	}
	s.ID, s.DataOrigin, s.CreatedAt = meta.ID, meta.DataOrigin, meta.SealedAt
	s.Node, s.TriggerType, s.TriggerWall = meta.Node.Hostname, meta.Trigger.Type, meta.Trigger.TsWall
	s.Events = meta.Pre.Events + meta.Post.Events
	if meta.FreezeMono > meta.Pre.FirstTs && meta.Pre.FirstTs > 0 {
		s.PreSeconds = float64(meta.FreezeMono-meta.Pre.FirstTs) / 1e9
	}
	if meta.EndMono > meta.FreezeMono {
		s.PostSeconds = float64(meta.EndMono-meta.FreezeMono) / 1e9
	}
	return s
}

var matLocks sync.Map // seal path -> *sync.Mutex

// Materialize turns a raw seal into a bundle (Write on the sealed input,
// including analysis) and removes the seal. Concurrent calls for the same
// seal wait for each other; the loser finds the bundle already there.
func Materialize(lim Limits, sealPath string, analyze AnalyzeFunc) (string, Manifest, error) {
	mu, _ := matLocks.LoadOrStore(sealPath, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()

	id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(sealPath), sealPrefix), sealSuffix)
	if d, ok := Find(lim.Dir, id); ok && !strings.HasSuffix(d, ".incomplete") {
		m, err := ReadManifest(d)
		removeSeal(sealPath)
		return d, m, err
	}
	in, _, err := ReadSeal(sealPath)
	if err != nil {
		return "", Manifest{}, err
	}
	if in.ID != id {
		return "", Manifest{}, fmt.Errorf("%w: seal file name does not match incident id %s", ErrSealCorrupt, in.ID)
	}
	dir, m, err := Write(lim, in, analyze)
	if err != nil {
		// keep the seal: the evidence is still there and can be retried
		if strings.HasSuffix(dir, ".incomplete") {
			_ = os.RemoveAll(dir)
		}
		return "", m, err
	}
	moveLateSignals(LateSignalsPath(sealPath), filepath.Join(dir, "late-signals.jsonl"))
	removeSeal(sealPath)
	return dir, m, nil
}

func removeSeal(p string) {
	_ = os.Remove(p)
	_ = os.Remove(LateSignalsPath(p))
}

func moveLateSignals(src, dst string) {
	b, err := os.ReadFile(src)
	if err != nil || len(b) == 0 {
		return
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(b)
}

// MaterializeAll materialises every pending seal under lim.Dir, oldest first.
func MaterializeAll(lim Limits, analyze AnalyzeFunc) (dirs []string, errs []error) {
	for _, p := range PendingSeals(lim.Dir) {
		d, _, err := Materialize(lim, p, analyze)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(p), err))
			continue
		}
		dirs = append(dirs, d)
	}
	return dirs, errs
}
