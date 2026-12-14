package console

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAgentChecksTokenFile(t *testing.T) {
	dir := t.TempDir()
	loose := filepath.Join(dir, "loose")
	short := filepath.Join(dir, "short")
	good := filepath.Join(dir, "good")
	os.WriteFile(loose, []byte("0123456789abcdef0123\n"), 0o644)
	os.Chmod(loose, 0o644)
	os.WriteFile(short, []byte("abc\n"), 0o600)
	os.WriteFile(good, []byte("0123456789abcdef0123\n"), 0o600)
	if _, err := ParseAgent("a=http://x:9090," + loose); err == nil {
		t.Error("group/world-readable token file accepted")
	}
	if _, err := ParseAgent("a=http://x:9090," + short); err == nil {
		t.Error("short token accepted")
	}
	a, err := ParseAgent("a=http://x:9090/," + good)
	if err != nil || a.Token != "0123456789abcdef0123" || a.URL != "http://x:9090" {
		t.Fatalf("%+v %v", a, err)
	}
}

func TestConsoleReadsNeedTokenRemotely(t *testing.T) {
	h := (&Console{ReadToken: "r", Token: "c", Log: slog.Default()}).Handler(nil)
	for _, tc := range []struct {
		remote, auth, xff string
		want              int
	}{
		{"10.0.0.5:1", "", "", 401},
		{"10.0.0.5:1", "Bearer r", "", 200},
		{"10.0.0.5:1", "Bearer c", "", 200},
		{"127.0.0.1:1", "", "", 200},
		{"127.0.0.1:1", "", "203.0.113.9", 401}, // local proxy relaying a remote client
	} {
		req := httptest.NewRequest("GET", "/api/fleet", nil)
		req.RemoteAddr = tc.remote
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%+v: got %d want %d", tc, rec.Code, tc.want)
		}
	}
}

// fakeAgent answers PATCH with 504 (its run loop did not confirm in time);
// applied says whether the change nonetheless landed in its history.
func fakeAgent(t *testing.T, applied bool) *httptest.Server {
	var patched struct {
		Actor, Reason string
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "PATCH":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &patched)
			w.WriteHeader(http.StatusGatewayTimeout)
			io.WriteString(w, `{"error":"control change not confirmed in time"}`)
		case r.URL.Path == "/api/control/history":
			if !applied {
				io.WriteString(w, `[]`)
				return
			}
			json.NewEncoder(w).Encode([]map[string]any{{"version": 4, "actor": patched.Actor, "reason": patched.Reason}})
		case r.URL.Path == "/api/control":
			v := 3
			if applied && patched.Actor != "" {
				v = 4
			}
			json.NewEncoder(w).Encode(map[string]any{"controls": map[string]any{"version": v}})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestRolloutTimeoutRereadsVersion(t *testing.T) {
	for _, applied := range []bool{true, false} {
		ag, bg := fakeAgent(t, applied), fakeAgent(t, applied)
		c := &Console{Agents: []Agent{{Name: "a", URL: ag.URL}, {Name: "b", URL: bg.URL}}, Log: slog.Default()}
		h := c.Handler(nil)
		req := httptest.NewRequest("POST", "/api/fleet/rollout", strings.NewReader(`{"agents":["a","b"],"actor":"op","reason":"why","patch":{"keyframes":true}}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:1"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		ag.Close()
		bg.Close()
		var res struct {
			Steps []StepResult `json:"steps"`
		}
		json.Unmarshal(rec.Body.Bytes(), &res)
		if len(res.Steps) != 2 {
			t.Fatalf("applied=%v: %d %s", applied, rec.Code, rec.Body)
		}
		if applied && (rec.Code != 200 || !res.Steps[0].OK) {
			t.Errorf("applied change reported as failure: %d %s", rec.Code, rec.Body)
		}
		if !applied && (rec.Code != 207 || res.Steps[0].OK || !res.Steps[1].Skipped) {
			t.Errorf("unapplied change not reported as failure: %d %s", rec.Code, rec.Body)
		}
	}
}
