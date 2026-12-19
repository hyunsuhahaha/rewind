// Package tracejoin joins application spans (OpenTelemetry) with the node's
// kernel evidence: for one slow request it answers "how much of this time did
// the process spend waiting for a CPU, how much for the disk" from the
// events REWIND already records (docs/trace-join.md).
//
// Spans arrive over OTLP/HTTP with JSON encoding (POST /v1/traces). Protobuf
// is not accepted: the PoC has no protobuf dependency.
package tracejoin

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Span is the part of an OTLP span the join needs.
type Span struct {
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
	Parent  string `json:"parent_span_id,omitempty"`
	Name    string `json:"name"`
	Service string `json:"service,omitempty"`
	Host    string `json:"host,omitempty"`
	// StartNs, EndNs: unix nanoseconds (wall clock), as the span carries them
	StartNs int64 `json:"start_unix_ns"`
	EndNs   int64 `json:"end_unix_ns"`
	// PID from the resource attribute process.pid; TID from the span
	// attribute thread.id. TID makes the join per thread; without it the
	// join is per process (all concurrent requests share the waits).
	PID   uint32 `json:"pid,omitempty"`
	TID   uint32 `json:"tid,omitempty"`
	Error bool   `json:"error,omitempty"`
	// Exe: process.executable.name, to tell apart processes that share a
	// namespaced pid (pid 1 in every container)
	Exe string `json:"exe,omitempty"`
	// HostPID: the init-namespace pid the kernel events carry, resolved at
	// ingest (ResolvePIDs). An app reports its pid as seen in its own pid
	// namespace, which in a container (or WSL) is not the kernel's pid.
	HostPID uint32 `json:"host_pid,omitempty"`
	HostTID uint32 `json:"host_tid,omitempty"` // thread.id mapped the same way
	PIDNote string `json:"pid_note,omitempty"`
	// Waits: summed at ingest from the kernel's per-thread wait rings
	// (trace_waits ring mode); Join then takes run-queue waits and sleeps
	// from here instead of from events
	Waits *Waits `json:"waits,omitempty"`
}

func (s Span) DurationNs() int64 { return s.EndNs - s.StartNs }

// OTLP JSON (ExportTraceServiceRequest). Field names follow the proto JSON
// mapping: lowerCamelCase, 64-bit integers as strings, ids as hex.
type otlpRequest struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []kv `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Spans []otlpSpan `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

type otlpSpan struct {
	TraceID      string      `json:"traceId"`
	SpanID       string      `json:"spanId"`
	ParentSpanID string      `json:"parentSpanId"`
	Name         string      `json:"name"`
	Start        json.Number `json:"startTimeUnixNano"`
	End          json.Number `json:"endTimeUnixNano"`
	Attributes   []kv        `json:"attributes"`
	Status       struct {
		Code json.RawMessage `json:"code"`
	} `json:"status"`
}

type kv struct {
	Key   string `json:"key"`
	Value struct {
		String *string          `json:"stringValue"`
		Int    *json.RawMessage `json:"intValue"`
	} `json:"value"`
}

func attr(attrs []kv, key string) (string, bool) {
	for _, a := range attrs {
		if a.Key != key {
			continue
		}
		if a.Value.String != nil {
			return *a.Value.String, true
		}
		if a.Value.Int != nil {
			var s string
			if json.Unmarshal(*a.Value.Int, &s) == nil {
				return s, true
			}
			return string(*a.Value.Int), true
		}
	}
	return "", false
}

func attrU32(attrs []kv, key string) uint32 {
	v, ok := attr(attrs, key)
	if !ok {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

var ErrNoSpans = errors.New("no spans in request")

// ParseOTLPJSON reads an OTLP/HTTP JSON trace export. Spans with missing or
// malformed ids or times are skipped and counted.
func ParseOTLPJSON(body []byte) (spans []Span, skipped int, err error) {
	var req otlpRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, 0, fmt.Errorf("otlp json: %w", err)
	}
	for _, rs := range req.ResourceSpans {
		ra := rs.Resource.Attributes
		svc, _ := attr(ra, "service.name")
		host, _ := attr(ra, "host.name")
		pid := attrU32(ra, "process.pid")
		exe, _ := attr(ra, "process.executable.name")
		for _, ss := range rs.ScopeSpans {
			for _, o := range ss.Spans {
				st, e1 := strconv.ParseInt(o.Start.String(), 10, 64)
				en, e2 := strconv.ParseInt(o.End.String(), 10, 64)
				if e1 != nil || e2 != nil || en < st || !isHex(o.TraceID, 32) || !isHex(o.SpanID, 16) {
					skipped++
					continue
				}
				tid := attrU32(o.Attributes, "thread.id")
				code := string(o.Status.Code)
				spans = append(spans, Span{TraceID: o.TraceID, SpanID: o.SpanID, Parent: o.ParentSpanID, Name: o.Name,
					Service: svc, Host: host, StartNs: st, EndNs: en, PID: pid, TID: tid, Exe: exe,
					Error: code == "2" || code == `"STATUS_CODE_ERROR"`})
			}
		}
	}
	if len(spans) == 0 && skipped == 0 {
		return nil, 0, ErrNoSpans
	}
	return spans, skipped, nil
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
