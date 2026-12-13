package capture

import (
	"errors"
	"testing"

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
	if r.collectionHealth.Load().Ready {
		t.Fatal("failed collection marked ready")
	}
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic"})
	if r.collectionHealth.Load().Ready {
		t.Fatal("skipping trigger-only collection cleared the error")
	}
	failed = false
	r.collectComponents(&snapshot.Keyframe{Reason: "trigger"})
	if !r.collectionHealth.Load().Ready {
		t.Fatal("successful read did not recover readiness")
	}
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic", Error: "process table failed"})
	if r.collectionHealth.Load().Ready {
		t.Fatal("table failure marked ready")
	}
	r.collectComponents(&snapshot.Keyframe{Reason: "periodic"})
	if !r.collectionHealth.Load().Ready {
		t.Fatal("table recovery did not clear readiness failure")
	}
}
