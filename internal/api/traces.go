package api

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"rewind/internal/capture"
	"rewind/internal/tracejoin"
)

// TraceLive is the recorder side of the trace join (feature trace_ingest).
type TraceLive interface {
	IngestSpans([]tracejoin.Span) (capture.IngestResult, error)
	TraceKernel(traceID string, n int) ([]tracejoin.Joined, error)
}

// maxOTLPBody: one export batch (the OTel SDK default is 512 spans).
const maxOTLPBody = 8 << 20

func (s *Server) traceLive(w http.ResponseWriter) TraceLive {
	t, ok := s.Live.(TraceLive)
	if s.Live == nil || !ok {
		errJSON(w, http.StatusConflict, "no live recorder")
		return nil
	}
	return t
}

// otlpTraces is the OTLP/HTTP trace receiver (JSON encoding only). Spans
// can trigger incidents (trace_trigger), so it is guarded like a mutation:
// loopback, or the control token from a pod.
func (s *Server) otlpTraces(w http.ResponseWriter, r *http.Request) {
	t := s.traceLive(w)
	if t == nil || !s.mutationAllowed(w, r) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOTLPBody))
	if err != nil {
		errJSON(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	spans, skipped, err := tracejoin.ParseOTLPJSON(body)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := t.IngestSpans(spans)
	if errors.Is(err, capture.ErrFeatureOff) {
		// non-retryable for OTLP exporters: they drop the batch
		errJSON(w, http.StatusNotFound, err.Error()+": enable it with PATCH /api/control {\"features\":{\"trace_ingest\":true}}")
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	// ExportTraceServiceResponse; partialSuccess reports skipped spans
	out := map[string]any{"rewind": res}
	if skipped > 0 {
		out["partialSuccess"] = map[string]any{"rejectedSpans": strconv.Itoa(skipped), "errorMessage": "spans with malformed ids or times"}
	}
	writeJSON(w, http.StatusOK, out)
}

// traces: GET /api/traces (slowest held spans, joined) and
// GET /api/traces/{trace} (one trace).
func (s *Server) traces(w http.ResponseWriter, r *http.Request) {
	t := s.traceLive(w)
	if t == nil {
		return
	}
	n := 20
	if v, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && v > 0 {
		n = min(v, 500)
	}
	j, err := t.TraceKernel(r.PathValue("trace"), n)
	if errors.Is(err, capture.ErrFeatureOff) {
		errJSON(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"summary": tracejoin.Summarize(j), "spans": j})
}

// incidentTraces serves a bundle's traces.json.
func (s *Server) incidentTraces(w http.ResponseWriter, r *http.Request) {
	d, ok := s.dir(w, r)
	if !ok {
		return
	}
	b, err := os.ReadFile(filepath.Join(d, "traces.json"))
	if errors.Is(err, os.ErrNotExist) {
		errJSON(w, http.StatusNotFound, "no traces in this bundle (feature trace_ingest was off, or no spans overlapped the incident)")
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// OFREP (OpenFeature Remote Evaluation Protocol): the agent's feature flags,
// read-only, so an OpenFeature client (or the operator) can see whether a
// node is holding spans. Changing a flag stays PATCH /api/control: audited,
// versioned, stamped into every bundle.
type ofrepResult struct {
	Key          string         `json:"key"`
	Value        *bool          `json:"value,omitempty"`
	Reason       string         `json:"reason,omitempty"`
	Variant      string         `json:"variant,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	ErrorCode    string         `json:"errorCode,omitempty"`
	ErrorDetails string         `json:"errorDetails,omitempty"`
}

func (s *Server) ofrepEval(c capture.Controls, key string) (ofrepResult, bool) {
	for _, f := range capture.FeatureDefs {
		if f.Name != key {
			continue
		}
		v := c.Features[key]
		variant := "off"
		if v {
			variant = "on"
		}
		reason := "DEFAULT"
		if v != f.Default {
			reason = "STATIC" // set by the operator (flag or control change)
		}
		md := map[string]any{"description": f.Description, "controls_version": c.Version}
		if key == capture.FeatureTraceTrigger {
			md["trace_trigger_ms"] = c.TraceTriggerMs
		}
		return ofrepResult{Key: key, Value: &v, Reason: reason, Variant: variant, Metadata: md}, true
	}
	return ofrepResult{Key: key, ErrorCode: "FLAG_NOT_FOUND", ErrorDetails: "no such feature flag"}, false
}

func (s *Server) ofrepFlag(w http.ResponseWriter, r *http.Request) {
	ctl := s.controller(w)
	if ctl == nil {
		return
	}
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 64<<10)) // evaluation context: unused, flags are per node
	c, _ := ctl.Controls()
	res, ok := s.ofrepEval(c, r.PathValue("key"))
	code := http.StatusOK
	if !ok {
		code = http.StatusNotFound
	}
	writeJSON(w, code, res)
}

func (s *Server) ofrepFlags(w http.ResponseWriter, r *http.Request) {
	ctl := s.controller(w)
	if ctl == nil {
		return
	}
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 64<<10))
	c, _ := ctl.Controls()
	var flags []ofrepResult
	for _, f := range capture.FeatureDefs {
		res, _ := s.ofrepEval(c, f.Name)
		flags = append(flags, res)
	}
	writeJSON(w, 200, map[string]any{"flags": flags})
}
