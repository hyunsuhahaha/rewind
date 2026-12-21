package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/snapshot"
)

// Controls is the operator-adjustable part of the agent, changed at runtime
// from the console. Every change is validated, applied through the run loop
// (never concurrently with a tick), versioned, written to an append-only audit
// log, and the active version is stamped into every bundle so an investigator
// can see that, say, tcp_state was off when the incident happened.
type Controls struct {
	Version uint64 `json:"version"`
	// Kernel event sources (enabled_mask in the BPF config map).
	Sources map[string]bool `json:"sources"`
	// Automatic trigger rules; manual triggers always work.
	AutoTrigger bool            `json:"auto_trigger"`
	Triggers    map[string]bool `json:"triggers"`
	// State keyframes.
	Keyframes     bool `json:"keyframes"`
	KeyframeEvery int  `json:"keyframe_every_s"`
	// Node-state components: off | keyframe (every keyframe) | trigger (only
	// the trigger keyframe).
	Components map[string]string `json:"components"`
	// Kernel focus filter (sched/block events only): 0 = off. Narrows event
	// capture to one process / cgroup while investigating a known workload.
	// Not restored after a restart: a forgotten filter would hide the next
	// incident's culprit.
	FocusTgid   uint32 `json:"focus_tgid,omitempty"`
	FocusCgroup uint64 `json:"focus_cgroup,omitempty"`
	// Features: optional subsystems switched on and off at runtime, like
	// feature flags (also readable through OFREP, /ofrep/v1). See FeatureDefs.
	Features map[string]bool `json:"features"`
	// TraceTriggerMs: with trace_trigger on, a span at least this long
	// freezes the node's evidence
	TraceTriggerMs int `json:"trace_trigger_ms"`
	// History: history store, record mode and kernel ring size (kring.go)
	History HistoryControls `json:"history"`
}

// FeatureDef describes one runtime feature flag.
type FeatureDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Default     bool   `json:"default"`
	Requires    string `json:"requires,omitempty"`
}

// FeatureDefs: every flag is off by default; an unused feature costs nothing.
var FeatureDefs = []FeatureDef{
	{Name: FeatureTraceIngest, Description: "accept OpenTelemetry spans (OTLP/HTTP JSON at /v1/traces), hold them for the event retention, join them with kernel evidence (/api/traces, traces.json in bundles)"},
	{Name: FeatureTraceTrigger, Requires: FeatureTraceIngest, Description: "a span at least trace_trigger_ms long freezes the node's evidence (incident note names the trace)"},
	{Name: FeatureTraceWaits, Requires: FeatureTraceIngest, Description: "for processes that send spans (up to 64, dropped after 60 s without spans): the kernel emits every run-queue wait >= 50 us regardless of the policy thresholds, and their uninterruptible sleeps (I/O, journal commit) as io_sleep events, so short waits and I/O issued by others are joined too"},
}

const (
	FeatureTraceIngest  = "trace_ingest"
	FeatureTraceTrigger = "trace_trigger"
	FeatureTraceWaits   = "trace_waits"
)

const defaultTraceTriggerMs = 1000

var componentModes = []string{"off", "keyframe", "trigger"}

func (c Controls) clone() Controls {
	n := c
	n.Sources = cloneMap(c.Sources)
	n.Triggers = cloneMap(c.Triggers)
	n.Components = cloneMap(c.Components)
	n.Features = cloneMap(c.Features)
	return n
}

func cloneMap[V any](m map[string]V) map[string]V {
	o := make(map[string]V, len(m))
	for k, v := range m {
		o[k] = v
	}
	return o
}

// ControlPatch is a partial update: only the fields present are changed.
type ControlPatch struct {
	BaseVersion    uint64            `json:"base_version"` // optimistic concurrency: must match the current version
	Actor          string            `json:"actor"`
	Reason         string            `json:"reason"`
	Sources        map[string]bool   `json:"sources,omitempty"`
	AutoTrigger    *bool             `json:"auto_trigger,omitempty"`
	Triggers       map[string]bool   `json:"triggers,omitempty"`
	Keyframes      *bool             `json:"keyframes,omitempty"`
	KeyframeEvery  *int              `json:"keyframe_every_s,omitempty"`
	Components     map[string]string `json:"components,omitempty"`
	FocusTgid      *uint32           `json:"focus_tgid,omitempty"`   // 0 clears
	FocusCgroup    *uint64           `json:"focus_cgroup,omitempty"` // 0 clears
	Features       map[string]bool   `json:"features,omitempty"`
	TraceTriggerMs *int              `json:"trace_trigger_ms,omitempty"`
	History        *HistoryPatch     `json:"history,omitempty"`
}

