package snapshot

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCgroupFallbackIncludesDeepPodScopes(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory pids"), 0600)
	leaf := filepath.Join(root, "kubepods.slice", "burstable.slice", "pod.slice", "container.scope")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(leaf, "cpu.stat"), []byte("nr_periods 100\nnr_throttled 99\nthrottled_usec 5000\n"), 0600)
	v, err := CgroupComponent(root, 64, true).Collect()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range v.([]CgroupStat) {
		if row.NrPeriods == 100 && row.NrThrottled == 99 {
			return
		}
	}
	t.Fatal("container CPU counters missing below depth 3")
}

func TestCgroupMissingRootIsNotZeroCounters(t *testing.T) {
	_, err := CgroupComponent(filepath.Join(t.TempDir(), "missing"), 64, true).Collect()
	if err == nil {
		t.Fatal("missing cgroup tree reported as success")
	}
}
