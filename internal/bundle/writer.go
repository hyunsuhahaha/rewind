package bundle

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"rewind/internal/event"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
	"rewind/internal/sysinfo"
	"rewind/internal/tracejoin"
	"rewind/internal/trigger"
)

type Limits struct {
	Dir              string
	MaxTotalBytes    int64   // global cap for all bundles
	MaxIncidentBytes int64   // cap per bundle (events are trimmed to fit)
	MaxCount         int     // max number of bundles kept
	MinFreeBytes     uint64  // never write if the filesystem would drop below this
	MinFreeRatio     float64 // ... or below this fraction free
}

func DefaultLimits(dir string) Limits {
	return Limits{Dir: dir, MaxTotalBytes: 1 << 30, MaxIncidentBytes: 128 << 20, MaxCount: 50,
		MinFreeBytes: 1 << 30, MinFreeRatio: 0.10}
}

type Input struct {
	ID           string
	DataOrigin   string
	Node         sysinfo.NodeInfo
	AgentVersion string
	Trigger      trigger.Trigger
	Related      []trigger.Trigger
	Pre, Post    *rolling.Snapshot
	FreezeMono   uint64
	EndMono      uint64
	EndReason    string
	Samples      []sampler.Sample
	Clock        []event.ClockPair
	Policy       any
	CaptureStats any
	Loss         Loss
	// State keyframes overlapping the incident (the last one before the
	// pre window is included as the reconstruction base).
	Keyframes []*snapshot.Keyframe
	// FrozenKeyframes is the compact, replayable live-store window. It takes
	// precedence over Keyframes and avoids expanding the full history at once.
	FrozenKeyframes *snapshot.WindowSnapshot
	KeyframeDelta   bool // encode keyframes as row-level deltas after the first
	// Seal: set when this input was read back from a raw seal
	Seal *SealInfo
	// Spans (feature trace_ingest) overlapping the incident, joined with the
	// events into traces.json; Host is the node's hostname for the join
	Spans []tracejoin.Span
	Host  string
}

// Traces is traces.json: every span held for the incident window with the
// kernel waits that overlap it (docs/trace-join.md).
type Traces struct {
	Summary tracejoin.Summary  `json:"summary"`
	Spans   []tracejoin.Joined `json:"spans"`
}

// AnalyzeFunc runs the investigation engine over a written (unpublished) bundle dir.
type AnalyzeFunc func(dir string) (any, string, error)

var ErrLowDisk = errors.New("insufficient free disk space; evidence persistence skipped to protect the host")

const estBytesPerEvent = 64 // conservative compressed size estimate used for pre-trimming

// analysisReserve: room kept under the per-incident cap for analysis.json and
// the manifest, which are written after the events.
const analysisReserve = 4 << 20

// eventBudget: compressed bytes for pre+post events under the per-incident
// cap after the analysis reserve and the side files (metrics, capture stats,
// keyframes, state summary), which are written first and measured. Events
// always keep a quarter of what the reserve leaves: a bundle without its
// events is not worth its keyframes, so side files that exhaust the cap make
// the bundle exceed it (floored=true; the overshoot is recorded).
func eventBudget(capBytes, sideBytes int64) (budget int64, floored bool) {
	avail := capBytes - analysisReserve
	if avail <= 0 {
		avail = capBytes / 2 // caps below the reserve (tests)
	}
	if avail-sideBytes < avail/4 {
		return avail / 4, true
	}
	return avail - sideBytes, false
}