// ControlChange is one audit-log entry.
type ControlChange struct {
	Version  uint64   `json:"version"`
	TsWall   string   `json:"ts_wall"`
	Actor    string   `json:"actor"`
	Reason   string   `json:"reason"`
	Changes  []string `json:"changes"`
	Warnings []string `json:"warnings,omitempty"`
}

var ErrConflict = errors.New("controls changed since base_version")

// apply validates p against c and returns the new controls, a human-readable
// diff and guardrail warnings (allowed, but the operator should know).
func (c Controls) apply(p ControlPatch) (Controls, []string, []string, error) {
	if p.BaseVersion != c.Version {
		return c, nil, nil, fmt.Errorf("%w: base %d, current %d", ErrConflict, p.BaseVersion, c.Version)
	}
	if p.Actor == "" || p.Reason == "" {
		return c, nil, nil, errors.New("actor and reason are required (they go to the audit log)")
	}
	n := c.clone()
	var diff []string
	for k, v := range p.Sources {
		old, ok := n.Sources[k]
		if !ok {
			return c, nil, nil, fmt.Errorf("unknown source %q", k)
		}
		if old != v {
			n.Sources[k] = v
			diff = append(diff, fmt.Sprintf("source %s: %v → %v", k, old, v))
		}
	}
	if p.AutoTrigger != nil && *p.AutoTrigger != n.AutoTrigger {
		diff = append(diff, fmt.Sprintf("auto_trigger: %v → %v", n.AutoTrigger, *p.AutoTrigger))
		n.AutoTrigger = *p.AutoTrigger
	}
	for k, v := range p.Triggers {
		old, ok := n.Triggers[k]
		if !ok {
			return c, nil, nil, fmt.Errorf("unknown trigger rule %q", k)
		}
		if old != v {
			n.Triggers[k] = v
			diff = append(diff, fmt.Sprintf("trigger %s: %v → %v", k, old, v))
		}
	}
	if p.Keyframes != nil && *p.Keyframes != n.Keyframes {
		diff = append(diff, fmt.Sprintf("keyframes: %v → %v", n.Keyframes, *p.Keyframes))
		n.Keyframes = *p.Keyframes
	}
	if p.KeyframeEvery != nil && *p.KeyframeEvery != n.KeyframeEvery {
		if *p.KeyframeEvery < 0 || *p.KeyframeEvery > 60 {
			return c, nil, nil, errors.New("keyframe_every_s must be 0 (trigger only) .. 60")
		}
		diff = append(diff, fmt.Sprintf("keyframe_every_s: %d → %d", n.KeyframeEvery, *p.KeyframeEvery))
		n.KeyframeEvery = *p.KeyframeEvery
	}
	for k, v := range p.Components {
		old, ok := n.Components[k]
		if !ok {
			return c, nil, nil, fmt.Errorf("unknown component %q", k)
		}
		if !slices.Contains(componentModes, v) {
			return c, nil, nil, fmt.Errorf("component %s: mode must be one of %v", k, componentModes)
		}
		if old != v {
			n.Components[k] = v
			diff = append(diff, fmt.Sprintf("component %s: %s → %s", k, old, v))
		}
	}
	if p.FocusTgid != nil && *p.FocusTgid != n.FocusTgid {
		diff = append(diff, fmt.Sprintf("focus_tgid: %d → %d", n.FocusTgid, *p.FocusTgid))
		n.FocusTgid = *p.FocusTgid
	}
	if p.FocusCgroup != nil && *p.FocusCgroup != n.FocusCgroup {
		diff = append(diff, fmt.Sprintf("focus_cgroup: %d → %d", n.FocusCgroup, *p.FocusCgroup))
		n.FocusCgroup = *p.FocusCgroup
	}
	for k, v := range p.Features {
		old, ok := n.Features[k]
		if !ok {
			return c, nil, nil, fmt.Errorf("unknown feature %q", k)
		}
		if old != v {
			n.Features[k] = v
			diff = append(diff, fmt.Sprintf("feature %s: %v → %v", k, old, v))
		}
	}
	for _, f := range FeatureDefs {
		if f.Requires != "" && n.Features[f.Name] && !n.Features[f.Requires] {
			return c, nil, nil, fmt.Errorf("feature %s requires %s", f.Name, f.Requires)
		}
	}
	if p.TraceTriggerMs != nil && *p.TraceTriggerMs != n.TraceTriggerMs {
		if *p.TraceTriggerMs < 10 || *p.TraceTriggerMs > 600_000 {
			return c, nil, nil, errors.New("trace_trigger_ms must be 10 .. 600000")
		}
		diff = append(diff, fmt.Sprintf("trace_trigger_ms: %d → %d", n.TraceTriggerMs, *p.TraceTriggerMs))
		n.TraceTriggerMs = *p.TraceTriggerMs
	}
	if h := p.History; h != nil {
		o := n.History
		if h.Store != nil {
			n.History.Store = *h.Store
		}
		if h.Record != nil {
			n.History.Record = *h.Record
		}
		if h.KernelMB != nil {
			n.History.KernelMB = *h.KernelMB
		}
		if h.Trigger != nil {
			n.History.Trigger = *h.Trigger
		}
		if err := n.History.Validate(); err != nil {
			return c, nil, nil, err
		}
		if o.Store != n.History.Store {
			diff = append(diff, fmt.Sprintf("history store: %s → %s", o.Store, n.History.Store))
		}
		if o.Record != n.History.Record {
			diff = append(diff, fmt.Sprintf("history record: %s → %s", o.Record, n.History.Record))
		}
		if o.KernelMB != n.History.KernelMB {
			diff = append(diff, fmt.Sprintf("history kernel_mb: %d → %d", o.KernelMB, n.History.KernelMB))
		}
		if o.Trigger != n.History.Trigger {
			diff = append(diff, fmt.Sprintf("history kernel_trigger: %s → %s", o.Trigger, n.History.Trigger))
		}
	}
	sort.Strings(diff)
	if len(diff) == 0 {
		return c, nil, nil, nil
	}
	n.Version = c.Version + 1
	return n, diff, n.warnings(), nil
}

