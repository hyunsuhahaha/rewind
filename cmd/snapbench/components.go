package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"rewind/internal/snapshot"
)

// componentBench: per-component cost of one collection (experiment K).
// CPU = this process's rusage delta around the call (includes the kernel
// time spent generating the procfs text), wall = elapsed, bytes = size of the
// JSON the component contributes to a keyframe.
func componentBench(n int, gap time.Duration, label string, variants bool) {
	enc := json.NewEncoder(os.Stdout)
	list := snapshot.Registry()
	if variants {
		list = snapshot.BenchVariants()
	}
	for _, c := range list {
		c.Collect() // warm up: buffers, first-open costs, kmsg seek
		var cpu, wall []float64
		var bytesOut, errs int
		var lastErr string
		for i := 0; i < n; i++ {
			u0, s0 := rusage()
			v, w, err := c.Timed()
			u1, s1 := rusage()
			cpu = append(cpu, float64((u1-u0+s1-s0).Microseconds()))
			wall = append(wall, float64(w.Microseconds()))
			if err != nil {
				errs++
				lastErr = err.Error()
				continue
			}
			b, _ := json.Marshal(v)
			bytesOut = len(b)
			time.Sleep(gap)
		}
		if c.Close != nil {
			c.Close()
		}
		enc.Encode(map[string]any{"label": label, "component": c.Name, "n": n, "errors": errs, "last_error": lastErr,
			"cpu_us_p50": pct(cpu, 0.5), "cpu_us_mean": mean(cpu), "wall_us_p50": pct(wall, 0.5), "wall_us_p95": pct(wall, 0.95),
			"json_bytes": bytesOut})
	}
}

func mean(v []float64) float64 {
	t := 0.0
	for _, x := range v {
		t += x
	}
	return t / float64(max(len(v), 1))
}

// cgroupCheck: the iterator must report what the cgroup files report.
func cgroupCheck() {
	it, err := snapshot.LoadCgroupIter("/sys/fs/cgroup")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer it.Close()
	fileC := snapshot.CgroupComponentLevel("/sys/fs/cgroup", 64, "full")
	fv, _ := fileC.Collect()
	files := map[string]snapshot.CgroupStat{}
	for _, c := range fv.([]snapshot.CgroupStat) {
		files[c.Path] = c
	}
	rows, err := it.Cgroups()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	res := map[string]int{"iter": len(rows), "files": len(files)}
	var examples []string
	for _, r := range rows {
		f, ok := files[r.Path]
		if !ok {
			res["only_iter"]++
			if len(examples) < 6 {
				examples = append(examples, "only_iter "+r.Path)
			}
			continue
		}
		res["both"]++
		chk := func(name string, a, b uint64, tol uint64) {
			d := a - b
			if b > a {
				d = b - a
			}
			if d > tol {
				res[name+"_diff"]++
				if len(examples) < 8 {
					examples = append(examples, fmt.Sprintf("%s %s iter=%d files=%d", r.Path, name, a, b))
				}
			}
		}
		chk("nr_throttled", r.NrThrottled, f.NrThrottled, 2)
		chk("nr_periods", r.NrPeriods, f.NrPeriods, 20)
		chk("oom_kill", r.OOMKill, f.OOMKill, 0)
		chk("max_events", r.MemMaxEvents, f.MemMaxEvents, 0)
		chk("pids_current", r.PidsCurrent, f.PidsCurrent, 2)
		chk("pids_max", r.PidsMax, f.PidsMax, 0)
		chk("mem_current", r.MemCurrent>>20, f.MemCurrent>>20, 4) // MiB, racing allocations
	}
	res["overflow"], res["path_resolves"] = int(it.Overflow), it.Resolves
	json.NewEncoder(os.Stdout).Encode(map[string]any{"counts": res, "examples": examples})
}
