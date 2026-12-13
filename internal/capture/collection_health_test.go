package capture

import (
	"errors"
	"testing"

	"rewind/internal/event"
	"rewind/internal/snapshot"
)

func TestCollectionHealthRetainsFailureUntilSuccessfulRead(t *testing.T) {
	failed := true
	r := &Recorder{compModes: map[string]string{"cgroup": "trigger"}, comps: map[string]snapshot.Component{
		"cgroup": {Backend: "cgroupfs", Collect: func() (any, error) {
			if failed {
				return nil, errors.New("permission denied")
			}
			return []snapshot.CgroupStat{}, nil
		}},
	}}
	r.collectComponents(&snapshot.Keyframe{Reason: "trigger"})
	if h := r.collectionHealth.Load(); !h.Degraded || h.Errors["cgroup"] == "" {
		t.Fatal("trigger-only failure not reported")
	}
	// a trigger-only component is not read again until the next incident:
	// its failure stays listed but must not hold readiness down until then
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic"})
	if h := r.collectionHealth.Load(); !h.Ready || !h.Degraded || h.Errors["cgroup"] == "" {
		t.Fatalf("trigger-only failure: ready=%v degraded=%v errors=%v", h.Ready, h.Degraded, h.Errors)
	}
	failed = false
	r.collectComponents(&snapshot.Keyframe{Reason: "trigger"})
	if h := r.collectionHealth.Load(); !h.Ready || h.Degraded {
		t.Fatal("successful read did not clear the failure")
	}
	// a component read every keyframe does hold readiness down
	r.compModes["cgroup"] = "keyframe"
	failed = true
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic"})
	if r.collectionHealth.Load().Ready {
		t.Fatal("periodic component failure marked ready")
	}
	failed = false
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic", Error: "process table failed"})
	if r.collectionHealth.Load().Ready {
		t.Fatal("table failure marked ready")
	}
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic"})
	if !r.collectionHealth.Load().Ready {
		t.Fatal("table recovery did not clear readiness failure")
	}
}

func TestReadinessFreshnessAndKeyframesOff(t *testing.T) {
	r := &Recorder{compModes: map[string]string{}, comps: map[string]snapshot.Component{}}
	r.cfg.Keyframes.EveryNormal = 2
	if h := r.Readiness(); h.Ready {
		t.Fatal("ready before the control loop ticked")
	}
	r.lastTick.Store(event.MonoNow())
	// keyframes switched off: nothing to collect, so ready and saying why
	if h := r.Readiness(); !h.Ready || !h.KeyframesOff {
		t.Fatalf("keyframes off: %+v", h)
	}
	r.kfOn, r.kfStore = true, snapshot.NewStore(60e9, 1<<20)
	if h := r.Readiness(); h.Ready {
		t.Fatal("ready with keyframes on but none collected")
	}
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic"})
	if h := r.Readiness(); !h.Ready {
		t.Fatalf("fresh keyframe not ready: %+v", h)
	}
	// collected just after Readiness read the clock: fresh, not "none yet"
	future := *r.collectionHealth.Load()
	future.checkedMono = event.MonoNow() + 5e9
	r.collectionHealth.Store(&future)
	if h := r.Readiness(); !h.Ready {
		t.Fatalf("keyframe newer than the clock read marked not ready: %+v", h)
	}
	old := *r.collectionHealth.Load()
	old.checkedMono = event.MonoNow() - 60e9
	r.collectionHealth.Store(&old)
	if h := r.Readiness(); h.Ready || h.Reason == "" {
		t.Fatalf("stale keyframe marked ready: %+v", h)
	}
	r.lastTick.Store(event.MonoNow() - 30e9)
	if h := r.Readiness(); h.Ready || r.Alive() != true {
		t.Fatalf("stalled loop: ready=%v alive=%v", h.Ready, r.Alive())
	}
}
