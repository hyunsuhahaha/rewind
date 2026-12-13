package capture

import (
	"strings"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"rewind/internal/kbpf"
	"rewind/internal/trigger"
)

// ModeConfig is a human-readable kernel capture policy.
type ModeConfig struct {
	SchedThresholdUs uint64 `json:"sched_threshold_us"`
	SchedSampleN     uint32 `json:"sched_sample_1_in_n"` // below-threshold sampling, 0 = none
	BlockThresholdUs uint64 `json:"block_threshold_us"`
	BlockSampleN     uint32 `json:"block_sample_1_in_n"`
	TCPStateSampleN  uint32 `json:"tcp_state_sample_1_in_n"` // 1 = all, 0 = none
}

type Duration struct{ time.Duration }

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	d.Duration = v
	return err
}

type Policy struct {
	Version  string                `json:"version"`
	Normal   ModeConfig            `json:"normal"`
	Incident map[string]ModeConfig `json:"incident"` // by category: cpu, disk, network, manual
	// Continuous is the comparison baseline: record everything, all the time.
	Continuous ModeConfig `json:"continuous"`

	CaptureDuration Duration `json:"capture_duration"`
	Cooldown        Duration `json:"cooldown"`
	// Event-rate budgets (events/s emitted by the kernel). Above budget or on
	// any kernel loss the governor coarsens thresholds/sampling.
	MaxEventsPerSecNormal   uint64 `json:"max_events_per_sec_normal"`
	MaxEventsPerSecIncident uint64 `json:"max_events_per_sec_incident"`
	EnabledSources          []string `json:"enabled_sources"`

	Trigger trigger.Policy `json:"trigger"`
}

func DefaultPolicy() Policy {
	return Policy{
		Version: "capture-v1",
		Normal:  ModeConfig{SchedThresholdUs: 5000, SchedSampleN: 2000, BlockThresholdUs: 10000, BlockSampleN: 100, TCPStateSampleN: 1},
		Incident: map[string]ModeConfig{
			"cpu":     {SchedThresholdUs: 1000, SchedSampleN: 100, BlockThresholdUs: 10000, BlockSampleN: 100, TCPStateSampleN: 1},
			"disk":    {SchedThresholdUs: 5000, SchedSampleN: 2000, BlockThresholdUs: 0, BlockSampleN: 1, TCPStateSampleN: 1},
			"network": {SchedThresholdUs: 5000, SchedSampleN: 2000, BlockThresholdUs: 10000, BlockSampleN: 100, TCPStateSampleN: 1},
			"manual":  {SchedThresholdUs: 2000, SchedSampleN: 500, BlockThresholdUs: 1000, BlockSampleN: 10, TCPStateSampleN: 1},
		},
		Continuous:              ModeConfig{SchedThresholdUs: 0, SchedSampleN: 1, BlockThresholdUs: 0, BlockSampleN: 1, TCPStateSampleN: 1},
		CaptureDuration:         Duration{30 * time.Second},
		Cooldown:                Duration{60 * time.Second},
		MaxEventsPerSecNormal:   5000,
		MaxEventsPerSecIncident: 40000,
		EnabledSources:          []string{"sched", "block", "tcp_retransmit", "tcp_state"},
		Trigger:                 trigger.DefaultPolicy(),
	}
}

func LoadPolicy(path string) (Policy, error) {
	p := DefaultPolicy()
	if path == "" {
		return p, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("policy %s: %w", path, err)
	}
	return p, nil
}

func Category(trigType string) string {
	switch trigType {
	case "cpu_psi", "cpu_saturation", "sched_latency":
		return "cpu"
	case "io_psi", "disk_queue", "block_latency":
		return "disk"
	case "tcp_retransmit":
		return "network"
	}
	if strings.HasPrefix(trigType, "state_") {
		return "state" // no event-category boost: the evidence is in the keyframes
	}
	return "manual"
}

func (p Policy) mask() uint32 {
	var m uint32
	for _, s := range p.EnabledSources {
		for i, n := range kbpf.SrcNames {
			if n == s {
				m |= 1 << i
			}
		}
	}
	return m
}

// TCPProtectLevels: governor levels that coarsen every other source before
// TCP state transitions are touched. Socket reconstruction replays these
// transitions: a dropped CLOSE leaves a closed socket in the table, so they
// are thinned last (levels above this, 1/(N*4^(L-TCPProtectLevels))).
const TCPProtectLevels = 4

// Kernel converts a mode config to the kernel struct, coarsened by the
// governor level L: thresholds x2^L, sampling 1/(N*4^L), retransmits 1/4^L,
// TCP state transitions only above TCPProtectLevels.
func (p Policy) Kernel(mc ModeConfig, level int) kbpf.Config {
	scaleT := func(us uint64) uint64 {
		ns := us * 1000
		if level == 0 {
			return ns
		}
		if ns == 0 {
			ns = 100_000 // 100us floor when coarsening a "record all" policy
		}
		return min(ns<<level, uint64(time.Second))
	}
	scaleAt := func(n uint32, l int) uint32 {
		if n == 0 || l <= 0 {
			return n
		}
		v := uint64(n) << (2 * l)
		if v > 1_000_000 {
			return 0
		}
		return uint32(v)
	}
	scaleN := func(n uint32) uint32 { return scaleAt(n, level) }
	return kbpf.Config{
		SchedThreshNs: scaleT(mc.SchedThresholdUs), SchedSampleN: scaleN(mc.SchedSampleN),
		BlockThreshNs: scaleT(mc.BlockThresholdUs), BlockSampleN: scaleN(mc.BlockSampleN),
		TcpStateSampleN: scaleAt(mc.TCPStateSampleN, level-TCPProtectLevels), EnabledMask: p.mask(),
		// retransmits have no threshold: every one is recorded at level 0,
		// 1 in 4^L under the governor (the seen counter stays exact)
		TcpRetxSampleN: scaleN(1),
	}
}
