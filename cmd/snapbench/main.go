// snapbench measures the cost of one state keyframe per collection method
// (experiment H). It runs N snapshots back to back and reports wall time
// percentiles and CPU per snapshot (process rusage: includes kernel time
// spent inside the BPF iterator or procfs handlers, and Go GC).
//
//	snapbench -method tasks-iter -n 50
//	snapbench -check      # cross-check record sets between methods
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"golang.org/x/sys/unix"

	"rewind/internal/snapshot"
)

type result struct {
	Method      string  `json:"method"`
	N           int     `json:"n"`
	Records     int     `json:"records"`
	Bytes       int     `json:"bytes"`
	SyscallsEst int     `json:"syscalls_est"`
	WallP50Us   float64 `json:"wall_p50_us"`
	WallP95Us   float64 `json:"wall_p95_us"`
	WallMaxUs   float64 `json:"wall_max_us"`
	UserUsPer   float64 `json:"user_us_per_snap"`
	SysUsPer    float64 `json:"sys_us_per_snap"`
	CPUUsPer    float64 `json:"cpu_us_per_snap"`
	Label       string  `json:"label,omitempty"`
}

func rusage() (user, sys time.Duration) {
	var r unix.Rusage
	_ = unix.Getrusage(unix.RUSAGE_SELF, &r)
	return time.Duration(r.Utime.Nano()), time.Duration(r.Stime.Nano())
}

func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	i := int(p * float64(len(s)-1))
	return s[i]
}

