// Package api serves the Investigation API and the embedded dashboard.
// It is logically separate from the recorder: with no live recorder it
// serves bundles from disk only (rewind serve).
package api

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"rewind/internal/analysis"
	"rewind/internal/bundle"
	"rewind/internal/capture"
	"rewind/internal/event"
	"rewind/internal/sampler"
)

//go:embed all:dist
var distFS embed.FS

type Live interface {
	Samples(n int) []sampler.Sample
	Status() capture.Status
	ManualTrigger(note string) capture.ManualResult
}

type Server struct {
	Root     string
	Live     Live // nil in serve-only mode
	Registry *prometheus.Registry
	Log      *slog.Logger

	mu    sync.Mutex
	cache map[string]any
}

func (s *Server) Handler() http.Handler {
	s.cache = map[string]any{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/trigger", s.trigger)
	mux.HandleFunc("GET /api/samples", s.samples)
	mux.HandleFunc("GET /api/incidents", s.list)
	mux.HandleFunc("GET /api/incidents/{id}", s.detail)
	mux.HandleFunc("GET /api/incidents/{id}/events", s.events)
	mux.HandleFunc("GET /api/incidents/{id}/events/{phase}/{seq}", s.eventDetail)
	mux.HandleFunc("GET /api/incidents/{id}/timeline", s.timeline)
	mux.HandleFunc("GET /api/incidents/{id}/verify", s.verify)
	mux.HandleFunc("POST /api/incidents/{id}/reanalyze", s.reanalyze)
	mux.HandleFunc("GET /api/incidents/{id}/export", s.export)
	if s.Registry != nil {
		mux.Handle("GET /metrics", promhttp.HandlerFor(s.Registry, promhttp.HandlerOpts{}))
	}
	sub, _ := fs.Sub(distFS, "dist")
	files := http.FileServer(http.FS(sub))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" {
			if _, err := fs.Stat(sub, p); err == nil {
				files.ServeHTTP(w, r)
				return
			}
		}
		b, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			http.Error(w, "dashboard not built", 404)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	})
	return secHeaders(mux)
}

func secHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) dir(w http.ResponseWriter, r *http.Request) (string, bool) {
	d, ok := bundle.Find(s.Root, r.PathValue("id"))
	if !ok {
		errJSON(w, 404, "incident not found")
	}
	return d, ok
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		writeJSON(w, 200, map[string]any{"live": false, "note": "serve-only mode: no recorder attached"})
		return
	}
	writeJSON(w, 200, map[string]any{"live": true, "status": s.Live.Status()})
}

func (s *Server) samples(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		errJSON(w, 409, "no live recorder")
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("last"))
	if n <= 0 || n > 3600 {
		n = 120
	}
	out := s.Live.Samples(n)
	if out == nil {
		out = []sampler.Sample{}
	}
	writeJSON(w, 200, out)
}

func (s *Server) trigger(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		errJSON(w, 409, "no live recorder")
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	res := s.Live.ManualTrigger(body.Note)
	code := 202
	if !res.Accepted {
		code = 409
	}
	writeJSON(w, code, res)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	l := bundle.List(s.Root)
	if l == nil {
		l = []bundle.Summary{}
	}
	writeJSON(w, 200, l)
}

func (s *Server) detail(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	out := map[string]any{"id": r.PathValue("id")}
	m, err := bundle.ReadManifest(d)
	if err != nil {
		out["error"] = err.Error()
	}
	out["manifest"] = m
	for _, f := range []string{"capture-stats", "analysis", "metrics"} {
		var v any
		if bundle.ReadJSON(filepath.Join(d, f+".json"), &v) == nil {
			out[strings.ReplaceAll(f, "-", "_")] = v
		}
	}
	var late []json.RawMessage
	if b, err := os.ReadFile(filepath.Join(d, "late-signals.jsonl")); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if line != "" {
				late = append(late, json.RawMessage(line))
			}
		}
	}
	out["late_signals"] = late
	writeJSON(w, 200, out)
}

func phases(p string) []string {
	switch p {
	case "pre":
		return []string{"pre"}
	case "post":
		return []string{"post"}
	}
	return []string{"pre", "post"}
}

type evOut struct {
	Phase string `json:"phase"`
	event.JSON
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	typ := q.Get("type")
	pid, _ := strconv.ParseUint(q.Get("pid"), 10, 32)
	from, _ := strconv.ParseUint(q.Get("from"), 10, 64)
	to, _ := strconv.ParseUint(q.Get("to"), 10, 64)
	minVal, _ := strconv.ParseUint(q.Get("min_ns"), 10, 64)
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	sortBy := q.Get("sort") // "" (time) | "value"
	var out []evOut
	total := 0
	for _, ph := range phases(q.Get("phase")) {
		err := bundle.ReadEvents(filepath.Join(d, ph+"-events.jsonl.gz"), func(e event.JSON) bool {
			if typ != "" && e.Type != typ || pid != 0 && uint64(e.PID) != pid ||
				from != 0 && e.TsMonoNs < from || to != 0 && e.TsMonoNs > to ||
				minVal != 0 && e.DelayNs+e.LatencyNs < minVal {
				return true
			}
			total++
			if sortBy == "value" {
				out = append(out, evOut{ph, e})
				if len(out) > 20000 { // bound memory: keep the top values only
					sort.Slice(out, func(i, j int) bool { return out[i].DelayNs+out[i].LatencyNs > out[j].DelayNs+out[j].LatencyNs })
					out = out[:offset+limit]
				}
				return true
			}
			if total > offset && len(out) < limit {
				out = append(out, evOut{ph, e})
			}
			return true
		})
		if err != nil {
			errJSON(w, 500, err.Error())
			return
		}
	}
	if sortBy == "value" {
		sort.Slice(out, func(i, j int) bool { return out[i].DelayNs+out[i].LatencyNs > out[j].DelayNs+out[j].LatencyNs })
		if offset < len(out) {
			out = out[offset:min(len(out), offset+limit)]
		} else {
			out = nil
		}
	}
	if out == nil {
		out = []evOut{}
	}
	writeJSON(w, 200, map[string]any{"total_matched": total, "offset": offset, "limit": limit, "events": out})
}

