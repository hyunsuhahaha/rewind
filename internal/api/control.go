package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"rewind/internal/capture"
)

// Controller is the runtime-control side of a live recorder.
type Controller interface {
	Controls() (capture.Controls, []string)
	SetControls(ctx context.Context, p capture.ControlPatch) (capture.ControlResp, error)
	ControlHistory(n int) []capture.ControlChange
}

// mutationAllowed guards every state-changing request (controls, manual
// trigger). Security review notes (docs/console.md):
//   - With a token configured, a matching "Authorization: Bearer <token>" is
//     required (constant-time compare). Without one, only loopback clients may
//     mutate, so the default 127.0.0.1 listener stays the trust boundary.
//   - Browsers attach no Authorization header cross-site, and a cross-origin
//     page cannot send application/json without a CORS preflight that we never
//     answer; an Origin header naming another host is rejected outright.
func (s *Server) mutationAllowed(w http.ResponseWriter, r *http.Request) bool {
	return MutationAllowed(w, r, s.Token)
}

// MutationAllowed is the shared guard (agent API and fleet console).
func MutationAllowed(w http.ResponseWriter, r *http.Request, token string) bool {
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			errJSON(w, http.StatusForbidden, "cross-origin request refused")
			return false
		}
	}
	if token != "" {
		got := r.Header.Get("Authorization")
		want := "Bearer " + token
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			errJSON(w, http.StatusUnauthorized, "missing or wrong bearer token")
			return false
		}
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		errJSON(w, http.StatusForbidden, "no control token configured: changes are accepted from loopback only")
		return false
	}
	return true
}

func (s *Server) controller(w http.ResponseWriter) Controller {
	c, ok := s.Live.(Controller)
	if s.Live == nil || !ok {
		errJSON(w, http.StatusConflict, "no live recorder")
		return nil
	}
	return c
}

type controlView struct {
	Controls capture.Controls `json:"controls"`
	Warnings []string         `json:"warnings"`
	// Mutable tells the UI whether this client may change controls.
	Mutable bool `json:"mutable"`
	Auth    string `json:"auth"` // token | loopback
}

func (s *Server) getControls(w http.ResponseWriter, r *http.Request) {
	c := s.controller(w)
	if c == nil {
		return
	}
	cur, warn := c.Controls()
	v := controlView{Controls: cur, Warnings: warn, Auth: "loopback"}
	if warn == nil {
		v.Warnings = []string{}
	}
	if s.Token != "" {
		v.Auth = "token"
	} else {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		v.Mutable = ip != nil && ip.IsLoopback()
	}
	writeJSON(w, 200, v)
}

func (s *Server) patchControls(w http.ResponseWriter, r *http.Request) {
	c := s.controller(w)
	if c == nil || !s.mutationAllowed(w, r) {
		return
	}
	var p capture.ControlPatch
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		errJSON(w, 400, "bad request: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	resp, err := c.SetControls(ctx, p)
	switch {
	case errors.Is(err, capture.ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "controls": resp.Controls})
	case err != nil:
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "controls": resp.Controls})
	default:
		writeJSON(w, 200, resp)
	}
}

func (s *Server) controlHistory(w http.ResponseWriter, r *http.Request) {
	c := s.controller(w)
	if c == nil {
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 1000 {
		n = 100
	}
	h := c.ControlHistory(n)
	if h == nil {
		h = []capture.ControlChange{}
	}
	writeJSON(w, 200, h)
}
