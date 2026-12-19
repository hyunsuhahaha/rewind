// Package bundle writes, reads, verifies and retains Incident Bundles:
//
//	incident-{uuid}/
//	  manifest.json          identity, windows, policy, checksums, loss
//	  pre-events.jsonl.gz    events recorded before the trigger (rolling buffer snapshot)
//	  post-events.jsonl.gz   events recorded during adaptive capture
//	  metrics.json           per-second samples (always-on baseline) for both windows
//	  capture-stats.json     recorder counters: losses, evictions, adaptations
//	  analysis.json          rule-based investigation output
//
// Bundles are written to a temp dir and published with an atomic rename in
// the same filesystem. A bundle without status "complete" is incomplete.
package bundle

import (
	"time"

	"rewind/internal/event"
	"rewind/internal/sampler"
	"rewind/internal/sysinfo"
	"rewind/internal/trigger"
)

const SchemaVersion = "rewind.bundle/v1"

const (
	StatusComplete   = "complete"
	StatusIncomplete = "incomplete"
	// StatusSealed: raw evidence sealed at incident time, not yet
	// materialised into a bundle (see seal.go)
	StatusSealed = "sealed"

	OriginLive      = "live-kernel"
	OriginSynthetic = "synthetic"
)

type FileEntry struct {
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	Events int    `json:"events,omitempty"`
}

type Window struct {
	FromMonoNs uint64  `json:"from_mono_ns"`
	ToMonoNs   uint64  `json:"to_mono_ns"`
	FromWall   string  `json:"from_wall"`
	ToWall     string  `json:"to_wall"`
	Seconds    float64 `json:"seconds"`
	Events     int     `json:"events"`
}

type Observation struct {
	// Pre: oldest recorded event .. freeze. Its length depends on the event
	// rate (byte budget) and the retention limit; it is what was ACTUALLY kept.
	Pre  Window `json:"pre"`
	Post Window `json:"post"`
	// Samples: the per-second metric window (independent of event retention).
	SamplesFromMonoNs uint64 `json:"samples_from_mono_ns"`
	SamplesToMonoNs   uint64 `json:"samples_to_mono_ns"`
	EndReason         string `json:"capture_end_reason"`
}

type Loss struct {
	KernelLost         map[string]uint64 `json:"kernel_ringbuf_lost"`       // reserve failures per source
	KernelFiltered     map[string]uint64 `json:"kernel_policy_filtered"`    // below threshold / focus
	KernelSampledOut   map[string]uint64 `json:"kernel_sampled_out"`        // intentional sampling
	UserspaceDropped   uint64            `json:"userspace_dropped"`         // no chunk available
	PostBudgetDropped  uint64            `json:"post_budget_dropped"`       // capture stopped early
	EvictedBeforeFreeze uint64           `json:"history_evicted_before_freeze"` // normal ageing of the ring
	TruncatedPreEvents int               `json:"truncated_pre_events"`      // dropped to fit per-incident size cap
	TruncatedPostEvents int              `json:"truncated_post_events"`
	// events stamped before the capture end but read from the kernel ring
	// buffer only after it (reader lag): not in this bundle
	ArrivedAfterCaptureEnd uint64 `json:"arrived_after_capture_end"`
	// bytes by which the bundle exceeds the per-incident cap (0 = within it):
	// non-event files are written first and events get the remainder, but
	// events always keep a floor share and analysis.json is not trimmed
	SizeCapOvershootBytes int64 `json:"size_cap_overshoot_bytes,omitempty"`
	Notes              []string          `json:"notes"`
}

type Manifest struct {
	SchemaVersion      string              `json:"schema_version"`
	EventSchemaVersion string              `json:"event_schema_version"`
	IncidentID         string              `json:"incident_id"`
	Status             string              `json:"status"`
	DataOrigin         string              `json:"data_origin"`
	CreatedAt          time.Time           `json:"created_at"`
	AgentVersion       string              `json:"agent_version"`
	Node               sysinfo.NodeInfo    `json:"node"`
	Trigger            trigger.Trigger     `json:"trigger"`
	RelatedSignals     []trigger.Trigger   `json:"related_signals"`
	Observation        Observation         `json:"observation"`
	CapturePolicy      any                 `json:"capture_policy"`
	Files              []FileEntry         `json:"files"`
	Loss               Loss                `json:"loss"`
	ClockSync          []event.ClockPair   `json:"clock_sync"`
	Errors             []string            `json:"errors,omitempty"`
	// Seal is set when the bundle was materialised from a raw seal: when the
	// evidence was sealed on the node and what sealing cost, vs. when the
	// bundle files were produced.
	Seal *SealInfo `json:"seal,omitempty"`
}

type Metrics struct {
	Note    string           `json:"note"`
	Samples []sampler.Sample `json:"samples"`
}

// Summary is the list view of a bundle.
type Summary struct {
	ID           string    `json:"id"`
	Dir          string    `json:"dir"`
	Status       string    `json:"status"`
	DataOrigin   string    `json:"data_origin"`
	CreatedAt    time.Time `json:"created_at"`
	Node         string    `json:"node"`
	TriggerType  string    `json:"trigger_type"`
	TriggerWall  string    `json:"trigger_wall"`
	PreSeconds   float64   `json:"pre_seconds"`
	PostSeconds  float64   `json:"post_seconds"`
	Events       int       `json:"events"`
	EventLoss    uint64    `json:"event_loss"`
	Bytes        int64     `json:"bytes"`
	TopCandidate string    `json:"top_candidate,omitempty"`
	TopTitle     string    `json:"top_title,omitempty"`
	TopVerdict   string    `json:"top_verdict,omitempty"`
	TopCategory  string    `json:"top_category,omitempty"`
	TopScore     float64   `json:"top_score,omitempty"`
	Verdict      string    `json:"verdict,omitempty"`
	Error        string    `json:"error,omitempty"`
}
