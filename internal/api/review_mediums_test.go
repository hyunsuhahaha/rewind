package api

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rewind/internal/capture"
)

const testID = "00000000-0000-0000-0000-000000000000"

// serverWithBundle: a server whose root holds one (empty) bundle directory.
func serverWithBundle(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	root := t.TempDir()
	d := filepath.Join(root, "incident-"+testID)
	if err := os.MkdirAll(d, 0o750); err != nil {
		t.Fatal(err)
	}
	// pre: 2500 sched events with delay i (more than minValueKeep*2); post: none
	for ph, n := range map[string]int{"pre": 2500, "post": 0} {
		f, err := os.Create(filepath.Join(d, ph+"-events.jsonl.gz"))
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		for i := 1; i <= n; i++ {
			fmt.Fprintf(gz, `{"seq":%d,"type":"sched","delay_ns":%d}`+"\n", i, i)
		}
		gz.Close()
		f.Close()
	}
	s := &Server{Root: root, AllowedHosts: testHosts}
	return s, s.Handler()
}

// The in-loop trim must keep the true top values for the requested window.
func TestEventsValueSortKeepsTopWindow(t *testing.T) {
	_, h := serverWithBundle(t)
	rec := do(h, "GET", "/api/incidents/"+testID+"/events?sort=value&offset=1990&limit=20", "127.0.0.1:1", nil, "")
	var res struct {
		Total  int `json:"total_matched"`
		Events []struct {
			DelayNs uint64 `json:"delay_ns"`
		} `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if res.Total != 2500 || len(res.Events) != 20 || res.Events[0].DelayNs != 2500-1990 || res.Events[19].DelayNs != 2500-2009 {
		t.Fatalf("total %d, %d events, first %v", res.Total, len(res.Events), res.Events)
	}
}

func do(h http.Handler, method, path, remote string, hdr map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	}
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestEventsOffsetIsBounded(t *testing.T) {
	_, h := serverWithBundle(t)
	for q, want := range map[string]int{
		"sort=value&offset=-5":              200,
		"sort=value&offset=9800&limit=200":  200,
		"sort=value&offset=9900&limit=200":  400,
		"sort=value&offset=1000000000":      400,
		"offset=-1":                         200,
		"offset=1000000000":                 200, // time order streams: any offset is fine
		"sort=value&offset=0&limit=2000":    200,
		"sort=value&offset=99999999999999x": 200, // unparsable: 0
	} {
		rec := do(h, "GET", "/api/incidents/"+testID+"/events?"+q, "127.0.0.1:1", nil, "")
		if rec.Code != want {
			t.Errorf("%s: got %d want %d (%s)", q, rec.Code, want, rec.Body)
		}
	}
}

func TestTimelineBucketRange(t *testing.T) {
	_, h := serverWithBundle(t)
	// 18446744073709 * 1e6 wraps uint64 to near zero: must be refused, not divide by 0
	for _, q := range []string{"bucket_ms=18446744073709", "bucket_ms=86400001", "bucket_ms=50"} {
		if rec := do(h, "GET", "/api/incidents/"+testID+"/timeline?"+q, "127.0.0.1:1", nil, ""); rec.Code != 400 {
			t.Errorf("%s: got %d want 400", q, rec.Code)
		}
	}
}

func TestHeavyReadsAreBounded(t *testing.T) {
	s, h := serverWithBundle(t)
	for i := 0; i < maxHeavyReads; i++ {
		s.heavy <- struct{}{}
	}
	for _, p := range []string{"events", "timeline", "state", "events/pre/1"} {
		rec := do(h, "GET", "/api/incidents/"+testID+"/"+p, "127.0.0.1:1", nil, "")
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s while busy: got %d (Retry-After %q)", p, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	<-s.heavy
	if rec := do(h, "GET", "/api/incidents/"+testID+"/events", "127.0.0.1:1", nil, ""); rec.Code != 200 {
		t.Errorf("events with a free slot: got %d", rec.Code)
	}
}

// Behind a local TLS/auth proxy every client arrives from 127.0.0.1: a
// request carrying proxy headers must not get loopback trust.
func TestProxiedLoopbackIsNotTrusted(t *testing.T) {
	s := &Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: readinessLive{health: &capture.CollectionHealth{Ready: true}}, ReadToken: "r"}
	h := s.Handler()
	for _, hdr := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		if rec := do(h, "GET", "/api/incidents", "127.0.0.1:1", map[string]string{hdr: "203.0.113.9"}, ""); rec.Code != 401 {
			t.Errorf("read via proxy (%s): got %d want 401", hdr, rec.Code)
		}
	}
	if rec := do(h, "GET", "/api/incidents", "127.0.0.1:1", nil, ""); rec.Code != 200 {
		t.Errorf("plain local read: got %d want 200", rec.Code)
	}
	if rec := do(h, "GET", "/livez", "10.0.0.5:1", nil, ""); rec.Code != 200 {
		t.Errorf("/livez stays open: got %d", rec.Code)
	}

	m := (&Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: triggerLive{}}).Handler()
	ct := map[string]string{"Content-Type": "application/json"}
	if rec := do(m, "POST", "/api/trigger", "127.0.0.1:1", map[string]string{"Content-Type": "application/json", "X-Forwarded-For": "203.0.113.9"}, `{}`); rec.Code != 403 {
		t.Errorf("tokenless trigger via proxy: got %d want 403", rec.Code)
	}
	if rec := do(m, "POST", "/api/trigger", "127.0.0.1:1", ct, `{"note":"manual"}`); rec.Code != 202 {
		t.Errorf("local curl trigger: got %d want 202 (%s)", rec.Code, rec.Body)
	}
}

type triggerLive struct{ Live }

func (triggerLive) ManualTrigger(string) capture.ManualResult {
	return capture.ManualResult{Accepted: true}
}

func TestMutationsRequireJSON(t *testing.T) {
	h := (&Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: triggerLive{}}).Handler()
	for _, tc := range []struct {
		name, ct, body string
		want           int
	}{
		{"form post (CSRF shape)", "application/x-www-form-urlencoded", `{"note":"x"}`, 415},
		{"text/plain", "text/plain", `{"note":"x"}`, 415},
		{"json", "application/json; charset=utf-8", `{"note":"x"}`, 202},
		{"malformed json", "application/json", `{"note":`, 400},
		{"empty body, no content type", "", "", 202},
	} {
		hdr := map[string]string{}
		if tc.ct != "" {
			hdr["Content-Type"] = tc.ct
		}
		if rec := do(h, "POST", "/api/trigger", "127.0.0.1:1", hdr, tc.body); rec.Code != tc.want {
			t.Errorf("%s: got %d want %d (%s)", tc.name, rec.Code, tc.want, rec.Body)
		}
	}
}

type slowController struct {
	Live
}

func (slowController) Controls() (capture.Controls, []string)     { return capture.Controls{}, nil }
func (slowController) ControlHistory(int) []capture.ControlChange { return nil }
func (slowController) SetControls(ctx context.Context, _ capture.ControlPatch) (capture.ControlResp, error) {
	return capture.ControlResp{}, context.DeadlineExceeded
}

// A run loop that does not answer in time is not a validation failure (422):
// the change may still be applied, and the console re-reads to find out.
func TestControlTimeoutIs504(t *testing.T) {
	h := (&Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: slowController{}}).Handler()
	rec := do(h, "PATCH", "/api/control", "127.0.0.1:1", map[string]string{"Content-Type": "application/json"}, `{"base_version":0,"actor":"a","reason":"r"}`)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("got %d want 504 (%s)", rec.Code, rec.Body)
	}
}
