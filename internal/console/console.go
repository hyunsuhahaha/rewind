// Package console is the fleet console: one place to see every agent's
// health and collection settings and to change them, with staged rollout.
//
// Design (docs/console.md):
//   - Pull only. The console polls each agent's API; agents never connect out,
//     hold no console credentials and keep working if the console is down.
//   - The agent stays the source of truth: it validates, versions, audits and
//     persists every change. The console adds the actor, fans a change out and
//     stops on the first failure (staged rollout), and keeps its own audit log.
//   - Optimistic concurrency: every change carries the agent's current
//     version, so two operators cannot silently overwrite each other.
package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rewind/internal/api"
)

// Agent is one managed node.
type Agent struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Token string `json:"-"`
}

// ParseAgent parses name=url[,token-file].
func ParseAgent(s string) (Agent, error) {
	name, rest, ok := strings.Cut(s, "=")
	if !ok || name == "" || rest == "" {
		return Agent{}, fmt.Errorf("agent %q: want name=http://host:port[,token-file]", s)
	}
	u, tf, _ := strings.Cut(rest, ",")
	a := Agent{Name: name, URL: strings.TrimRight(u, "/")}
	if tf != "" {
		t, err := api.ReadTokenFile(tf) // same mode/length checks as the agent's own token files
		if err != nil {
			return a, fmt.Errorf("agent %q: %w", name, err)
		}
		a.Token = t
	}
	return a, nil
}

type Console struct {
	Agents []Agent
	Token  string // required for the console's own mutations (else loopback only)
	// ReadToken, if set, is required (Bearer, or Token) from non-loopback
	// clients for every console request: the fleet view relays every agent's
	// status and controls.
	ReadToken string
	Dir       string // console audit log
	Log       *slog.Logger
	client    *http.Client
	mu        sync.Mutex
}

// Per-call timeouts. A PATCH waits longer than the agent's own 10 s wait for
// its run loop, so the console sees the agent's answer instead of timing out
// first and halting a rollout that was in fact applied.
const (
	readTimeout  = 5 * time.Second
	patchTimeout = 15 * time.Second
)

func (c *Console) Handler(ui http.Handler) http.Handler {
	c.client = &http.Client{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/fleet", c.fleet)
	mux.HandleFunc("GET /api/fleet/{agent}/history", c.history)
	mux.HandleFunc("POST /api/fleet/rollout", c.rollout)
	mux.HandleFunc("GET /api/fleet/audit", c.audit)
	if ui != nil {
		mux.Handle("GET /", ui)
	}
	return api.ReadGuard(mux, c.ReadToken, c.Token)
}

func (c *Console) agent(name string) (Agent, bool) {
	for _, a := range c.Agents {
		if a.Name == name {
			return a, true
		}
	}
	return Agent{}, false
}

func (c *Console) call(ctx context.Context, a Agent, method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	timeout := readTimeout
	if method == http.MethodPatch {
		timeout = patchTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, a.URL+path, rd)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s: %w", path, err)
		}
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return resp.StatusCode, errors.New(e.Error)
	}
	return resp.StatusCode, nil
}

// AgentView is one row of the fleet table.
type AgentView struct {
	Name      string          `json:"name"`
	URL       string          `json:"url"`
	Reachable bool            `json:"reachable"`
	Error     string          `json:"error,omitempty"`
	LatencyMs float64         `json:"latency_ms"`
	Status    json.RawMessage `json:"status,omitempty"`
	Control   json.RawMessage `json:"control,omitempty"`
}

func (c *Console) fleet(w http.ResponseWriter, r *http.Request) {
	out := make([]AgentView, len(c.Agents))
	var wg sync.WaitGroup
	for i, a := range c.Agents {
		wg.Add(1)
		go func(i int, a Agent) {
			defer wg.Done()
			v := AgentView{Name: a.Name, URL: a.URL}
			t0 := time.Now()
			var st, ctl json.RawMessage
			if _, err := c.call(r.Context(), a, "GET", "/api/status", nil, &st); err != nil {
				v.Error = err.Error()
			} else {
				v.Reachable, v.Status = true, st
				v.LatencyMs = float64(time.Since(t0).Microseconds()) / 1e3
				if _, err := c.call(r.Context(), a, "GET", "/api/control", nil, &ctl); err == nil {
					v.Control = ctl
				} else {
					v.Error = "control: " + err.Error()
				}
			}
			out[i] = v
		}(i, a)
	}
	wg.Wait()
	writeJSON(w, 200, out)
}

func (c *Console) history(w http.ResponseWriter, r *http.Request) {
	a, ok := c.agent(r.PathValue("agent"))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "unknown agent"})
		return
	}
	var h json.RawMessage
	if _, err := c.call(r.Context(), a, "GET", "/api/control/history?n=50", nil, &h); err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, h)
}

// RolloutReq applies one patch to agents in order, stopping at the first
// failure. Versions are read fresh from each agent just before its change.
type RolloutReq struct {
	Agents []string        `json:"agents"`
	Actor  string          `json:"actor"`
	Reason string          `json:"reason"`
	Patch  json.RawMessage `json:"patch"` // ControlPatch fields without base_version/actor/reason
}

