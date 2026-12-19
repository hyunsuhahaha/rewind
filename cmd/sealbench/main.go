// sealbench measures what persisting one incident costs on the node: the
// current path (bundle.Write: decode + JSON + gzip + per-file fsync + keyframe
// replay + analysis) against the raw seal (bundle.Seal), and what the
// deferred bundle.Materialize costs later. One mode per process, so peak
// memory is not shared between modes.
//
//	sealbench -mode write       -dir D   # current path, analysis included
//	sealbench -mode seal        -dir D   # raw seal
//	sealbench -mode sealz       -dir D   # raw seal, DEFLATE level 1
//	sealbench -mode materialize -dir D   # turn the seal left in D into a bundle
//
// The input is SYNTHETIC but sized like a full incident: by default both
// event budgets full (32 MiB pre + 32 MiB post of 104-byte records) and a
// 90-keyframe window of a 2,000-process / 3,000-socket node. It is built the
// same way (fixed seed) in every process.
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"rewind/internal/analysis"
	"rewind/internal/bundle"
	"rewind/internal/event"
	"rewind/internal/rolling"
	"rewind/internal/sampler"
	"rewind/internal/snapshot"
	"rewind/internal/trigger"
)

type result struct {
	Mode        string  `json:"mode"`
	Label       string  `json:"label,omitempty"`
	Events      int     `json:"events"`
	Keyframes   int     `json:"keyframes"`
	WallS       float64 `json:"wall_s"`
	UserS       float64 `json:"cpu_user_s"`
	SysS        float64 `json:"cpu_sys_s"`
	CPUS        float64 `json:"cpu_s"`
	HeapPeakMB  float64 `json:"heap_peak_over_baseline_mb"`
	RSSPeakMB   float64 `json:"rss_peak_mb"`
	RSSBeforeMB float64 `json:"rss_before_mb"`
	DiskWriteMB float64 `json:"disk_write_bytes_mb"` // /proc/self/io write_bytes (block layer)
	WcharMB     float64 `json:"wchar_mb"`            // bytes passed to write(2)
	OutputMB    float64 `json:"output_mb"`
	OutputFiles int     `json:"output_files"`
	Output      string  `json:"output"`
	AnalysisSHA string  `json:"analysis_sha256,omitempty"`
	Error       string  `json:"error,omitempty"`
}

func main() {
	mode := flag.String("mode", "write", "write | seal | sealz | materialize")
	dir := flag.String("dir", "", "bundle directory (required)")
	preMB := flag.Int("pre-mb", 32, "pre-incident events (MiB of 104-byte records)")
	postMB := flag.Int("post-mb", 32, "post-incident events (MiB)")
	procs := flag.Int("procs", 2000, "processes per keyframe")
	socks := flag.Int("socks", 3000, "sockets per keyframe")
	frames := flag.Int("frames", 90, "keyframes in the window (60 at 2 s before, 30 at 1 s after)")
	label := flag.String("label", "", "free-form label copied to the output")
	noAnalysis := flag.Bool("no-analysis", false, "skip the investigation engine (write / materialize)")
	flag.Parse()
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "-dir is required")
		os.Exit(2)
	}
	lim := bundle.DefaultLimits(*dir)
	lim.MinFreeBytes, lim.MinFreeRatio = 0, 0
	lim.MaxTotalBytes = 1 << 40
	analyze := func(d string) (any, string, error) {
		res, err := analysis.Dir(d)
		return res, res.Verdict, err
	}
	if *noAnalysis {
		analyze = nil
	}

	var in bundle.Input
	if *mode != "materialize" {
		in = buildInput(*preMB<<20, *postMB<<20, *procs, *socks, *frames)
	}
	res := result{Mode: *mode, Label: *label}
	if in.Pre != nil {
		res.Events = in.Pre.Events + in.Post.Events
		res.Keyframes = in.FrozenKeyframes.Len()
	}

	runtime.GC()
	debug.FreeOSMemory()
	res.RSSBeforeMB = mb(procStatusKB("VmRSS") << 10)
	_ = os.WriteFile("/proc/self/clear_refs", []byte("5"), 0) // reset VmHWM
	io0 := procIO()
	heap0 := heapBytes()
	var heapPeak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if h := heapBytes(); h > heapPeak.Load() {
					heapPeak.Store(h)
				}
			}
		}
	}()
	u0, s0 := rusage()
	t0 := time.Now()

	var out string
	var err error
	switch *mode {
	case "write":
		out, _, err = bundle.Write(lim, in, analyze)
	case "seal", "sealz":
		out, _, err = bundle.Seal(lim, in, bundle.SealOptions{Compress: *mode == "sealz"})
	case "materialize":
		pending := bundle.PendingSeals(*dir)
		if len(pending) == 0 {
			err = fmt.Errorf("no seal in %s", *dir)
			break
		}
		var m bundle.Manifest
		out, m, err = bundle.Materialize(lim, pending[0], analyze)
		if err == nil {
			res.Events = m.Observation.Pre.Events + m.Observation.Post.Events
		}
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}

	res.WallS = time.Since(t0).Seconds()
	u1, s1 := rusage()
	close(stop)
	io1 := procIO()
	res.UserS, res.SysS = (u1 - u0).Seconds(), (s1 - s0).Seconds()
	res.CPUS = res.UserS + res.SysS
	if hp := heapPeak.Load(); hp > heap0 {
		res.HeapPeakMB = mb(hp - heap0)
	}
	res.RSSPeakMB = mb(procStatusKB("VmHWM") << 10)
	res.DiskWriteMB = mb(io1["write_bytes"] - io0["write_bytes"])
	res.WcharMB = mb(io1["wchar"] - io0["wchar"])
	res.Output = out
	if err != nil {
		res.Error = err.Error()
	}
	if out != "" {
		n, files := sizeOf(out)
		res.OutputMB, res.OutputFiles = mb(uint64(n)), files
		if b, err := os.ReadFile(filepath.Join(out, "analysis.json")); err == nil {
			res.AnalysisSHA = shaHex(b)
		}
	}
	runtime.KeepAlive(in)
	b, _ := json.Marshal(res)
	fmt.Println(string(b))
	if err != nil {
		os.Exit(1)
	}
}

