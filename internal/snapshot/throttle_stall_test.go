package snapshot

import "testing"

func TestThrottledStallLooksInsideTheThrottledCgroup(t *testing.T) {
	pod := "/kubepods.slice/pod.slice"
	scope := pod + "/c.scope"
	throttle := map[string]float64{"/": 0, pod: 100, scope: 100, "/other.slice": 40}
	press := map[string]float64{"/": 77, "/kubepods.slice": 75, pod: 74, scope: 72, "/other.slice": 90}
	path, v, ok := throttledStall(throttle, press)
	if !ok || path != scope || v != 72 {
		t.Fatalf("got %q %g %v, want the deepest throttled cgroup's own stall (%q 72)", path, v, ok, scope)
	}
	if _, _, ok := throttledStall(map[string]float64{"/": 100}, press); ok {
		t.Fatal("root throttling must not qualify")
	}
}