// warnings: combinations that are allowed but silently lose investigative value.
func (c Controls) warnings() []string {
	var w []string
	if c.Keyframes && !c.Sources["tcp_state"] {
		w = append(w, "tcp_state is off: socket tables between keyframes cannot be reconstructed (state is only as fresh as the last keyframe)")
	}
	if !c.AutoTrigger {
		w = append(w, "automatic triggers are off: only manual triggers will create bundles")
	}
	on := 0
	for _, v := range c.Sources {
		if v {
			on++
		}
	}
	if on == 0 {
		w = append(w, "every kernel event source is off: bundles will contain samples and state only")
	}
	if c.History.Store == HistoryKernel && c.History.Record != RecordSampled {
		w = append(w, "full recording keeps every measured event: history length now depends on the event rate (watch the measured retention); changing the store or size discards the current history")
	} else if c.History.Store == HistoryKernel {
		w = append(w, "kernel history: changing the store or size discards the current history")
	}
	if t := c.History.Trigger; t.On {
		w = append(w, fmt.Sprintf("in-kernel trigger on (%s): it freezes the kernel ring by itself; choose thresholds above the node's normal peaks or it fires on ordinary load", t))
	}
	if c.FocusTgid != 0 || c.FocusCgroup != 0 {
		w = append(w, "focus is set: sched/block events outside the focused process/cgroup are filtered in the kernel; an incident caused elsewhere keeps only counters and state keyframes")
	}
	if !c.Keyframes {
		for k, v := range c.Components {
			if v == "keyframe" {
				w = append(w, fmt.Sprintf("component %s is set to keyframe but keyframes are off: it will not be collected", k))
			}
		}
	}
	return w
}