// ------------------------------------------------------------------ input

var comms = []string{"nginx", "postgres", "java", "kworker/3:1", "containerd", "node", "python3", "redis-server", "fio", "stress-ng-cpu"}

func record(r *rand.Rand, ts uint64) []byte {
	b := make([]byte, event.RecordSize)
	le := binary.LittleEndian
	le.PutUint64(b[0:], ts)
	le.PutUint64(b[8:], uint64(1000+r.Intn(40)))  // cgroup
	le.PutUint64(b[16:], uint64(r.Intn(1e6))*1e3) // task start
	le.PutUint32(b[28:], uint32(r.Intn(12)))      // cpu
	pid := uint32(100 + r.Intn(2000))
	le.PutUint32(b[32:], pid)
	le.PutUint32(b[36:], pid+uint32(r.Intn(8)))
	copy(b[40:56], comms[r.Intn(len(comms))])
	switch x := r.Intn(10); {
	case x < 7:
		le.PutUint32(b[24:], event.TypeSched)
		le.PutUint64(b[56:], uint64(r.ExpFloat64()*2e6)) // delay ns
		le.PutUint32(b[64:], uint32(r.Intn(3)))
	case x < 9:
		le.PutUint32(b[24:], event.TypeBlock)
		le.PutUint64(b[56:], uint64(r.ExpFloat64()*8e6))
		le.PutUint64(b[64:], uint64(r.Int63n(1<<30)))
		le.PutUint32(b[72:], 8<<20|uint32(r.Intn(4)))
		le.PutUint32(b[76:], uint32(4096<<r.Intn(5)))
		le.PutUint32(b[80:], uint32(r.Intn(2)))
	default:
		typ := uint32(event.TypeTCPRetx)
		if r.Intn(2) == 0 {
			typ = event.TypeTCPState
		}
		le.PutUint32(b[24:], typ)
		le.PutUint64(b[56:], uint64(0xffff000000000000)+uint64(r.Intn(3000))*64)
		copy(b[64:68], []byte{10, 0, byte(r.Intn(4)), byte(r.Intn(250))})
		copy(b[80:84], []byte{10, 0, byte(r.Intn(4)), byte(r.Intn(250))})
		le.PutUint16(b[96:], uint16(1024+r.Intn(60000)))
		le.PutUint16(b[98:], uint16([]int{80, 443, 5432, 6379}[r.Intn(4)]))
		b[100], b[101], b[102] = 2, uint8(1+r.Intn(11)), uint8(1+r.Intn(11))
	}
	return b
}

