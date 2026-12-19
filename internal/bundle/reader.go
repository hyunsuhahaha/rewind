package bundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"rewind/internal/event"
	"rewind/internal/sampler"
)

var idRe = regexp.MustCompile(`^[0-9a-f-]{36}$`)

// ValidID guards path construction from API input.
func ValidID(id string) bool { return idRe.MatchString(id) }

func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(b, &m)
	return m, err
}

func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func ReadMetrics(dir string) (Metrics, error) {
	var m Metrics
	err := ReadJSON(filepath.Join(dir, "metrics.json"), &m)
	return m, err
}

// ReadEvents streams events from a .jsonl.gz file; fn returns false to stop.
func ReadEvents(path string, fn func(e event.JSON) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e event.JSON
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		if !fn(e) {
			return nil
		}
	}
	return sc.Err()
}

// Find resolves an incident id to its directory (complete or incomplete).
func Find(root, id string) (string, bool) {
	if !ValidID(id) {
		return "", false
	}
	for _, n := range []string{"incident-" + id, "incident-" + id + ".incomplete"} {
		p := filepath.Join(root, n)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p, true
		}
	}
	return "", false
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// List returns bundle summaries, newest first.
func List(root string) []Summary {
	ents, _ := os.ReadDir(root)
	var out []Summary
	for _, e := range ents {
		if e.Type().IsRegular() && IsSealPath(e.Name()) {
			out = append(out, sealSummary(filepath.Join(root, e.Name())))
			continue
		}
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "incident-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		s := Summary{Dir: dir, Bytes: dirSize(dir)}
		m, err := ReadManifest(dir)
		if err != nil {
			s.ID = strings.TrimSuffix(strings.TrimPrefix(e.Name(), "incident-"), ".incomplete")
			s.Status = StatusIncomplete
			s.Error = err.Error()
			out = append(out, s)
			continue
		}
		s.ID, s.Status, s.DataOrigin, s.CreatedAt = m.IncidentID, m.Status, m.DataOrigin, m.CreatedAt
		s.Node, s.TriggerType, s.TriggerWall = m.Node.Hostname, m.Trigger.Type, m.Trigger.TsWall
		s.PreSeconds, s.PostSeconds = m.Observation.Pre.Seconds, m.Observation.Post.Seconds
		s.Events = m.Observation.Pre.Events + m.Observation.Post.Events
		for _, v := range m.Loss.KernelLost {
			s.EventLoss += v
		}
		s.EventLoss += m.Loss.UserspaceDropped + m.Loss.PostBudgetDropped
		var a struct {
			Verdict    string `json:"verdict"`
			Candidates []struct {
				Title    string  `json:"title"`
				Verdict  string  `json:"verdict"`
				Category string  `json:"category"`
				Score    float64 `json:"score"`
			} `json:"candidates"`
		}
		if ReadJSON(filepath.Join(dir, "analysis.json"), &a) == nil && len(a.Candidates) > 0 {
			c := a.Candidates[0]
			s.TopCandidate = c.Title + " (" + c.Verdict + ")"
			s.TopTitle, s.TopVerdict, s.TopCategory, s.TopScore, s.Verdict = c.Title, c.Verdict, c.Category, c.Score, a.Verdict
		}
		if strings.HasSuffix(e.Name(), ".incomplete") {
			s.Status = StatusIncomplete
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Prune deletes oldest bundles (raw seals count as bundles) until total+reserve <= MaxTotalBytes and the
// count limit holds. Incomplete bundles are pruned first.
func Prune(lim Limits, reserve int64) []string {
	all := List(lim.Dir)
	sort.Slice(all, func(i, j int) bool {
		// incomplete first; a pending raw seal is complete evidence
		if (all[i].Status == StatusIncomplete) != (all[j].Status == StatusIncomplete) {
			return all[i].Status == StatusIncomplete
		}
		return all[i].CreatedAt.Before(all[j].CreatedAt)
	})
	var total int64
	for _, s := range all {
		total += s.Bytes
	}
	var removed []string
	for len(all) > 0 && (total+reserve > lim.MaxTotalBytes || len(all) > lim.MaxCount) {
		s := all[0]
		all = all[1:]
		if IsSealPath(s.Dir) {
			_ = os.Remove(LateSignalsPath(s.Dir))
		}
		if err := os.RemoveAll(s.Dir); err == nil {
			total -= s.Bytes
			removed = append(removed, s.ID)
		}
	}
	return removed
}

type CheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type VerifyResult struct {
	IncidentID string        `json:"incident_id"`
	OK         bool          `json:"ok"`
	Checks     []CheckResult `json:"checks"`
}

// Verify recomputes checksums and cross-checks raw events against the
// manifest and the per-second aggregates.
func Verify(dir string) VerifyResult {
	m, err := ReadManifest(dir)
	r := VerifyResult{IncidentID: m.IncidentID, OK: true}
	add := func(name string, ok bool, detail string) {
		r.Checks = append(r.Checks, CheckResult{name, ok, detail})
		if !ok {
			r.OK = false
		}
	}
	if err != nil {
		add("manifest", false, err.Error())
		return r
	}
	add("status", m.Status == StatusComplete, m.Status)
	for _, fe := range m.Files {
		f, err := os.Open(filepath.Join(dir, fe.Name))
		if err != nil {
			add("checksum:"+fe.Name, false, err.Error())
			continue
		}
		h := sha256.New()
		n, _ := io.Copy(h, f)
		f.Close()
		sum := hex.EncodeToString(h.Sum(nil))
		add("checksum:"+fe.Name, sum == fe.SHA256 && n == fe.Bytes, fmt.Sprintf("bytes=%d sha256=%s…", n, sum[:12]))
	}
	for _, phase := range []struct {
		file string
		win  Window
	}{{"pre-events.jsonl.gz", m.Observation.Pre}, {"post-events.jsonl.gz", m.Observation.Post}} {
		n, outOfWindow, unsorted := 0, 0, 0
		var last uint64
		err := ReadEvents(filepath.Join(dir, phase.file), func(e event.JSON) bool {
			n++
			if e.TsMonoNs < phase.win.FromMonoNs || e.TsMonoNs > phase.win.ToMonoNs {
				outOfWindow++
			}
			if e.TsMonoNs < last {
				unsorted++
			}
			last = e.TsMonoNs
			return true
		})
		if err != nil {
			add("events:"+phase.file, false, err.Error())
			continue
		}
		add("count:"+phase.file, n == phase.win.Events, fmt.Sprintf("raw=%d manifest=%d", n, phase.win.Events))
		add("window:"+phase.file, outOfWindow == 0, fmt.Sprintf("%d events outside [from,to]", outOfWindow))
		add("order:"+phase.file, unsorted == 0, fmt.Sprintf("%d out-of-order events", unsorted))
	}
	// aggregate consistency: no event is emitted without being seen.
	if met, err := ReadMetrics(dir); err == nil {
		ok, detail := emittedWithinSeen(met.Samples)
		add("aggregate:emitted<=seen", ok, detail)
	}
	return r
}

// Export writes the bundle directory as a tar.gz stream.
func Export(dir string, w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	base := filepath.Base(dir)
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		hdr := &tar.Header{Name: base + "/" + filepath.ToSlash(rel), Mode: 0o640, Size: fi.Size(), ModTime: fi.ModTime()}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// emittedWithinSeen checks emitted <= seen on the kernel counters.
//
// Samples carry cumulative counters (seen_total, emitted_total) read so that
// the inequality is exact in every sample (kbpf.ReadStats): any violation is
// a real accounting error. Older bundles have only the per-interval deltas.
// Their window sums are off by the events that ran between two map lookups
// at the window edges (seen and emitted are read separately), which made
// this check fail by 1-18 events in ~1M when every event is emitted
// (experiment O). For those the sum may exceed seen by at most twice the
// largest per-sample excess, and the detail says the check is approximate.
func emittedWithinSeen(samples []sampler.Sample) (bool, string) {
	var seen, emitted uint64
	var maxExcess uint64
	exact, bad, checked := false, 0, 0
	worst := ""
	for _, s := range samples {
		var sampleExcess uint64
		for name, d := range s.Sources {
			seen += d.Seen
			emitted += d.Emitted
			if d.Emitted > d.Seen {
				sampleExcess += d.Emitted - d.Seen
			}
			if d.SeenTotal == 0 && d.EmittedTotal == 0 {
				continue
			}
			exact = true
			checked++
			if d.EmittedTotal > d.SeenTotal {
				bad++
				if worst == "" {
					worst = fmt.Sprintf("; first at %s ts=%d: emitted_total=%d seen_total=%d", name, s.TsMonoNs, d.EmittedTotal, d.SeenTotal)
				}
			}
		}
		maxExcess = max(maxExcess, sampleExcess)
	}
	if exact {
		return bad == 0, fmt.Sprintf("cumulative kernel counters: %d of %d source samples with emitted > seen%s (window deltas: emitted=%d seen=%d)", bad, checked, worst, emitted, seen)
	}
	allow := 2 * maxExcess
	ok := emitted <= seen+allow
	return ok, fmt.Sprintf("emitted=%d seen=%d (per-second deltas, older bundle without cumulative counters: approximate, edge allowance %d)", emitted, seen, allow)
}