type StepResult struct {
	Agent   string          `json:"agent"`
	OK      bool            `json:"ok"`
	Skipped bool            `json:"skipped,omitempty"`
	Error   string          `json:"error,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
}

func (c *Console) rollout(w http.ResponseWriter, r *http.Request) {
	if !api.MutationAllowed(w, r, c.Token) {
		return
	}
	var req RolloutReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if req.Actor == "" || req.Reason == "" || len(req.Agents) == 0 {
		writeJSON(w, 400, map[string]string{"error": "agents, actor and reason are required"})
		return
	}
	var patch map[string]any
	if err := json.Unmarshal(req.Patch, &patch); err != nil {
		writeJSON(w, 400, map[string]string{"error": "patch: " + err.Error()})
		return
	}
	var steps []StepResult
	failed := false
	for _, name := range req.Agents {
		if failed {
			steps = append(steps, StepResult{Agent: name, Skipped: true, Error: "not attempted: an earlier agent failed"})
			continue
		}
		a, ok := c.agent(name)
		if !ok {
			steps = append(steps, StepResult{Agent: name, Error: "unknown agent"})
			failed = true
			continue
		}
		var cur struct {
			Controls struct {
				Version uint64 `json:"version"`
			} `json:"controls"`
		}
		if _, err := c.call(r.Context(), a, "GET", "/api/control", nil, &cur); err != nil {
			steps = append(steps, StepResult{Agent: name, Error: err.Error()})
			failed = true
			continue
		}
		p := map[string]any{}
		for k, v := range patch {
			p[k] = v
		}
		p["base_version"], p["actor"], p["reason"] = cur.Controls.Version, req.Actor+" via console", req.Reason
		var res json.RawMessage
		if code, err := c.call(r.Context(), a, "PATCH", "/api/control", p, &res); err != nil {
			// a timeout (ours, or the agent's 504) leaves the outcome open: the
			// agent may still apply it. Tell applied from not applied by reading
			// its audit history back.
			if errors.Is(err, context.DeadlineExceeded) || code == http.StatusGatewayTimeout || code == http.StatusServiceUnavailable {
				if applied, ok := c.applied(r.Context(), a, cur.Controls.Version, p["actor"].(string), req.Reason); ok {
					steps = append(steps, StepResult{Agent: name, OK: true, Result: applied})
					continue
				}
				err = fmt.Errorf("%w (not applied as of a re-read of the agent's version)", err)
			}
			steps = append(steps, StepResult{Agent: name, Error: err.Error(), Result: res})
			failed = true
			continue
		}
		steps = append(steps, StepResult{Agent: name, OK: true, Result: res})
	}
	c.record(req, steps)
	code := 200
	if failed {
		code = 207
	}
	writeJSON(w, code, map[string]any{"steps": steps, "complete": !failed})
}

// applied reports whether the agent runs the change this console made on
// top of version base with this actor and reason (after a timed-out PATCH):
// its history holds that change as base+1, no agent rollback follows it, and
// the running version has moved past base.
func (c *Console) applied(ctx context.Context, a Agent, base uint64, actor, reason string) (json.RawMessage, bool) {
	var raw []json.RawMessage
	if _, err := c.call(ctx, a, "GET", "/api/control/history?n=50", nil, &raw); err != nil {
		return nil, false
	}
	var ours json.RawMessage
	for _, e := range raw {
		var h struct {
			Version uint64 `json:"version"`
			Actor   string `json:"actor"`
			Reason  string `json:"reason"`
		}
		if json.Unmarshal(e, &h) != nil {
			continue
		}
		switch {
		case h.Version == base+1 && h.Actor == actor && h.Reason == reason:
			ours = e
		case h.Version == base+2 && h.Actor == "agent" && strings.HasPrefix(h.Reason, "rollback:"):
			return nil, false
		}
	}
	if ours == nil {
		return nil, false
	}
	var cur struct {
		Controls struct {
			Version uint64 `json:"version"`
		} `json:"controls"`
	}
	if _, err := c.call(ctx, a, "GET", "/api/control", nil, &cur); err != nil || cur.Controls.Version <= base {
		return nil, false
	}
	return ours, true
}

type auditEntry struct {
	TsWall string       `json:"ts_wall"`
	Req    RolloutReq   `json:"request"`
	Steps  []StepResult `json:"steps"`
}

func (c *Console) record(req RolloutReq, steps []StepResult) {
	if c.Dir == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = os.MkdirAll(c.Dir, 0o750)
	f, err := os.OpenFile(filepath.Join(c.Dir, "console-audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		c.Log.Error("console audit", "err", err)
		return
	}
	defer f.Close()
	b, _ := json.Marshal(auditEntry{TsWall: time.Now().UTC().Format(time.RFC3339Nano), Req: req, Steps: steps})
	f.Write(append(b, '\n'))
	f.Sync()
}

func (c *Console) audit(w http.ResponseWriter, r *http.Request) {
	out := []json.RawMessage{}
	if b, err := os.ReadFile(filepath.Join(c.Dir, "console-audit.jsonl")); err == nil {
		lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
		for i := len(lines) - 1; i >= 0 && len(out) < 100; i-- {
			if len(lines[i]) > 0 {
				out = append(out, json.RawMessage(lines[i]))
			}
		}
	}
	writeJSON(w, 200, out)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