// Write persists one incident. It is called off the collection path.
func Write(lim Limits, in Input, analyze AnalyzeFunc) (dir string, m Manifest, err error) {
	if err = os.MkdirAll(lim.Dir, 0o750); err != nil {
		return "", m, err
	}
	if err = checkDisk(lim, in); err != nil {
		return "", m, err
	}
	_ = Prune(lim, lim.MaxIncidentBytes) // make room first

	final := filepath.Join(lim.Dir, "incident-"+in.ID)
	tmp := filepath.Join(lim.Dir, ".tmp-incident-"+in.ID)
	_ = os.RemoveAll(tmp)
	if err = os.Mkdir(tmp, 0o750); err != nil {
		return "", m, err
	}

	cv := event.NewConverter(in.Clock)
	m = Manifest{
		SchemaVersion: SchemaVersion, EventSchemaVersion: event.SchemaVersion, IncidentID: in.ID,
		Status: StatusIncomplete, DataOrigin: in.DataOrigin, CreatedAt: time.Now().UTC(),
		AgentVersion: in.AgentVersion, Node: in.Node, Trigger: in.Trigger, RelatedSignals: in.Related,
		CapturePolicy: in.Policy, ClockSync: in.Clock, Loss: in.Loss,
	}
	if in.Seal != nil {
		si := *in.Seal
		si.MaterializedAt = m.CreatedAt
		m.Seal = &si
		m.CreatedAt = si.SealedAt // the incident's evidence time, for ordering
	}
	if m.RelatedSignals == nil {
		m.RelatedSignals = []trigger.Trigger{}
	}
	fail := func(e error) (string, Manifest, error) {
		m.Errors = append(m.Errors, e.Error())
		// keep what was written, clearly marked incomplete
		_ = writeJSON(filepath.Join(tmp, "manifest.json"), m)
		_ = os.Rename(tmp, final+".incomplete")
		return final + ".incomplete", m, e
	}

	// Partition by kernel timestamp, not by which buffer an event landed in:
	// events stamped just before the freeze can still be in flight in the BPF
	// ring buffer and be read into post chunks (and vice versa).
	preRecs, postRecs, moved := partition(in.Pre, in.Post, in.FreezeMono)
	if moved > 0 {
		m.Loss.Notes = append(m.Loss.Notes, fmt.Sprintf("%d events read across the freeze boundary were reassigned to pre/post by kernel timestamp (ring buffer delivery delay)", moved))
	}

	// Per-incident cap: the non-event files are written first and measured;
	// the events get what remains after a reserve for analysis.json and the
	// manifest (written last, their size is known only then).
	if err := writeJSON(filepath.Join(tmp, "metrics.json"), Metrics{
		Note:    "per-second samples from in-kernel histograms/counters and procfs; include events filtered out of the event stream",
		Samples: in.Samples}); err != nil {
		return fail(err)
	}
	if err := writeJSON(filepath.Join(tmp, "capture-stats.json"), in.CaptureStats); err != nil {
		return fail(err)
	}
	var side []FileEntry // after the event files, in this order
	names := []string{"metrics.json", "capture-stats.json"}
	frames, frameCount := snapshot.Frames(in.Keyframes), len(in.Keyframes)
	if in.FrozenKeyframes != nil {
		frames, frameCount = in.FrozenKeyframes.Walk, in.FrozenKeyframes.Len()
	}
	if frameCount > 0 {
		if err := writeKeyframeSource(filepath.Join(tmp, "state-keyframes.jsonl.gz"), frames, in.KeyframeDelta); err != nil {
			return fail(fmt.Errorf("write keyframes: %w", err))
		}
		evs := sockEvents(preRecs, postRecs)
		so, lost := in.Loss.KernelSampledOut["tcp_state"], in.Loss.KernelLost["tcp_state"]
		sum, err := snapshot.SummarizeSource(frames, evs, in.Trigger.TsMonoNs, so, lost)
		if err != nil {
			return fail(fmt.Errorf("summarize keyframes: %w", err))
		}
		if err := writeJSON(filepath.Join(tmp, "state-summary.json"), sum); err != nil {
			return fail(err)
		}
		names = append([]string{"state-keyframes.jsonl.gz"}, append(names, "state-summary.json")...)
	}
	if len(in.Spans) > 0 {
		j := tracejoin.Join(in.Spans, in.Host, tracejoin.Records(preRecs, postRecs), func(m uint64) int64 { return cv.Wall(m).UnixNano() })
		if err := writeJSON(filepath.Join(tmp, "traces.json"), Traces{Summary: tracejoin.Summarize(j), Spans: j}); err != nil {
			return fail(err)
		}
		names = append(names, "traces.json")
	}
	var sideBytes int64
	for _, n := range names {
		fe, err := fileEntry(filepath.Join(tmp, n))
		if err != nil {
			return fail(err)
		}
		side = append(side, fe)
		sideBytes += fe.Bytes
	}
	evBudget, floored := eventBudget(lim.MaxIncidentBytes, sideBytes)
	if floored {
		m.Loss.Notes = append(m.Loss.Notes, fmt.Sprintf("state/metrics files (%d bytes) leave less than the floor share for events under the per-incident cap (%d bytes); events keep %d bytes and the bundle may exceed the cap", sideBytes, lim.MaxIncidentBytes, evBudget))
	}
	maxPre := int(evBudget / 2 / estBytesPerEvent)
	maxPost := int(evBudget / 2 / estBytesPerEvent)
	preFE, preWin, truncPre, err := writeEvents(filepath.Join(tmp, "pre-events.jsonl.gz"), preRecs, cv, maxPre, evBudget/2)
	if err != nil {
		return fail(fmt.Errorf("write pre-events: %w", err))
	}
	postFE, postWin, truncPost, err := writeEvents(filepath.Join(tmp, "post-events.jsonl.gz"), postRecs, cv, maxPost, evBudget/2)
	if err != nil {
		return fail(fmt.Errorf("write post-events: %w", err))
	}
	m.Loss.TruncatedPreEvents, m.Loss.TruncatedPostEvents = truncPre, truncPost
	if truncPre+truncPost > 0 {
		m.Loss.Notes = append(m.Loss.Notes, fmt.Sprintf("per-incident size cap (%d bytes) trimmed %d oldest pre and %d newest post events", lim.MaxIncidentBytes, truncPre, truncPost))
	}

	// Pre window = oldest kept event .. freeze (not "trigger - 120s").
	preWin.ToMonoNs = in.FreezeMono
	if preWin.FromMonoNs == 0 {
		preWin.FromMonoNs = in.FreezeMono
	}
	postWin.FromMonoNs = in.FreezeMono
	postWin.ToMonoNs = in.EndMono
	for _, w := range []*Window{&preWin, &postWin} {
		w.FromWall, w.ToWall = cv.WallString(w.FromMonoNs), cv.WallString(w.ToMonoNs)
		if w.ToMonoNs > w.FromMonoNs {
			w.Seconds = float64(w.ToMonoNs-w.FromMonoNs) / 1e9
		}
	}
	m.Observation = Observation{Pre: preWin, Post: postWin, EndReason: in.EndReason}
	if len(in.Samples) > 0 {
		m.Observation.SamplesFromMonoNs = in.Samples[0].TsMonoNs
		m.Observation.SamplesToMonoNs = in.Samples[len(in.Samples)-1].TsMonoNs
	}

	m.Files = append([]FileEntry{preFE, postFE}, side...)
	// manifest must exist (incomplete) before analysis reads the dir
	if err := writeJSON(filepath.Join(tmp, "manifest.json"), m); err != nil {
		return fail(err)
	}
	if analyze != nil {
		res, _, aerr := analyze(tmp)
		if aerr != nil {
			m.Errors = append(m.Errors, "analysis: "+aerr.Error())
		} else if err := writeJSON(filepath.Join(tmp, "analysis.json"), res); err != nil {
			return fail(err)
		} else if fe, err := fileEntry(filepath.Join(tmp, "analysis.json")); err == nil {
			m.Files = append(m.Files, fe)
		}
	}
	var total int64
	for _, f := range m.Files {
		total += f.Bytes
	}
	if lim.MaxIncidentBytes > 0 && total > lim.MaxIncidentBytes {
		m.Loss.SizeCapOvershootBytes = total - lim.MaxIncidentBytes
		m.Loss.Notes = append(m.Loss.Notes, fmt.Sprintf("bundle files total %d bytes, %d over the per-incident cap (%d bytes; manifest not counted)", total, total-lim.MaxIncidentBytes, lim.MaxIncidentBytes))
	}
	m.Status = StatusComplete
	if err := writeJSON(filepath.Join(tmp, "manifest.json"), m); err != nil {
		return fail(err)
	}
	if err := syncDir(tmp); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return fail(err)
	}
	_ = syncDir(lim.Dir)
	_ = Prune(lim, 0)
	return final, m, nil
}