// controlLog persists the effective controls and the audit trail next to the
// bundles: control-state.json (rewritten atomically) and control-audit.jsonl
// (append-only, fsync'd before the change is acknowledged).
type controlLog struct {
	mu    sync.Mutex
	dir   string
	cache []ControlChange
}

func (l *controlLog) load() (*Controls, []ControlChange) {
	var cur *Controls
	if b, err := os.ReadFile(filepath.Join(l.dir, "control-state.json")); err == nil {
		var c Controls
		if json.Unmarshal(b, &c) == nil {
			cur = &c
		}
	}
	if b, err := os.ReadFile(filepath.Join(l.dir, "control-audit.jsonl")); err == nil {
		for _, line := range splitLines(b) {
			var ch ControlChange
			if json.Unmarshal(line, &ch) == nil {
				l.cache = append(l.cache, ch)
			}
		}
	}
	return cur, l.cache
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	s := 0
	for i, c := range b {
		if c == '\n' {
			if i > s {
				out = append(out, b[s:i])
			}
			s = i + 1
		}
	}
	if s < len(b) {
		out = append(out, b[s:])
	}
	return out
}

func (l *controlLog) record(c Controls, ch ControlChange) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(l.dir, 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(l.dir, "control-audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(ch)
	if _, err = f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	sb, _ := json.MarshalIndent(c, "", "  ")
	tmp := filepath.Join(l.dir, "control-state.json.tmp")
	if err := os.WriteFile(tmp, sb, 0o640); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(l.dir, "control-state.json")); err != nil {
		return err
	}
	l.cache = append(l.cache, ch)
	return nil
}

func (l *controlLog) history(n int) []ControlChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n <= 0 || n > len(l.cache) {
		n = len(l.cache)
	}
	out := make([]ControlChange, n)
	for i := 0; i < n; i++ { // newest first
		out[i] = l.cache[len(l.cache)-1-i]
	}
	return out
}

type controlReq struct {
	patch ControlPatch
	resp  chan controlResp
}

// ControlResp is the result of a SetControls call.
type ControlResp = controlResp

type controlResp struct {
	Controls Controls       `json:"controls"`
	Change   *ControlChange `json:"change,omitempty"`
	Err      error          `json:"-"`
}

func nowWall() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// defaultComponentModes: chosen by experiments K and L (docs/state-snapshot.md).
var defaultComponentModes = map[string]string{
	"sched": "keyframe", "memory": "keyframe", "slab": "trigger", "disk": "keyframe", "netstat": "keyframe",
	"cgroup": "keyframe", "kmsg": "keyframe", "interrupts": "trigger", "limits": "trigger",
	"fs": "keyframe", // statfs per device: cost measured in experiment K3 (docs/state-snapshot.md)
}

