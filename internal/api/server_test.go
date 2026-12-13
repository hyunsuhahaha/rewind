package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"rewind/internal/capture"
)

type readinessLive struct {
	Live
	health *capture.CollectionHealth
}

func (l readinessLive) Status() capture.Status { return capture.Status{Collection: l.health} }

func TestReadinessRequiresSuccessfulCollection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		health *capture.CollectionHealth
		want   int
	}{
		{"starting", nil, 503},
		{"missing cgroup", &capture.CollectionHealth{Ready: false, Degraded: true, Errors: map[string]string{"cgroup": "unreadable"}}, 503},
		{"collected", &capture.CollectionHealth{Ready: true}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := (&Server{AllowedHosts: testHosts, Live: readinessLive{health: tc.health}}).Handler()
			for _, path := range []string{"/readyz", "/api/status"} {
				r := httptest.NewRecorder()
				h.ServeHTTP(r, httptest.NewRequest("GET", path, nil))
				want := 200
				if path == "/readyz" {
					want = tc.want
				}
				if r.Code != want {
					t.Fatalf("%s: got %d want %d", path, r.Code, want)
				}
			}
		})
	}
}

// Unknown API paths must 404 as JSON rather than fall through to the SPA:
// the dashboard probes /api/fleet to decide whether it runs in a console.
func TestUnknownAPIPathIs404JSON(t *testing.T) {
	h := (&Server{AllowedHosts: testHosts, Root: t.TempDir()}).Handler()
	for _, p := range []string{"/api/fleet", "/api/nope/deeper"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
			t.Fatalf("%s: got %d %q", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/incidents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/incidents: got %d", rec.Code)
	}
}