func (s *Server) eventDetail(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	ph := r.PathValue("phase")
	if ph != "pre" && ph != "post" {
		errJSON(w, 400, "phase must be pre or post")
		return
	}
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil {
		errJSON(w, 400, "bad seq")
		return
	}
	var target *event.JSON
	_ = bundle.ReadEvents(filepath.Join(d, ph+"-events.jsonl.gz"), func(e event.JSON) bool {
		if e.Seq == seq {
			target = &e
			return false
		}
		return true
	})
	if target == nil {
		errJSON(w, 404, "event not found")
		return
	}
	// related evidence: other events attributed to the same process identity
	type rel struct {
		Type   string  `json:"type"`
		Count  int     `json:"count"`
		MaxMs  float64 `json:"max_ms"`
		First  string  `json:"first_wall"`
		Last   string  `json:"last_wall"`
	}
	related := map[string]*rel{}
	for _, p := range []string{"pre", "post"} {
		_ = bundle.ReadEvents(filepath.Join(d, p+"-events.jsonl.gz"), func(e event.JSON) bool {
			if e.PID == target.PID && e.TaskStartNs == target.TaskStartNs {
				k := p + ":" + e.Type
				x := related[k]
				if x == nil {
					x = &rel{Type: e.Type, First: e.TsWall}
					related[k] = x
				}
				x.Count++
				x.Last = e.TsWall
				if v := float64(e.DelayNs+e.LatencyNs) / 1e6; v > x.MaxMs {
					x.MaxMs = v
				}
			}
			return true
		})
	}
	writeJSON(w, 200, map[string]any{
		"phase": ph, "event": target, "process_identity": map[string]any{
			"pid": target.PID, "task_start_ns": target.TaskStartNs, "comm": target.Comm, "cgroup_id": target.CgroupID,
			"note": "identity = (boot_id, pid, task_start_ns); pid alone may be reused",
			"pid_semantics": target.PIDSemantics,
		}, "related_events": related,
	})
}

type bucket struct {
	TMonoNs uint64             `json:"t_mono_ns"`
	Counts  map[string]int     `json:"counts"`
	MaxMs   map[string]float64 `json:"max_ms"`
}

func (s *Server) timeline(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	bms, _ := strconv.Atoi(r.URL.Query().Get("bucket_ms"))
	if bms < 100 {
		bms = 1000
	}
	key := fmt.Sprintf("tl:%s:%d", d, bms)
	s.mu.Lock()
	if v, ok := s.cache[key]; ok {
		s.mu.Unlock()
		writeJSON(w, 200, v)
		return
	}
	s.mu.Unlock()
	m, err := bundle.ReadManifest(d)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	width := uint64(bms) * 1e6
	buckets := map[uint64]*bucket{}
	totals := map[string]int{}
	for _, ph := range []string{"pre", "post"} {
		err := bundle.ReadEvents(filepath.Join(d, ph+"-events.jsonl.gz"), func(e event.JSON) bool {
			k := e.TsMonoNs / width * width
			b := buckets[k]
			if b == nil {
				b = &bucket{TMonoNs: k, Counts: map[string]int{}, MaxMs: map[string]float64{}}
				buckets[k] = b
			}
			b.Counts[e.Type]++
			totals[e.Type]++
			if v := float64(e.DelayNs+e.LatencyNs) / 1e6; v > b.MaxMs[e.Type] {
				b.MaxMs[e.Type] = v
			}
			return true
		})
		if err != nil {
			errJSON(w, 500, err.Error())
			return
		}
	}
	out := make([]*bucket, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TMonoNs < out[j].TMonoNs })
	res := map[string]any{"bucket_ms": bms, "trigger_mono_ns": m.Trigger.TsMonoNs, "freeze_mono_ns": m.Observation.Pre.ToMonoNs,
		"buckets": out, "totals": totals, "note": "computed from raw recorded events; compare totals with manifest event counts"}
	s.mu.Lock()
	if len(s.cache) > 64 {
		s.cache = map[string]any{}
	}
	s.cache[key] = res
	s.mu.Unlock()
	writeJSON(w, 200, res)
}

func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, bundle.Verify(d))
}

func (s *Server) reanalyze(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	res, err := analysis.Dir(d)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.tar.gz"`, filepath.Base(d)))
	if err := bundle.Export(d, w); err != nil {
		s.Log.Error("export", "err", err)
	}
}

// ListenAndServe with sane timeouts.
func (s *Server) Serve(addr string) *http.Server {
	srv := &http.Server{Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 120 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			s.Log.Error("http", "err", err)
		}
	}()
	return srv
}