func checkDisk(lim Limits, in Input) error {
	free, total, err := sysinfo.DiskFree(lim.Dir)
	if err != nil {
		return err
	}
	need := uint64(estBytesPerEvent * (eventsOf(in.Pre) + eventsOf(in.Post)))
	if free < need+lim.MinFreeBytes || (total > 0 && float64(free-min(free, need))/float64(total) < lim.MinFreeRatio) {
		return fmt.Errorf("%w (free=%d total=%d need~%d)", ErrLowDisk, free, total, need)
	}
	return nil
}

func eventsOf(s *rolling.Snapshot) int {
	if s == nil {
		return 0
	}
	return s.Events
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// writeEvents sorts by monotonic timestamp (ring buffer order is only
// approximately time-ordered across CPUs) and writes gzip'd JSONL.
func partition(pre, post *rolling.Snapshot, freeze uint64) (a, b []event.Record, moved int) {
	n := func(s *rolling.Snapshot) int {
		if s == nil {
			return 0
		}
		return s.Events
	}
	a = make([]event.Record, 0, n(pre))
	b = make([]event.Record, 0, n(post))
	if pre != nil {
		pre.Each(func(r []byte) {
			if event.Record(r).Ts() < freeze {
				a = append(a, event.Record(r))
			} else {
				b = append(b, event.Record(r))
				moved++
			}
		})
	}
	if post != nil {
		post.Each(func(r []byte) {
			if event.Record(r).Ts() < freeze {
				a = append(a, event.Record(r))
				moved++
			} else {
				b = append(b, event.Record(r))
			}
		})
	}
	return a, b, moved
}

// writeEvents writes recs (sorted by kernel timestamp) as gzip'd JSON lines,
// keeping at most maxEvents events and about maxBytes compressed bytes. When
// it has to drop events it drops the ones farthest from the trigger: the
// oldest pre events, the newest post events. It returns the number dropped.
func writeEvents(path string, recs []event.Record, cv *event.Converter, maxEvents int, maxBytes int64) (FileEntry, Window, int, error) {
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].Ts() < recs[j].Ts() })
	trunc := 0
	isPre := filepath.Base(path) == "pre-events.jsonl.gz"
	if len(recs) > maxEvents {
		trunc = len(recs) - maxEvents
		if isPre {
			recs = recs[trunc:] // keep events closest to the trigger
		} else {
			recs = recs[:maxEvents]
		}
	}
	// The byte cap can only be checked while encoding, oldest first, so a pre
	// stream that overflows it would lose its NEWEST events (the ones next to
	// the trigger). When that happens, re-encode only the newest events that
	// fit at the observed compressed size per event, with a 10% margin.
	start := 0
	for attempt := 0; ; attempt++ {
		fe, win, n, capped, err := encodeEvents(path, recs[start:], cv, maxBytes)
		if err != nil || !capped || !isPre || attempt == 3 || n == 0 {
			return fe, win, trunc + start + (len(recs) - start - n), err
		}
		perEvent := float64(fe.Bytes) / float64(n)
		keep := int(float64(maxBytes) / perEvent * 0.9)
		keep = max(1, min(keep, n-1))
		start = len(recs) - keep
		if err := os.Remove(path); err != nil {
			return fe, win, trunc, err
		}
	}
}

