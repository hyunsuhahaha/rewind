package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"rewind/internal/capture"
	"rewind/internal/tracejoin"
)

// traceLive: a recorder with the trace_ingest flag set by on.
type traceLive struct {
	Live
	on  bool
	got *[]tracejoin.Span
}

func (f traceLive) Controls() (capture.Controls, []string) {
	return capture.Controls{Version: 7, TraceTriggerMs: 500,
		Features: map[string]bool{capture.FeatureTraceIngest: f.on, capture.FeatureTraceTrigger: false}}, nil
}
func (traceLive) ControlHistory(int) []capture.ControlChange { return nil }
func (traceLive) SetControls(context.Context, capture.ControlPatch) (capture.ControlResp, error) {
	return capture.ControlResp{}, nil
}
func (f traceLive) IngestSpans(s []tracejoin.Span) (capture.IngestResult, error) {
	if !f.on {
		return capture.IngestResult{}, capture.ErrFeatureOff
	}
	*f.got = append(*f.got, s...)
	return capture.IngestResult{Accepted: len(s)}, nil
}
func (f traceLive) TraceKernel(id string, n int) ([]tracejoin.Joined, error) {
	if !f.on {
		return nil, capture.ErrFeatureOff
	}
	return []tracejoin.Joined{{Span: tracejoin.Span{TraceID: id}, Kernel: tracejoin.Kernel{Precision: "thread", Dominant: "cpu_wait"}}}, nil
}

const oneSpan = `{"resourceSpans":[{"resource":{"attributes":[{"key":"process.pid","value":{"intValue":"42"}}]},
 "scopeSpans":[{"spans":[{"traceId":"0af7651916cd43dd8448eb211c80319c","spanId":"b7ad6b7169203331","name":"x",
 "startTimeUnixNano":"1","endTimeUnixNano":"2"},{"traceId":"x","spanId":"y","startTimeUnixNano":"1","endTimeUnixNano":"2"}]}]}]}`

func TestOTLPReceiverHonoursFlag(t *testing.T) {
	ct := map[string]string{"Content-Type": "application/json"}
	var got []tracejoin.Span
	off := (&Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: traceLive{on: false, got: &got}}).Handler()
	if rec := do(off, "POST", "/v1/traces", "127.0.0.1:1", ct, oneSpan); rec.Code != 404 || !strings.Contains(rec.Body.String(), "trace_ingest") {
		t.Fatalf("flag off: got %d %s", rec.Code, rec.Body)
	}
	if rec := do(off, "GET", "/api/traces", "127.0.0.1:1", nil, ""); rec.Code != 404 {
		t.Fatalf("query with flag off: %d", rec.Code)
	}
	on := (&Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: traceLive{on: true, got: &got}}).Handler()
	rec := do(on, "POST", "/v1/traces", "127.0.0.1:1", ct, oneSpan)
	if rec.Code != 200 || len(got) != 1 || got[0].PID != 42 || !strings.Contains(rec.Body.String(), `"rejectedSpans":"1"`) {
		t.Fatalf("flag on: %d %s spans=%+v", rec.Code, rec.Body, got)
	}
	if rec := do(on, "POST", "/v1/traces", "10.0.0.9:1", ct, oneSpan); rec.Code != 403 {
		t.Fatalf("remote ingest without token: %d", rec.Code)
	}
	if rec := do(on, "POST", "/v1/traces", "127.0.0.1:1", map[string]string{"Content-Type": "application/x-protobuf"}, "\x0a"); rec.Code != 415 {
		t.Fatalf("protobuf: %d", rec.Code)
	}
	if rec := do(on, "GET", "/api/traces/0af7651916cd43dd8448eb211c80319c", "127.0.0.1:1", nil, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "cpu_wait") {
		t.Fatalf("trace query: %d %s", rec.Code, rec.Body)
	}
}

func TestOFREP(t *testing.T) {
	var got []tracejoin.Span
	h := (&Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: traceLive{on: true, got: &got}}).Handler()
	ct := map[string]string{"Content-Type": "application/json"}
	rec := do(h, "POST", "/ofrep/v1/evaluate/flags/trace_ingest", "127.0.0.1:1", ct, `{"context":{"targetingKey":"node-a"}}`)
	var r ofrepResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || rec.Code != 200 || r.Value == nil || !*r.Value || r.Variant != "on" || r.Reason != "STATIC" {
		t.Fatalf("single flag: %d %s", rec.Code, rec.Body)
	}
	rec = do(h, "POST", "/ofrep/v1/evaluate/flags/trace_trigger", "127.0.0.1:1", ct, `{}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || *r.Value || r.Reason != "DEFAULT" || r.Metadata["trace_trigger_ms"] != float64(500) {
		t.Fatalf("trigger flag: %s", rec.Body)
	}
	if rec := do(h, "POST", "/ofrep/v1/evaluate/flags/nope", "127.0.0.1:1", ct, `{}`); rec.Code != 404 || !strings.Contains(rec.Body.String(), "FLAG_NOT_FOUND") {
		t.Fatalf("unknown flag: %d %s", rec.Code, rec.Body)
	}
	var bulk struct{ Flags []ofrepResult }
	rec = do(h, "POST", "/ofrep/v1/evaluate/flags", "127.0.0.1:1", ct, `{}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &bulk); err != nil || len(bulk.Flags) != len(capture.FeatureDefs) {
		t.Fatalf("bulk: %s", rec.Body)
	}
}