func (r *Recorder) initControls() {
	r.ctlCh = make(chan controlReq)
	r.ctlLog = &controlLog{dir: r.cfg.Limits.Dir}
	r.comps = map[string]snapshot.Component{}
	c := Controls{Sources: map[string]bool{}, Triggers: map[string]bool{}, Components: map[string]string{},
		AutoTrigger: !r.cfg.DisableTriggers, Keyframes: r.kfStore != nil, KeyframeEvery: max(r.cfg.Keyframes.EveryNormal, 0),
		Features: map[string]bool{}, TraceTriggerMs: defaultTraceTriggerMs, History: defaultHistory()}
	if h := r.cfg.KRing.Initial; h.Store != "" {
		c.History = h
	}
	for _, f := range FeatureDefs {
		c.Features[f.Name] = f.Default || slices.Contains(r.cfg.Features, f.Name)
	}
	if r.cfg.TraceTriggerMs > 0 {
		c.TraceTriggerMs = r.cfg.TraceTriggerMs
	}
	for _, s := range kbpf.SrcNames {
		c.Sources[s] = slices.Contains(r.cfg.Policy.EnabledSources, s)
	}
	for _, rule := range r.trg.Policy().Rules {
		c.Triggers[rule.Name] = rule.Enabled
	}
	for _, comp := range snapshot.Registry() {
		r.comps[comp.Name] = comp
		m := defaultComponentModes[comp.Name]
		if m == "" {
			m = "off"
		}
		if comp.Name == "cgroup" && comp.Backend != "bpf_iter" && m == "keyframe" {
			r.log.Warn("cgroup iterator unavailable: collecting cgroupfs on periodic keyframes to preserve counter deltas")
		}
		if comp.Name == "kmsg" && os.Getenv("REWIND_KMSG_ENABLED") == "false" {
			m = "off"
		}
		c.Components[comp.Name] = m
	}
	if saved, _ := r.ctlLog.load(); saved != nil {
		// restore operator changes across restarts, for keys this build knows
		for k := range c.Sources {
			if v, ok := saved.Sources[k]; ok {
				c.Sources[k] = v
			}
		}
		for k := range c.Triggers {
			if v, ok := saved.Triggers[k]; ok {
				c.Triggers[k] = v
			}
		}
		for k := range c.Components {
			if v, ok := saved.Components[k]; ok && slices.Contains(componentModes, v) {
				c.Components[k] = v
			}
		}
		c.AutoTrigger, c.Version = saved.AutoTrigger, saved.Version
		if saved.KeyframeEvery >= 0 {
			c.KeyframeEvery = saved.KeyframeEvery
		}
		c.Keyframes = saved.Keyframes && r.kfStore != nil
		for k := range c.Features {
			if v, ok := saved.Features[k]; ok {
				c.Features[k] = v
			}
		}
		if saved.TraceTriggerMs >= 10 {
			c.TraceTriggerMs = saved.TraceTriggerMs
		}
		if saved.History.Validate() == nil {
			c.History = saved.History
		}
		for _, f := range FeatureDefs { // a saved state from a build with other rules
			if f.Requires != "" && !c.Features[f.Requires] {
				c.Features[f.Name] = false
			}
		}
		// focus is deliberately not restored (see Controls.FocusTgid)
		r.log.Info("restored operator controls", "version", c.Version, "file", filepath.Join(r.ctlLog.dir, "control-state.json"))
	}
	if err := r.effect(c); err != nil {
		r.log.Warn("applying controls", "err", err)
		if c.History.Store != HistoryUser {
			// a kernel ring that cannot be set up must not cost the rest
			c.History = defaultHistory()
			if err := r.effect(c); err != nil {
				r.log.Warn("applying controls", "err", err)
			}
		}
	}
}

// enableKeyframes starts state keyframes at runtime. Caller is the Run
// goroutine (the only writer of these fields); initKeyframes publishes the
// store under r.mu for concurrent Status() readers.
func (r *Recorder) enableKeyframes() error {
	r.mu.Lock()
	on := r.kfStore != nil
	r.cfg.Keyframes.Enabled = true
	r.mu.Unlock()
	if on {
		return nil
	}
	r.initKeyframes()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kfStore == nil {
		return errors.New("keyframes cannot be enabled on this kernel (see agent log)")
	}
	return nil
}

