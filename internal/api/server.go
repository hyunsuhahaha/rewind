// Package api serves the Investigation API and the embedded dashboard.
// It is logically separate from the recorder: with no live recorder it
// serves bundles from disk only (rewind serve).
package api

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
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
	"rewind/internal/snapshot"
)

//go:embed all:dist
var distFS embed.FS

type Live interface {
	Samples(n int) []sampler.Sample
	Status() capture.Status
	ManualTrigger(note string) capture.ManualResult
	NodeView() capture.NodeView
}

type Server struct {
	Root     string
	Live     Live // nil in serve-only mode
	Registry *prometheus.Registry
	Log      *slog.Logger
	// Token, if set, is required (Bearer) for state-changing requests.
	Token string
	// ReadToken, if set, is required (Bearer) from non-loopback clients for
	// every request except /readyz and /livez: bundles hold process lists,
	// command names and socket tables of the whole node.
	ReadToken string
	// AllowedHosts: host names (besides IP literals and localhost) accepted
	// in the Host header. Anything else is refused: a DNS-rebinding page
	// reaches a loopback listener with its own name as Host.
	AllowedHosts []string
	// Materialize, if set, turns a pending raw seal into a bundle when the
	// incident is opened (bundle.Materialize with the agent's limits).
	Materialize func(sealPath string) (string, error)

	mu      sync.Mutex
	cache   map[string]any
	order   []string                 // cache keys, oldest first
	loading map[string]chan struct{} // state decodes in flight, by cache key
	analyze chan struct{}            // one reanalysis at a time
	heavy   chan struct{}            // bundle decodes (events, timeline, state) in flight
}

// maxHeavyReads bounds concurrent bundle decodes: each can hold tens of MB
// and the pod has 256 MiB (GOMEMLIMIT 200 MiB) next to 64 MiB of buffers.
const maxHeavyReads = 2

// heavyRead takes a decode slot or answers 503 with Retry-After. The caller
// must call the returned release when done.
func (s *Server) heavyRead(w http.ResponseWriter) (release func(), ok bool) {
	select {
	case s.heavy <- struct{}{}:
		return func() { <-s.heavy }, true
	default:
		w.Header().Set("Retry-After", "1")
		errJSON(w, http.StatusServiceUnavailable, "busy: too many bundle reads in progress, retry shortly")
		return nil, false
	}
}

// cache bounds: decoded bundle state (keyframes + socket events) is the
// heavy entry, a few MB per bundle; timelines are small
const (
	maxCacheEntries = 32
	maxStateEntries = 4
)

// cachePut: caller holds s.mu. Evicts the oldest entry, or the oldest
// state entry when there are too many of those.
func (s *Server) cachePut(key string, v any) {
	if _, ok := s.cache[key]; !ok {
		s.order = append(s.order, key)
	}
	s.cache[key] = v
	isState := func(k string) bool { return strings.HasPrefix(k, "state:") }
	for {
		states, victim := 0, -1
		for i, k := range s.order {
			if isState(k) {
				if states++; victim < 0 {
					victim = i
				}
			}
		}
		switch {
		case states > maxStateEntries:
		case len(s.order) > maxCacheEntries:
			victim = 0
		default:
			return
		}
		delete(s.cache, s.order[victim])
		s.order = append(s.order[:victim], s.order[victim+1:]...)
	}
}

