package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Unknown API paths must 404 as JSON rather than fall through to the SPA:
// the dashboard probes /api/fleet to decide whether it runs in a console.
func TestUnknownAPIPathIs404JSON(t *testing.T) {
	h := (&Server{Root: t.TempDir()}).Handler()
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