// encodeEvents writes recs in order until about maxBytes compressed bytes
// were written. It returns how many it wrote and whether the cap stopped it.
func encodeEvents(path string, recs []event.Record, cv *event.Converter, maxBytes int64) (FileEntry, Window, int, bool, error) {
	fe := FileEntry{Name: filepath.Base(path)}
	var win Window
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return fe, win, 0, false, err
	}
	defer f.Close()
	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(f, h)}
	gz, _ := gzip.NewWriterLevel(cw, gzip.BestSpeed)
	bw := bufio.NewWriterSize(gz, 256<<10)
	enc := json.NewEncoder(bw)

	capped := false
	for i, r := range recs {
		if cw.n > maxBytes {
			capped = true
			break
		}
		if err := enc.Encode(event.Decode(r, uint64(i), cv.WallString(r.Ts()))); err != nil {
			return fe, win, int(win.Events), capped, err
		}
		if win.FromMonoNs == 0 {
			win.FromMonoNs = r.Ts()
		}
		win.Events++
	}
	if err := bw.Flush(); err != nil {
		return fe, win, int(win.Events), capped, err
	}
	if err := gz.Close(); err != nil {
		return fe, win, int(win.Events), capped, err
	}
	if err := f.Sync(); err != nil {
		return fe, win, int(win.Events), capped, err
	}
	fe.Bytes, fe.SHA256, fe.Events = cw.n, hex.EncodeToString(h.Sum(nil)), win.Events
	return fe, win, int(win.Events), capped, nil
}

