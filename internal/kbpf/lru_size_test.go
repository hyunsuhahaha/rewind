package kbpf

import (
	"testing"

	"github.com/cilium/ebpf"
)

// The LRU maps are resized at load time without changing the C object.
func TestLRUMapsResizedAtLoad(t *testing.T) {
	spec, err := loadRewind()
	if err != nil {
		t.Fatal(err)
	}
	for name := range lruMapEntries {
		m, ok := spec.Maps[name]
		if !ok {
			t.Fatalf("map %s not in the object", name)
		}
		if m.Type != ebpf.LRUHash {
			t.Fatalf("map %s is %v, want LRU hash", name, m.Type)
		}
	}
	sizeLRUMaps(spec)
	for name, n := range lruMapEntries {
		if got := spec.Maps[name].MaxEntries; got != n {
			t.Errorf("%s max_entries %d, want %d", name, got, n)
		}
	}
}
