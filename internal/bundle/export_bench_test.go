package bundle

import (
	"runtime"
	"testing"

	"rewind/internal/rolling"
	"rewind/internal/snapshot"
	"rewind/internal/trigger"
)

// Run the two modes separately with -benchtime=1x under the same container
// memory limit. Allocated bytes from -benchmem are not peak resident memory.
func BenchmarkKeyframeBundleExport(b *testing.B) {
	for _, mode := range []string{"frozen", "materialized"} {
		b.Run(mode, func(b *testing.B) {
			store := snapshot.NewStore(0, 32<<20)
			for frame := uint64(1); frame <= 90; frame++ {
				sockets := make([]snapshot.Socket, 20000)
				for i := range sockets {
					sockets[i] = snapshot.Socket{Sk: uint64(i + 1), State: 1}
				}
				sockets[0].RecvQ = uint32(frame)
				ts := frame * 2e9
				store.Add(&snapshot.Keyframe{Method: "synthetic-memory-regression", ProcEnd: ts, SockEnd: ts, Sockets: sockets})
			}
			limits := DefaultLimits(b.TempDir())
			limits.MinFreeBytes, limits.MinFreeRatio = 0, 0
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				in := Input{ID: trigger.NewID(), DataOrigin: OriginSynthetic,
					Trigger: trigger.Trigger{Type: "manual", TsMonoNs: 120e9}, FreezeMono: 120e9, EndMono: 180e9,
					Pre: &rolling.Snapshot{}, Post: &rolling.Snapshot{}, KeyframeDelta: true}
				if mode == "frozen" {
					in.FrozenKeyframes = store.FreezeWindow(0, 181e9)
				} else {
					in.Keyframes = store.Window(0, 181e9)
				}
				dir, _, err := Write(limits, in, nil)
				if err != nil {
					b.Fatal(err)
				}
				if !Verify(dir).OK {
					b.Fatal("export failed verification")
				}
			}
			runtime.KeepAlive(store)
		})
	}
}