func writeJSON(path string, v any) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func fileEntry(path string) (FileEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return FileEntry{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return FileEntry{}, err
	}
	return FileEntry{Name: filepath.Base(path), Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// RecoverPartial marks bundles left half-written by a crash as incomplete.
func RecoverPartial(dir string) []string {
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() && strings.HasPrefix(name, sealTmpPrefix) {
			// a seal interrupted before its rename has no trailer and
			// cannot be verified: nothing in it is usable evidence
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if !e.IsDir() || len(name) < 14 || name[:14] != ".tmp-incident-" {
			continue
		}
		src := filepath.Join(dir, name)
		dst := filepath.Join(dir, name[5:]+".incomplete")
		mp := filepath.Join(src, "manifest.json")
		var m Manifest
		if b, err := os.ReadFile(mp); err == nil {
			_ = json.Unmarshal(b, &m)
		}
		m.Status = StatusIncomplete
		m.IncidentID = name[14:]
		m.Errors = append(m.Errors, "agent stopped while this bundle was being persisted")
		_ = writeJSON(mp, m)
		if os.Rename(src, dst) == nil {
			out = append(out, dst)
		}
	}
	return out
}

func writeKeyframeSource(path string, source snapshot.FrameSource, delta bool) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	gz, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
	bw := bufio.NewWriterSize(gz, 256<<10)
	err = snapshot.EncodeSource(bw, source, delta)
	if e := bw.Flush(); err == nil {
		err = e
	}
	if e := gz.Close(); err == nil {
		err = e
	}
	if e := f.Sync(); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// sockEvents extracts TCP state transitions (time-ordered) for reconstruction.
func sockEvents(sets ...[]event.Record) []snapshot.SockEvent {
	var out []snapshot.SockEvent
	for _, recs := range sets {
		for _, r := range recs {
			if r.Type() != event.TypeTCPState {
				continue
			}
			out = append(out, snapshot.SockEvent{Ts: r.Ts(), Sk: r.SkAddr(), Family: r.Family(),
				Src: r.SAddrIP(), SPort: r.SPort(), Dst: r.DAddrIP(), DPort: r.DPort(), Old: r.TCPState(), New: r.TCPNewSt()})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Ts < out[j].Ts })
	return out
}