func (s *Server) Handler() http.Handler {
	s.cache = map[string]any{}
	s.loading = map[string]chan struct{}{}
	s.analyze = make(chan struct{}, 1)
	s.heavy = make(chan struct{}, maxHeavyReads)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /livez", s.live)
	mux.HandleFunc("POST /api/trigger", s.trigger)
	mux.HandleFunc("GET /api/node", s.nodeView)
	mux.HandleFunc("GET /api/control", s.getControls)
	mux.HandleFunc("PATCH /api/control", s.patchControls)
	mux.HandleFunc("GET /api/control/history", s.controlHistory)
	mux.HandleFunc("GET /api/samples", s.samples)
	mux.HandleFunc("GET /api/incidents", s.list)
	mux.HandleFunc("GET /api/incidents/{id}", s.detail)
	mux.HandleFunc("GET /api/incidents/{id}/events", s.events)
	mux.HandleFunc("GET /api/incidents/{id}/events/{phase}/{seq}", s.eventDetail)
	mux.HandleFunc("GET /api/incidents/{id}/timeline", s.timeline)
	mux.HandleFunc("GET /api/incidents/{id}/state", s.state)
	mux.HandleFunc("GET /api/incidents/{id}/verify", s.verify)
	mux.HandleFunc("POST /api/incidents/{id}/reanalyze", s.reanalyze)
	mux.HandleFunc("GET /api/incidents/{id}/export", s.export)
	mux.HandleFunc("GET /api/incidents/{id}/traces", s.incidentTraces)
	// trace join (feature trace_ingest) and feature flags (OFREP, read-only)
	mux.HandleFunc("POST /v1/traces", s.otlpTraces)
	mux.HandleFunc("GET /api/traces", s.traces)
	mux.HandleFunc("GET /api/traces/{trace}", s.traces)
	mux.HandleFunc("POST /ofrep/v1/evaluate/flags", s.ofrepFlags)
	mux.HandleFunc("POST /ofrep/v1/evaluate/flags/{key}", s.ofrepFlag)
	if s.Registry != nil {
		mux.Handle("GET /metrics", promhttp.HandlerFor(s.Registry, promhttp.HandlerOpts{}))
	}
	// unknown API paths must not fall through to the SPA (index.html, 200)
	mux.HandleFunc("GET /api/", func(w http.ResponseWriter, r *http.Request) {
		errJSON(w, http.StatusNotFound, "no such endpoint")
	})
	mux.Handle("GET /", UI())
	return secHeaders(HostGuard(ReadGuard(mux, s.ReadToken, s.Token), s.AllowedHosts))
}

// HostGuard refuses requests whose Host header is a name other than
// localhost or one of allowed (IP literals always pass). Loopback trust
// and same-origin checks both assume the browser talks to us under our own
// name; DNS rebinding breaks that by pointing an attacker's name at
// 127.0.0.1, so the page's requests arrive from loopback with Origin == Host.
func HostGuard(h http.Handler, allowed []string) http.Handler {
	ok := map[string]bool{"localhost": true}
	for _, a := range allowed {
		ok[strings.ToLower(strings.TrimSuffix(a, "."))] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if hh, _, err := net.SplitHostPort(host); err == nil {
			host = hh
		}
		host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
		if net.ParseIP(host) != nil || ok[host] || strings.HasSuffix(host, ".localhost") {
			h.ServeHTTP(w, r)
			return
		}
		errJSON(w, http.StatusForbidden, "host "+strconv.Quote(host)+" not allowed: reach the agent by IP or localhost, or add the name with --allow-host")
	})
}

// ReadGuard requires the read (or control) token from non-loopback clients
// (agent, serve, console). Loopback stays open so `kubectl port-forward` and
// node-local tools work; a request relayed by a local proxy is not loopback
// (IsLoopbackClient).
func ReadGuard(h http.Handler, read, control string) http.Handler {
	if read == "" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" || r.URL.Path == "/livez" || IsLoopbackClient(r) {
			h.ServeHTTP(w, r)
			return
		}
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, []byte("Bearer "+read)) == 1 ||
			(control != "" && subtle.ConstantTimeCompare(got, []byte("Bearer "+control)) == 1) {
			h.ServeHTTP(w, r)
			return
		}
		errJSON(w, http.StatusUnauthorized, "missing or wrong bearer token")
	})
}

// UI serves the embedded dashboard (SPA: unknown paths get index.html).
func UI() http.Handler {
	sub, _ := fs.Sub(distFS, "dist")
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
}

// SecHeaders adds the dashboard's security headers.
func SecHeaders(h http.Handler) http.Handler { return secHeaders(h) }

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
	id := r.PathValue("id")
	d, ok := bundle.Find(s.Root, id)
	if !ok && s.Materialize != nil {
		if p, sealed := bundle.FindSealed(s.Root, id); sealed {
			md, err := s.Materialize(p)
			if err != nil {
				errJSON(w, 500, "materialize raw seal: "+err.Error())
				return "", false
			}
			return md, true
		}
	}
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

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "reason": "no live recorder"})
		return
	}
	h := s.Live.Status().Collection
	code := http.StatusOK
	if h == nil || !h.Ready {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, h)
}