func buildInput(preBytes, postBytes, procs, socks, frames int) bundle.Input {
	r := rand.New(rand.NewSource(42))
	cfg := rolling.DefaultConfig(event.RecordSize)
	cfg.PreBudgetBytes, cfg.PostBudgetBytes, cfg.Retention = preBytes, postBytes, time.Hour
	buf := rolling.New(cfg)
	base := uint64(1_000e9)
	preN, postN := preBytes/event.RecordSize, postBytes/event.RecordSize
	preSpan, postSpan := uint64(120e9), uint64(30e9)
	for i := 0; i < preN; i++ {
		ts := base + uint64(i)*preSpan/uint64(max(preN, 1))
		buf.Append(record(r, ts), ts)
	}
	pre := buf.Freeze()
	freeze := base + preSpan
	for i := 0; i < postN; i++ {
		ts := freeze + 1 + uint64(i)*postSpan/uint64(max(postN, 1))
		buf.Append(record(r, ts), ts)
	}
	post := buf.EndCapture()
	end := freeze + postSpan + 1

	// keyframes: a node with `procs` processes and `socks` sockets, ~3 % of
	// rows changing between frames, a few processes and sockets churning
	store := snapshot.NewStore(0, 1<<30)
	ps := make([]snapshot.Process, procs)
	for i := range ps {
		ps[i] = snapshot.Process{PID: uint32(100 + i), HostPID: uint32(100 + i), PPID: 1, Comm: comms[i%len(comms)], State: "S",
			Threads: uint32(1 + i%16), StartNs: uint64(i) * 1e6, CgroupID: uint64(1000 + i%40), RSSBytes: uint64(1+i%300) << 20}
	}
	ss := make([]snapshot.Socket, socks)
	for i := range ss {
		ss[i] = snapshot.Socket{Sk: 0xffff000000000000 + uint64(i)*64, Family: 2, State: 1, Src: netip.AddrFrom4([4]byte{10, 0, 0, byte(i % 250)}),
			SPort: uint16(1024 + i), Dst: netip.AddrFrom4([4]byte{10, 0, 1, byte(i % 200)}), DPort: 443, Full: true, Source: "iter"}
	}
	nextPID := uint32(100 + procs)
	for f := 0; f < frames; f++ {
		var ts uint64
		if f < frames*2/3 {
			ts = base + uint64(f)*2e9
		} else {
			ts = freeze + uint64(f-frames*2/3)*1e9
		}
		for k := 0; k < procs/33+1; k++ {
			p := &ps[r.Intn(len(ps))]
			p.CPUNs += uint64(r.Intn(1e9))
			p.CtxSwVol += uint64(r.Intn(1000))
		}
		for k := 0; k < socks/33+1; k++ {
			s := &ss[r.Intn(len(ss))]
			s.RecvQ, s.SendQ = uint32(r.Intn(1<<16)), uint32(r.Intn(1<<16))
		}
		if f%5 == 0 { // churn
			i := r.Intn(len(ps))
			ps[i] = snapshot.Process{PID: nextPID, HostPID: nextPID, Comm: "short-lived", State: "R", StartNs: ts}
			nextPID++
		}
		kp := append([]snapshot.Process(nil), ps...)
		ks := append([]snapshot.Socket(nil), ss...)
		store.Add(&snapshot.Keyframe{Reason: "periodic", Method: "synthetic", ProcStart: ts, ProcEnd: ts + 1e6, SockStart: ts + 1e6, SockEnd: ts + 2e6,
			Processes: kp, Sockets: ks,
			Components: map[string]json.RawMessage{"psi": json.RawMessage(`{"cpu_some":` + strconv.Itoa(r.Intn(100)) + `}`)}})
	}

	var samples []sampler.Sample
	var clock []event.ClockPair
	wall0 := time.Unix(1_800_000_000, 0).UTC()
	for t := base - 10e9; t <= end; t += 1e9 {
		s := sampler.Sample{TsMonoNs: t, IntervalSec: 1, Mode: "normal", CPUUtil: r.Float64(), CPUSome: r.Float64() * 100, IOSome: r.Float64() * 10}
		s.TsWall = wall0.Add(time.Duration(t - base)).Format(time.RFC3339Nano)
		samples = append(samples, s)
		clock = append(clock, event.ClockPair{MonoNs: t, Wall: wall0.Add(time.Duration(t - base)), UncertNs: 1000})
	}
	return bundle.Input{
		// fixed id: every mode of a run analyses the same incident, so
		// analysis.json is comparable across Write and Materialize
		ID: "00000000-0000-4000-8000-000000000042", DataOrigin: bundle.OriginSynthetic,
		Trigger: trigger.Trigger{Type: "cpu_saturation", Signal: "psi_cpu_some_pct", TsMonoNs: freeze, Observed: 92, Threshold: 60},
		Pre:     pre, Post: post, FreezeMono: freeze, EndMono: end, EndReason: "capture_duration_elapsed",
		Samples: samples, Clock: clock,
		Policy:        map[string]any{"capture": map[string]any{"duration": "30s"}, "category": "cpu"},
		CaptureStats:  map[string]any{"end_reason": "capture_duration_elapsed"},
		Loss:          bundle.Loss{KernelLost: map[string]uint64{}, KernelFiltered: map[string]uint64{}, KernelSampledOut: map[string]uint64{}},
		KeyframeDelta: true, FrozenKeyframes: store.FreezeWindow(base, end),
	}
}

// ------------------------------------------------------------------ probes

func rusage() (user, sys time.Duration) {
	var r unix.Rusage
	_ = unix.Getrusage(unix.RUSAGE_SELF, &r)
	return time.Duration(r.Utime.Nano()), time.Duration(r.Stime.Nano())
}

var heapSample = []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}

func heapBytes() uint64 {
	metrics.Read(heapSample)
	return heapSample[0].Value.Uint64()
}

func procStatusKB(key string) uint64 {
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, key+":") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				v, _ := strconv.ParseUint(f[1], 10, 64)
				return v
			}
		}
	}
	return 0
}

func procIO() map[string]uint64 {
	out := map[string]uint64{}
	b, _ := os.ReadFile("/proc/self/io")
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			out[k] = n
		}
	}
	return out
}

func sizeOf(p string) (int64, int) {
	var n int64
	files := 0
	_ = filepath.Walk(p, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			n += fi.Size()
			files++
		}
		return nil
	})
	return n, files
}

func mb(b uint64) float64 { return float64(b) / (1 << 20) }

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
