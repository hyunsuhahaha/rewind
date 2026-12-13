package api

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

// httptest.NewRequest sends "Host: example.com"
var testHosts = []string{"example.com"}

// DNS rebinding: an attacker's page resolves its own name to 127.0.0.1, so
// its requests come from loopback with Origin == Host. Only the Host name
// gives it away.
func TestHostGuardRefusesForeignNames(t *testing.T) {
	h := (&Server{Root: t.TempDir(), AllowedHosts: []string{"node-a.internal"}}).Handler()
	for host, want := range map[string]int{
		"127.0.0.1:9090":       200,
		"[::1]:9090":           200,
		"localhost:9090":       200,
		"10.0.0.5:9090":        200,
		"node-a.internal:9090": 200,
		"NODE-A.internal.":     200,
		"evil.example:9090":    403,
		"rebind.attacker.test": 403,
	} {
		req := httptest.NewRequest("GET", "/api/incidents", nil)
		req.Host = host
		req.RemoteAddr = "127.0.0.1:5555"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Host %q: got %d want %d", host, rec.Code, want)
		}
	}
}

func TestReanalyzeIsGuardedLikeAMutation(t *testing.T) {
	h := (&Server{Root: t.TempDir(), AllowedHosts: testHosts, Token: "c"}).Handler()
	req := httptest.NewRequest("POST", "/api/incidents/00000000-0000-0000-0000-000000000000/reanalyze", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("reanalyze without token: got %d want 401", rec.Code)
	}
}

func TestCacheIsBounded(t *testing.T) {
	s := &Server{cache: map[string]any{}}
	for i := 0; i < 10; i++ {
		s.cachePut(fmt.Sprintf("state:%d", i), i)
	}
	for i := 0; i < 100; i++ {
		s.cachePut(fmt.Sprintf("tl:%d", i), i)
	}
	states := 0
	for k := range s.cache {
		if len(k) > 6 && k[:6] == "state:" {
			states++
		}
	}
	if len(s.cache) > maxCacheEntries || states > maxStateEntries || len(s.order) != len(s.cache) {
		t.Fatalf("cache %d entries (%d state), order %d", len(s.cache), states, len(s.order))
	}
	if _, ok := s.cache["tl:99"]; !ok {
		t.Fatal("newest entry evicted")
	}
}