// live: the control loop still ticks. Separate from readiness so a stuck
// loop restarts the pod while a collection failure only takes it out of
// rotation.
func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	a, ok := s.Live.(interface{ Alive() bool })
	if s.Live == nil || !ok || a.Alive() {
		writeJSON(w, 200, map[string]bool{"alive": true})
		return
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]bool{"alive": false})
}

// nodeView: the node and its workloads (one per network namespace) from the
// last keyframes: the console's main screen.
func (s *Server) nodeView(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		errJSON(w, 409, "no live recorder")
		return
	}
	writeJSON(w, 200, s.Live.NodeView())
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
	if !s.mutationAllowed(w, r) {
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	// an empty body is a trigger without a note; anything else must parse
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		errJSON(w, 400, "bad request: "+err.Error())
		return
	}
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
	for _, f := range []string{"capture-stats", "analysis", "metrics", "state-summary"} {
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

// sort=value keeps the top offset+limit events in memory: bound the window
// (the in-loop trim then holds at most 2*maxValueWindow events)
const (
	maxValueWindow = 10000
	minValueKeep   = 1000
)

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	release, ok := s.heavyRead(w)
	if !ok {
		return
	}
	defer release()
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
	if offset < 0 {
		offset = 0
	}
	sortBy := q.Get("sort") // "" (time) | "value"
	keep := max(offset+limit, minValueKeep)
	if sortBy == "value" && offset+limit > maxValueWindow {
		errJSON(w, 400, fmt.Sprintf("sort=value: offset+limit must be <= %d", maxValueWindow))
		return
	}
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
				if len(out) >= 2*keep { // bound memory: keep the top values only
					sort.Slice(out, func(i, j int) bool { return out[i].DelayNs+out[i].LatencyNs > out[j].DelayNs+out[j].LatencyNs })
					out = out[:keep]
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
	release, ok := s.heavyRead(w)
	if !ok {
		return
	}
	defer release()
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
		Type  string  `json:"type"`
		Count int     `json:"count"`
		MaxMs float64 `json:"max_ms"`
		First string  `json:"first_wall"`
		Last  string  `json:"last_wall"`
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
			"note":          "identity = (boot_id, pid, task_start_ns); pid alone may be reused",
			"pid_semantics": target.PIDSemantics,
		}, "related_events": related,
	})
}

// maxBucketMs: one day; keeps bucket_ms*1e6 far from uint64 overflow
const maxBucketMs = 86_400_000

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
	if bms <= 0 {
		bms = 1000
	}
	if bms < 100 || bms > maxBucketMs {
		errJSON(w, 400, fmt.Sprintf("bucket_ms must be between 100 and %d", maxBucketMs))
		return
	}
	key := fmt.Sprintf("tl:%s:%d", d, bms)
	s.mu.Lock()
	if v, ok := s.cache[key]; ok {
		s.mu.Unlock()
		writeJSON(w, 200, v)
		return
	}
	s.mu.Unlock()
	release, ok := s.heavyRead(w)
	if !ok {
		return
	}
	defer release()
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
	s.cachePut(key, res)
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