func main() {
	method := flag.String("method", "tasks-iter", "tasks-proc | tasks-iter | tcp-proc | tcp-diag | tcp-iter")
	n := flag.Int("n", 50, "snapshots")
	gap := flag.Duration("gap", 20*time.Millisecond, "pause between snapshots")
	label := flag.String("label", "", "free-form label copied to the output")
	check := flag.Bool("check", false, "cross-check methods instead of benchmarking")
	encode := flag.Int("encode", 0, "collect this many keyframes (iter) at -interval and report full vs delta encoding sizes")
	interval := flag.Duration("interval", time.Second, "keyframe interval for -encode")
	truth := flag.String("truth", "", "write ground-truth socket tables (iter, random 0.3-1.7 s apart) to this JSONL file until killed")
	evalBundle := flag.String("eval", "", "evaluate reconstruction of the bundle dir against -truth-file")
	truthFile := flag.String("truth-file", "", "ground truth for -eval")
	comps := flag.Bool("components", false, "benchmark every state component collector (experiment K)")
	cgcheck := flag.Bool("cgcheck", false, "cross-check the cgroup iterator against the cgroup files")
	variants := flag.Bool("variants", false, "with -components: benchmark the alternative collectors instead (experiment K2)")
	indBundle := flag.String("indicators", "", "print component indicators of this bundle's trigger keyframe (experiment L)")
	faultStart := flag.Uint64("fault-start", 0, "monotonic ns when the fault was injected (baseline ends here)")
	flag.Parse()
	if *indBundle != "" {
		if err := indicatorEval(*indBundle, *faultStart, *label); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *cgcheck {
		cgroupCheck()
		return
	}
	if *comps {
		componentBench(*n, *gap, *label, *variants)
		return
	}
	if *evalBundle != "" {
		if err := evalRecon(*evalBundle, *truthFile, *label); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	var it *snapshot.Iter
	needIter := *check || *encode > 0 || *truth != "" || *method == "tasks-iter" || *method == "tcp-iter"
	if needIter {
		var err error
		if it, err = snapshot.LoadIter(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer it.Close()
	}
	pf, dg := snapshot.NewProcfs(), snapshot.NewDiag()
	if *check {
		crossCheck(it, pf, dg)
		return
	}
	if *encode > 0 {
		encodeBench(it, *encode, *interval, *label)
		return
	}
	if *truth != "" {
		writeTruth(it, *truth)
		return
	}
	run := func() (snapshot.Cost, error) {
		var c snapshot.Cost
		var err error
		switch *method {
		case "tasks-proc":
			_, c, err = pf.Processes()
		case "tasks-iter":
			_, c, err = it.Processes()
		case "tcp-proc":
			_, c, err = pf.Sockets()
		case "tcp-diag":
			_, c, err = dg.Sockets()
		case "tcp-iter":
			_, c, err = it.Sockets()
		default:
			err = fmt.Errorf("unknown method %q", *method)
		}
		return c, err
	}
	if _, err := run(); err != nil { // warm-up
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	walls := make([]float64, 0, *n)
	var last snapshot.Cost
	var cpuTotal, userTotal, sysTotal time.Duration
	for i := 0; i < *n; i++ {
		u0, s0 := rusage()
		c, err := run()
		u1, s1 := rusage()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		userTotal += u1 - u0
		sysTotal += s1 - s0
		cpuTotal += (u1 - u0) + (s1 - s0)
		walls = append(walls, float64(c.Wall.Microseconds()))
		last = c
		time.Sleep(*gap)
	}
	res := result{
		Method: *method, N: *n, Records: last.Records, Bytes: last.Bytes, SyscallsEst: last.Syscalls,
		WallP50Us: pct(walls, 0.5), WallP95Us: pct(walls, 0.95), WallMaxUs: pct(walls, 1),
		UserUsPer: float64(userTotal.Microseconds()) / float64(*n),
		SysUsPer:  float64(sysTotal.Microseconds()) / float64(*n),
		CPUUsPer:  float64(cpuTotal.Microseconds()) / float64(*n), Label: *label,
	}
	json.NewEncoder(os.Stdout).Encode(res)
}

// crossCheck compares what each method sees. Snapshots are taken back to back,
// so a small difference is expected from processes/sockets changing meanwhile.
func crossCheck(it *snapshot.Iter, pf *snapshot.Procfs, dg *snapshot.Diag) {
	pp, _, _ := pf.Processes()
	ip, _, _ := it.Processes()
	pm := map[uint32]snapshot.Process{}
	for _, p := range pp {
		pm[p.PID] = p
	}
	same, onlyIter, stateDiff, threadDiff, ppidDiff, rssDiff := 0, 0, 0, 0, 0, 0
	for _, p := range ip {
		q, ok := pm[p.PID]
		if !ok {
			onlyIter++
			continue
		}
		same++
		delete(pm, p.PID)
		if q.State != p.State {
			stateDiff++
		}
		if q.Threads != p.Threads {
			threadDiff++
		}
		if q.PPID != p.PPID && p.PPID != 0 {
			ppidDiff++
		}
		if q.RSSBytes != p.RSSBytes {
			rssDiff++
		}
	}
	fmt.Printf("processes: procfs=%d iter=%d both=%d only_procfs=%d only_iter=%d | diff state=%d threads=%d ppid=%d rss=%d\n",
		len(pp), len(ip), same, len(pm), onlyIter, stateDiff, threadDiff, ppidDiff, rssDiff)

	ps, _, _ := pf.Sockets()
	ds, _, _ := dg.Sockets()
	is, _, _ := it.Sockets()
	set := func(v []snapshot.Socket) map[snapshot.Key]snapshot.Socket {
		m := map[snapshot.Key]snapshot.Socket{}
		for _, s := range v {
			m[s.Key()] = s
		}
		return m
	}
	ms, md, mi := set(ps), set(ds), set(is)
	cmp := func(name string, a, b map[snapshot.Key]snapshot.Socket) {
		both, st, q := 0, 0, 0
		for k, x := range a {
			if y, ok := b[k]; ok {
				both++
				if x.State != y.State {
					st++
				}
				// LISTEN rows differ by definition: procfs prints tx=0, sock_diag/iter print the max backlog
				if x.RecvQ != y.RecvQ || (x.State != 10 && x.SendQ != y.SendQ) {
					q++
				}
			}
		}
		fmt.Printf("sockets %-16s a=%d b=%d both=%d state_diff=%d queue_diff=%d\n", name, len(a), len(b), both, st, q)
	}
	cmp("procfs~iter", ms, mi)
	cmp("sock_diag~iter", md, mi)
}

// encodeBench collects a series of keyframes and compares storage options:
// in-memory structs, full JSON, row-level delta JSON, each gzip'd.
func encodeBench(it *snapshot.Iter, n int, interval time.Duration, label string) {
	var kfs []*snapshot.Keyframe
	var mem int
	next := time.Now()
	for i := 0; i < n; i++ {
		k := snapshot.Take(it, "bpf_iter", "periodic")
		k.Seq = uint64(i + 1)
		kfs = append(kfs, k)
		mem += k.MemBytes()
		next = next.Add(interval)
		time.Sleep(time.Until(next))
	}
	size := func(delta bool) (raw, gz int, cpuUs float64) {
		var b bytes.Buffer
		u0, s0 := rusage()
		snapshot.Encode(&b, kfs, delta)
		raw = b.Len()
		var g bytes.Buffer
		w, _ := gzip.NewWriterLevel(&g, gzip.BestSpeed)
		w.Write(b.Bytes())
		w.Close()
		u1, s1 := rusage()
		return raw, g.Len(), float64((u1-u0+s1-s0).Microseconds())
	}
	fr, fg, fc := size(false)
	dr, dg, dc := size(true)
	// verify the delta stream decodes back to the same tables
	var b bytes.Buffer
	snapshot.Encode(&b, kfs, true)
	back, err := snapshot.Decode(&b)
	ok := err == nil && len(back) == len(kfs)
	for i := 0; ok && i < len(kfs); i++ {
		ok = len(back[i].Processes) == len(kfs[i].Processes) && len(back[i].Sockets) == len(kfs[i].Sockets)
	}
	// In-memory history options, per keyframe after the first:
	//  structs: keep row-level delta as Go structs (no serialisation)
	//  gzdelta: keep row-level delta as gzip'd JSON bytes
	var structBytes, gzBytes int
	var structUs, gzUs float64
	for i := 1; i < len(kfs); i++ {
		u0, s0 := rusage()
		pu, pd, su, sd := snapshot.Diff(kfs[i-1], kfs[i])
		u1, s1 := rusage()
		structUs += float64((u1 - u0 + s1 - s0).Microseconds())
		structBytes += len(pu)*144 + len(pd)*16 + len(su)*112 + len(sd)*24
		var b bytes.Buffer
		u0, s0 = rusage()
		w, _ := gzip.NewWriterLevel(&b, gzip.BestSpeed)
		snapshot.Encode(w, []*snapshot.Keyframe{kfs[i-1], kfs[i]}, true)
		w.Close()
		u1, s1 = rusage()
		gzUs += float64((u1 - u0 + s1 - s0).Microseconds())
		gzBytes += b.Len()
	}
	// the gz measurement above encodes prev(full)+delta; subtract the full part
	var fb bytes.Buffer
	fw, _ := gzip.NewWriterLevel(&fb, gzip.BestSpeed)
	snapshot.Encode(fw, kfs[:1], false)
	fw.Close()
	m := len(kfs) - 1
	last := kfs[len(kfs)-1]
	json.NewEncoder(os.Stdout).Encode(map[string]any{
		"mem_delta_structs_per_kf": structBytes / max(m, 1), "diff_cpu_us_per_kf": structUs / float64(max(m, 1)),
		"mem_delta_gz_per_kf": max(gzBytes/max(m, 1)-fb.Len(), 0), "gz_encode_cpu_us_per_kf": gzUs / float64(max(m, 1)),
		"full_gz_bytes": fb.Len(),
		"label": label, "keyframes": n, "interval_s": interval.Seconds(),
		"processes": len(last.Processes), "sockets": len(last.Sockets),
		"mem_bytes_per_kf": mem / n, "full_json_per_kf": fr / n, "full_gz_per_kf": fg / n,
		"delta_json_per_kf": dr / n, "delta_gz_per_kf": dg / n,
		"encode_cpu_us_full": fc, "encode_cpu_us_delta": dc, "delta_roundtrip_ok": ok,
	})
}