// effect makes c the running configuration. Caller is the Run goroutine (or New).
func (r *Recorder) effect(c Controls) error {
	if c.Keyframes {
		if err := r.enableKeyframes(); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var src []string
	for _, s := range kbpf.SrcNames {
		if c.Sources[s] {
			src = append(src, s)
		}
	}
	prevSrc, prevTgid, prevCg := r.cfg.Policy.EnabledSources, r.focusTgid, r.focusCgroup
	r.cfg.Policy.EnabledSources = src
	r.focusTgid, r.focusCgroup = c.FocusTgid, c.FocusCgroup
	if err := r.applyConfig(); err != nil {
		r.cfg.Policy.EnabledSources, r.focusTgid, r.focusCgroup = prevSrc, prevTgid, prevCg
		return err
	}
	for name, on := range c.Triggers {
		if err := r.trg.SetRule(name, on, 0); err != nil {
			return err
		}
	}
	r.cfg.DisableTriggers = !c.AutoTrigger
	r.cfg.Keyframes.EveryNormal = c.KeyframeEvery
	r.kfMu.Lock()
	r.kfOn = c.Keyframes
	r.compModes = cloneMap(c.Components)
	r.kfMu.Unlock()
	if err := r.applyHistoryLocked(c.History); err != nil {
		return fmt.Errorf("history: %w", err)
	}
	r.applyFeatures(c)
	r.ctl = c
	return nil
}

func (r *Recorder) handleControl(req controlReq) {
	r.mu.Lock()
	cur := r.ctl.clone()
	r.mu.Unlock()
	n, diff, warn, err := cur.apply(req.patch)
	if err != nil {
		req.resp <- controlResp{Controls: cur, Err: err}
		return
	}
	if len(diff) == 0 {
		req.resp <- controlResp{Controls: cur}
		return
	}
	ch := ControlChange{Version: n.Version, TsWall: nowWall(), Actor: req.patch.Actor, Reason: req.patch.Reason, Changes: diff, Warnings: warn}
	// audit first: a change that cannot be recorded is not applied
	if err := r.ctlLog.record(n, ch); err != nil {
		req.resp <- controlResp{Controls: cur, Err: fmt.Errorf("audit log: %w", err)}
		return
	}
	if err := r.effect(n); err != nil {
		// roll back to the previous running configuration and record that too
		_ = r.effect(cur)
		rb := ControlChange{Version: n.Version + 1, TsWall: nowWall(), Actor: "agent", Reason: "rollback: " + err.Error(), Changes: []string{fmt.Sprintf("reverted to version %d", cur.Version)}}
		cur.Version = rb.Version
		r.mu.Lock()
		r.ctl.Version = rb.Version
		r.mu.Unlock()
		_ = r.ctlLog.record(cur, rb)
		req.resp <- controlResp{Controls: cur, Err: err}
		return
	}
	r.log.Info("controls changed", "version", n.Version, "actor", ch.Actor, "reason", ch.Reason, "changes", diff)
	req.resp <- controlResp{Controls: n, Change: &ch}
}

// Controls returns the running controls and their guardrail warnings.
func (r *Recorder) Controls() (Controls, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.ctl.clone()
	return c, c.warnings()
}

// SetControls applies a patch through the Run loop.
func (r *Recorder) SetControls(ctx context.Context, p ControlPatch) (controlResp, error) {
	req := controlReq{patch: p, resp: make(chan controlResp, 1)}
	select {
	case r.ctlCh <- req:
	case <-ctx.Done():
		return controlResp{}, ctx.Err()
	}
	select {
	case resp := <-req.resp:
		return resp, resp.Err
	case <-ctx.Done():
		return controlResp{}, ctx.Err()
	}
}

func (r *Recorder) ControlHistory(n int) []ControlChange { return r.ctlLog.history(n) }

// collectComponents adds node-state components to k per their modes.
func (r *Recorder) collectComponents(k *snapshot.Keyframe) {
	health := &CollectionHealth{Ready: true, Errors: map[string]string{}, Backends: map[string]string{}, checkedMono: event.MonoNow()}
	if prev := r.collectionHealth.Load(); prev != nil {
		for name, reason := range prev.Errors {
			health.Errors[name] = reason
		}
	}
	// a trigger-only component is read again only at the next incident: its
	// last failure stays listed (degraded) but does not hold readiness down
	// until then. Readiness reflects what periodic collection can recheck.
	periodicFailed := false
	delete(health.Errors, "tables")
	if k.Error != "" {
		health.Errors["tables"] = k.Error
	}
	for name, mode := range r.compModes {
		health.Backends[name] = r.comps[name].Backend
		if mode == "off" {
			health.Disabled = append(health.Disabled, name)
			delete(health.Errors, name)
		}
		if mode == "off" || (mode == "trigger" && k.Reason != "trigger") {
			continue
		}
		comp, ok := r.comps[name]
		if !ok {
			continue
		}
		v, err := comp.Collect()
		if err == nil {
			var b []byte
			if b, err = json.Marshal(v); err == nil {
				if k.Components == nil {
					k.Components = map[string]json.RawMessage{}
				}
				k.Components[name] = b
				delete(health.Errors, name)
				continue
			}
		}
		k.Error += " " + name + ": " + err.Error()
		health.Errors[name] = err.Error()
		if mode == "keyframe" {
			periodicFailed = true
		}
	}
	if len(health.Errors) > 0 {
		health.Degraded = true
	}
	if periodicFailed || health.Errors["tables"] != "" {
		health.Ready = false
	}
	r.collectionHealth.Store(health)
}
