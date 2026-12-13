package api

import (
	"net/http/httptest"
	"testing"

	"rewind/internal/capture"
)

func TestReadTokenGuardsRemoteReads(t *testing.T) {
	s := &Server{AllowedHosts: testHosts, Root: t.TempDir(), Live: readinessLive{health: &capture.CollectionHealth{Ready: true}}, ReadToken: "r", Token: "c"}
	h := s.Handler()
	for _, tc := range []struct {
		name, path, remote, auth string
		want                     int
	}{
		{"remote without token", "/api/incidents", "10.0.0.5:4000", "", 401},
		{"remote dashboard without token", "/", "10.0.0.5:4000", "", 401},
		{"remote wrong token", "/api/incidents", "10.0.0.5:4000", "Bearer x", 401},
		{"remote read token", "/api/incidents", "10.0.0.5:4000", "Bearer r", 200},
		{"remote control token also reads", "/api/incidents", "10.0.0.5:4000", "Bearer c", 200},
		{"loopback (port-forward) without token", "/api/incidents", "127.0.0.1:4000", "", 200},
		{"kubelet probe stays open", "/readyz", "10.0.0.5:4000", "", 200},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.RemoteAddr = tc.remote
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, rec.Code, tc.want)
		}
	}
}

func TestNoReadTokenKeepsReadsOpen(t *testing.T) {
	h := (&Server{AllowedHosts: testHosts, Root: t.TempDir()}).Handler()
	req := httptest.NewRequest("GET", "/api/incidents", nil)
	req.RemoteAddr = "10.0.0.5:4000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("got %d", rec.Code)
	}
}