// reanalyze rewrites nothing but reads and re-scores a whole bundle: it is
// guarded like a mutation (the agent has no CPU limit) and runs one at a time.
func (s *Server) reanalyze(w http.ResponseWriter, r *http.Request) {
	if !s.mutationAllowed(w, r) {
		return
	}
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	select {
	case s.analyze <- struct{}{}:
		defer func() { <-s.analyze }()
	default:
		errJSON(w, http.StatusTooManyRequests, "a reanalysis is already running")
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

type stateData struct {
	kfs     []*snapshot.Keyframe
	evs     []snapshot.SockEvent
	evFirst uint64
}

// loadState returns the decoded state of bundle d from the cache, or decodes
// it once: concurrent requests for the same bundle wait for that decode
// instead of each holding their own copy.
func (s *Server) loadState(d string) (*stateData, int, error) {
	key := "state:" + d
	for {
		s.mu.Lock()
		if sd, _ := s.cache[key].(*stateData); sd != nil {
			s.mu.Unlock()
			return sd, 200, nil
		}
		if ch := s.loading[key]; ch != nil {
			s.mu.Unlock()
			<-ch // then retry: the cache holds it unless that decode failed
			continue
		}
		ch := make(chan struct{})
		s.loading[key] = ch
		s.mu.Unlock()
		sd, code, err := decodeState(d)
		s.mu.Lock()
		if err == nil {
			s.cachePut(key, sd)
		}
		delete(s.loading, key)
		close(ch)
		s.mu.Unlock()
		return sd, code, err
	}
}

func decodeState(d string) (*stateData, int, error) {
	kfs, err := bundle.ReadKeyframes(d)
	if err != nil {
		return nil, 404, fmt.Errorf("no state keyframes in this bundle: %w", err)
	}
	evs, first, err := bundle.ReadSockEvents(d)
	if err != nil {
		return nil, 500, err
	}
	return &stateData{kfs: kfs, evs: evs, evFirst: first}, 200, nil
}

// state rewinds the bundle's state to ?at=<mono ns> (default: the trigger):
// sockets = nearest keyframe + tcp_state events, processes = nearest keyframe.
func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	release, ok := s.heavyRead(w)
	if !ok {
		return
	}
	defer release()
	sd, code, err := s.loadState(d)
	if err != nil {
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	at, _ := strconv.ParseUint(r.URL.Query().Get("at"), 10, 64)
	if at == 0 {
		if m, err := bundle.ReadManifest(d); err == nil {
			at = m.Trigger.TsMonoNs
		}
	}
	type kfRow struct {
		Seq     uint64 `json:"seq"`
		Ts      uint64 `json:"ts_mono_ns"`
		Reason  string `json:"reason"`
		SkewNs  uint64 `json:"read_skew_ns"`
		Procs   int    `json:"processes"`
		Sockets int    `json:"sockets"`
	}
	rows := make([]kfRow, 0, len(sd.kfs))
	for _, k := range sd.kfs {
		rows = append(rows, kfRow{k.Seq, k.Ts(), k.Reason, k.SkewNs(), len(k.Processes), len(k.Sockets)})
	}
	socks, info := snapshot.SocketsAt(sd.kfs, sd.evs, at)
	if m, err := bundle.ReadManifest(d); err == nil {
		info.EventsLost = m.Loss.KernelLost["tcp_state"] + m.Loss.UserspaceDropped + m.Loss.PostBudgetDropped
		info.EventsSampledOut = m.Loss.KernelSampledOut["tcp_state"]
	}
	states := map[string]int{}
	for _, x := range socks {
		states[snapshot.StateName(x.State)]++
	}
	sort.SliceStable(socks, func(i, j int) bool {
		qi, qj := socks[i].SendQ+socks[i].RecvQ, socks[j].SendQ+socks[j].RecvQ
		if qi != qj {
			return qi > qj
		}
		return socks[i].State < socks[j].State
	})
	limit := 300
	if len(socks) < limit {
		limit = len(socks)
	}
	coverage := "complete"
	if info.UntrackedSockets > 0 {
		coverage = "partial: sockets without kernel identity retain keyframe state; event rows may overlap"
	}
	if info.EventsLost > 0 || info.EventsSampledOut > 0 {
		coverage = "partial: TCP state events were lost or sampled out"
	}
	if info.BaseSeq == 0 {
		coverage = "no keyframe before this instant"
	} else {
		for _, k := range sd.kfs {
			if k.Seq == info.BaseSeq && k.SockStart < sd.evFirst {
				coverage = "events start after the base keyframe: changes between them are missing"
			}
		}
	}
	writeJSON(w, 200, map[string]any{
		"at_mono_ns": at, "keyframes": rows, "event_coverage_from_mono_ns": sd.evFirst, "tcp_state_events": len(sd.evs),
		"recon": info, "coverage": coverage,
		"sockets":   map[string]any{"total": len(socks), "states": states, "rows": socks[:limit], "truncated": len(socks) > limit},
		"processes": snapshot.ViewAt(sd.kfs, at),
	})
}
