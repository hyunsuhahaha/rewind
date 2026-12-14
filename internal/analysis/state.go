package analysis

import (
	"fmt"
	"regexp"
	"strings"

	"rewind/internal/snapshot"
)

// State-based candidates: failure modes that per-second signals (PSI,
// run-queue, block latency, retransmits) cannot name, read from the node
// state indicators of the bundle's state keyframes (state-summary.json).
//
// Scoring follows the rest of the engine and is fixed before evaluation
// (docs/investigation.md):
//
//	+2  the failure-mode counter itself moved (primary)
//	+2  an independent observation agrees: another kernel accounting source,
//	    or the same entity seen by a second counter
//	+1  context that makes the reading more specific, at most once per
//	    candidate. The primary gauge's own trend ("rising") and its
//	    concentration on one entity are context: they are the same signal
//	    read again, not a second observation.
//
// supported >= 4 therefore always means two independent observations agree;
// one counter alone, with any context, is at most "weak" (and a weak top
// candidate leaves the incident verdict "unknown").

type stateView struct {
	byKey map[string]snapshot.Indicator
}

func newStateView(s *snapshot.Summary) *stateView {
	v := &stateView{byKey: map[string]snapshot.Indicator{}}
	if s != nil {
		for _, i := range s.Changes {
			v.byKey[i.Component+"."+i.Name] = i
		}
	}
	return v
}

func (v *stateView) get(k string) (snapshot.Indicator, bool) { i, ok := v.byKey[k]; return i, ok }
func (v *stateView) fired(k string) bool                     { i, ok := v.byKey[k]; return ok && i.Fired }
func (v *stateView) empty() bool                             { return len(v.byKey) == 0 }

func indText(i snapshot.Indicator) string {
	t := fmt.Sprintf("%s.%s = %s %s (baseline %s)", i.Component, i.Name, num(i.Value), i.Unit, num(i.Baseline))
	if len(i.Top) > 0 {
		var parts []string
		for _, c := range i.Top {
			parts = append(parts, fmt.Sprintf("%s: %s", c.Name, num(c.Value)))
		}
		t += "; largest: " + strings.Join(parts, ", ")
	}
	if i.Trend != "" && i.Trend != "flat" {
		t += "; trend " + i.Trend
	}
	return t
}

func num(v float64) string {
	switch {
	case v == float64(int64(v)):
		return fmt.Sprintf("%d", int64(v))
	case v >= 100:
		return fmt.Sprintf("%.0f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

func topName(i snapshot.Indicator) string {
	if len(i.Top) > 0 {
		return i.Top[0].Name
	}
	return ""
}

// throttledStall: the throttled cgroup's own tasks stalled for CPU. Bundles
// with cgroup.throttled_cpu_pressure_pct carry the stall of that cgroup's
// subtree; older bundles only have the node-wide top list, where a pressure
// cgroup counts only if it is the throttled cgroup or below it (an ancestor's
// PSI includes every child, so it would agree with any throttling).
func throttledStall(sv *stateView, path string) (snapshot.Indicator, bool) {
	if p, ok := sv.get("cgroup.throttled_cpu_pressure_pct"); ok {
		return p, p.Fired
	}
	p, ok := sv.get("cgroup.max_cpu_pressure_pct")
	if !ok || !p.Fired || path == "" {
		return p, false
	}
	for _, c := range p.Top {
		if c.Name != "/" && c.Name != "" && (c.Name == path || strings.HasPrefix(c.Name, strings.TrimSuffix(path, "/")+"/")) {
			return p, true
		}
	}
	return p, false
}

// related: same cgroup, or one contains the other. The root contains every
// cgroup and so relates to nothing.
func relatedPath(a, b string) bool {
	if a == "" || b == "" || a == "/" || b == "/" {
		return false
	}
	a, b = strings.TrimSuffix(a, "/")+"/", strings.TrimSuffix(b, "/")+"/"
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func anyRelated(i snapshot.Indicator, path string) bool {
	for _, c := range i.Top {
		if relatedPath(c.Name, path) {
			return true
		}
	}
	return false
}

var killedRe = regexp.MustCompile(`Killed process (\d+) \(([^)]+)\)`)

const refState = "state-summary.json changes"

func stateCandidates(sv *stateView, nodeMemPSIRose bool) []Candidate {
	if sv.empty() {
		return nil
	}
	f := func(i snapshot.Indicator) Evidence { return Evidence{Kind: "fact", Text: indText(i), Ref: refState} }
	inf := func(t string) Evidence { return Evidence{Kind: "inference", Text: t, Ref: refState} }
	cgEntity := func(path, role string, i snapshot.Indicator) Entity {
		return Entity{Kind: "cgroup", Key: "cgroup:" + path, Label: path, Values: map[string]any{"role": role, i.Name: i.Top[0].Value}}
	}
	var out []Candidate

	// ---- cgroup CPU throttling (CFS bandwidth limit)
	{
		c := Candidate{ID: "cgroup_cpu_throttling", Title: "CPU limit throttling (cgroup cpu.max)", Category: "cpu"}
		thr, ok := sv.get("cgroup.max_throttled_pct")
		if ok && thr.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(thr))
			path := topName(thr)
			if path != "" {
				c.Entities = append(c.Entities, cgEntity(path, "throttled", thr))
			}
			if p, ok := throttledStall(sv, path); ok {
				c.Score += 2
				c.Supporting = append(c.Supporting, f(p), inf("the same cgroup's tasks were stalled waiting for CPU (cgroup cpu.pressure) while it was throttled: the limit, not only the counter, delayed work"))
			} else {
				c.Contradicting = append(c.Contradicting, inf("no matching CPU stall (cgroup cpu.pressure) for the throttled cgroup: the workload may have been throttled without measurable delay"))
			}
			if busy, ok := sv.get("sched.cpu_busy_pct"); ok && !busy.Fired {
				c.Score++
				c.Supporting = append(c.Supporting, inf(fmt.Sprintf("the node was not saturated (CPU busy %s%%): delay comes from the cgroup's quota, not from node-wide contention", num(busy.Value))))
			}
		} else if ok {
			c.Contradicting = append(c.Contradicting, f(thr))
		}
		c.NextSteps = []string{"compare the throttled cgroup's cpu.max with its usage; raise the quota or remove the limit if latency matters more than isolation",
			"check whether a burst (GC, startup, batch) exceeds the quota period (cpu.max period, default 100 ms)"}
		out = append(out, c)
	}

	// ---- OOM kill
	{
		c := Candidate{ID: "memory_oom", Title: "Out-of-memory kill", Category: "memory"}
		var primary *snapshot.Indicator
		for _, k := range []string{"cgroup.oom_kill", "memory.oom_kill"} {
			if i, ok := sv.get(k); ok && i.Fired {
				i := i
				primary = &i
				break
			}
		}
		if primary != nil {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(*primary))
			if p := topName(*primary); p != "" && primary.Component == "cgroup" {
				c.Entities = append(c.Entities, cgEntity(p, "oom_killed_in", *primary))
			}
			if k, ok := sv.get("kmsg.kernel_warnings"); ok && k.Fired && strings.Contains(strings.ToLower(k.Detail), "out of memory") {
				c.Score += 2
				c.Supporting = append(c.Supporting, Evidence{Kind: "fact", Text: "kernel log: " + trunc(k.Detail, 300), Ref: "state keyframes kmsg"})
				for _, m := range killedRe.FindAllStringSubmatch(k.Detail, 3) {
					c.Entities = append(c.Entities, Entity{Kind: "process", Key: "pid:" + m[1], Label: m[2], Values: map[string]any{"role": "oom_victim"}})
				}
			}
			if mm, ok := sv.get("cgroup.memory_max_events"); ok && mm.Fired {
				c.Score++
				c.Supporting = append(c.Supporting, f(mm), inf("the cgroup hit its memory.max: the kill is a container/cgroup limit, not node-wide memory exhaustion"))
			}
		}
		c.NextSteps = []string{"compare the victim's memory.max with its working set (memory.stat anon/file); a leak shows steady growth before the kill",
			"check whether the OOM was cgroup-local (memory.events) or global (dmesg 'Out of memory' without 'Memory cgroup')"}
		out = append(out, c)
	}

	// ---- memory pressure (reclaim stalls) short of OOM
	{
		c := Candidate{ID: "memory_pressure", Title: "Memory pressure (reclaim stalls)", Category: "memory"}
		mp, ok := sv.get("cgroup.max_memory_pressure_pct")
		path := ""
		if ok && mp.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(mp))
			path = topName(mp)
			if path != "" {
				c.Entities = append(c.Entities, cgEntity(path, "memory_stalled", mp))
			}
		} else if nodeMemPSIRose {
			c.Score += 2
			c.Supporting = append(c.Supporting, Evidence{Kind: "fact", Text: "node memory PSI rose (see psi_mem_some in metrics)", Ref: "metrics.json psi_mem_some_pct"})
		}
		if c.Score > 0 {
			for _, k := range []string{"cgroup.memory_high_events", "memory.pgscan_direct_per_s", "memory.allocstall_per_s", "memory.workingset_refault_per_s"} {
				if i, ok := sv.get(k); ok && i.Fired && (k != "cgroup.memory_high_events" || path == "" || anyRelated(i, path)) {
					c.Score += 2
					c.Supporting = append(c.Supporting, f(i), inf("reclaim activity confirms that tasks stalled because memory had to be reclaimed"))
					break
				}
			}
		}
		c.NextSteps = []string{"look at memory.stat of the stalled cgroup (anon vs file, workingset_refault) to tell a growing heap from a too-small page cache",
			"memory.high throttles allocations without killing: raise it or reduce the working set"}
		out = append(out, c)
	}

	// ---- pid exhaustion (fork failures)
	{
		c := Candidate{ID: "pid_exhaustion", Title: "Process/thread limit reached (pids.max)", Category: "process"}
		if p, ok := sv.get("cgroup.max_pids_pct"); ok && p.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(p), inf("fork/clone fails with EAGAIN once pids.current reaches pids.max"))
			if path := topName(p); path != "" {
				c.Entities = append(c.Entities, cgEntity(path, "at_pids_limit", p))
			}
			// pids.max counts threads too: either table can show the growth
			// (thread counts added after experiment N2, thread_leak)
			for _, k := range []string{"process.process_count", "process.thread_count"} {
				n, ok := sv.get(k)
				if !ok || !n.Fired {
					continue
				}
				c.Score += 2
				c.Supporting = append(c.Supporting, f(n))
				if name := topName(n); name != "" {
					c.Entities = append(c.Entities, Entity{Kind: "process_name", Key: "comm:" + name, Label: name, Values: map[string]any{"role": "most_numerous", "count": n.Top[0].Value}})
				}
				break
			}
		}
		c.NextSteps = []string{"find what spawns the processes (parent of the most numerous name); a fork loop or a thread-per-request server under load are typical"}
		out = append(out, c)
	}

	// ---- socket leak: CLOSE_WAIT accumulation
	{
		c := Candidate{ID: "socket_leak", Title: "Connection leak (CLOSE_WAIT accumulation)", Category: "network"}
		if cw, ok := sv.get("socket.close_wait"); ok && cw.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(cw), inf("CLOSE_WAIT means the peer closed and the local application never called close(): an application-side leak, not a network problem"))
			ctx := 0.0
			if cw.Trend == "rising" {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("the count kept rising over the fault window: sockets accumulate (leak), they are not a one-off burst"))
			}
			if len(cw.Top) > 0 && cw.Top[0].Value >= 0.8*cw.Value {
				ctx = 1
				c.Supporting = append(c.Supporting, inf(fmt.Sprintf("%s holds %s of %s CLOSE_WAIT sockets: one service is not closing", cw.Top[0].Name, num(cw.Top[0].Value), num(cw.Value))))
			}
			c.Score += ctx
			for _, t := range cw.Top {
				c.Entities = append(c.Entities, Entity{Kind: "socket_group", Key: t.Name, Label: t.Name, Values: map[string]any{"role": "close_wait", "sockets": t.Value}})
			}
		}
		c.NextSteps = []string{"map the local port to its process (ss -tanp state close-wait) and check the code path that handles peer close / errors",
			"fd usage of that process will grow with the leak until EMFILE"}
		out = append(out, c)
	}

	// ---- accept queue overflow
	{
		c := Candidate{ID: "listen_overflow", Title: "Accept queue overflow (server not accepting fast enough)", Category: "network"}
		if o, ok := sv.get("netstat.listen_overflows"); ok && o.Fired {
			if o.Value >= 10 {
				c.Score += 2
			} else {
				c.Score++
			}
			c.Supporting = append(c.Supporting, f(o))
			if lf, ok := sv.get("socket.listen_queue_full"); ok && lf.Fired {
				c.Score += 2
				c.Supporting = append(c.Supporting, f(lf), inf("a listening socket's accept queue was at its backlog limit: the kernel drops new handshakes, clients see connect timeouts/retries"))
				for _, t := range lf.Top {
					c.Entities = append(c.Entities, Entity{Kind: "listener", Key: t.Name, Label: t.Name, Values: map[string]any{"role": "accept_queue_full", "queued": t.Value}})
				}
			} else if o.Value < 10 {
				c.Contradicting = append(c.Contradicting, inf("only a few drops and no listener was at its backlog limit at the trigger: may be a transient spike"))
			}
		}
		c.NextSteps = []string{"check the server's accept loop (blocked workers, too few threads) and its listen backlog vs net.core.somaxconn"}
		out = append(out, c)
	}

	// ---- kernel memory growth (slab)
	{
		c := Candidate{ID: "kernel_memory_growth", Title: "Kernel memory growth (slab cache)", Category: "memory"}
		if s, ok := sv.get("memory.slab_growth_mb"); ok && s.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(s))
			if t, ok := sv.get("slab.top_cache_growth_mb"); ok && t.Fired {
				c.Score += 2
				c.Supporting = append(c.Supporting, Evidence{Kind: "fact", Text: fmt.Sprintf("largest growing slab cache: %s (+%s MB)", t.Detail, num(t.Value)), Ref: refState})
				c.Entities = append(c.Entities, Entity{Kind: "slab_cache", Key: "slab:" + t.Detail, Label: t.Detail, Values: map[string]any{"growth_mb": t.Value}})
				if t.Detail == "dentry" || strings.HasPrefix(t.Detail, "inode") || strings.HasSuffix(t.Detail, "inode_cache") {
					c.Supporting = append(c.Supporting, inf("dentry/inode growth usually comes from a process creating or looking up very many (often non-existent) paths"))
				}
			}
		}
		c.NextSteps = []string{"slabtop / /proc/slabinfo over time; for dentry growth, look for path lookups in a loop (negative dentries)"}
		out = append(out, c)
	}
	// ---- fd exhaustion (EMFILE)
	{
		c := Candidate{ID: "fd_exhaustion", Title: "File descriptor exhaustion (RLIMIT_NOFILE)", Category: "process"}
		if fd, ok := sv.get("process.max_fd_pct"); ok && fd.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(fd), inf("open()/socket()/accept() fail with EMFILE once the lowest free fd reaches RLIMIT_NOFILE"))
			ctx := 0.0
			if fd.Trend == "rising" {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("the process's fd usage kept growing over the fault window: descriptors are leaking, not just a high steady count"))
			}
			if fd.Value >= 100 {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("the limit is reached: new descriptors cannot be allocated now"))
			}
			c.Score += ctx
			if name := topName(fd); name != "" {
				c.Entities = append(c.Entities, Entity{Kind: "process", Key: "fd:" + name, Label: name, Values: map[string]any{"role": "fd_limit", "pct": fd.Top[0].Value}})
			}
		}
		c.NextSteps = []string{"ls -l /proc/<pid>/fd | sort by target: the leaked descriptor type (socket, pipe, file) points to the code path",
			"raising the limit only postpones a leak; check close() on error paths"}
		out = append(out, c)
	}

	// ---- filesystem full (ENOSPC) / inode exhaustion
	{
		c := Candidate{ID: "disk_full", Title: "Filesystem full (space or inodes)", Category: "disk"}
		var best *snapshot.Indicator
		for _, k := range []string{"fs.max_used_pct", "fs.max_inodes_used_pct"} {
			if i, ok := sv.get(k); ok && i.Fired && (best == nil || i.Value > best.Value) {
				i := i
				best = &i
			}
		}
		if best != nil {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(*best), inf("writes fail with ENOSPC when space (or inodes) available to unprivileged users runs out; reserved blocks keep root writing slightly longer"))
			ctx := 0.0
			if best.Trend == "rising" {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("usage climbed during the fault window: something filled the filesystem around the incident"))
			} else {
				c.Contradicting = append(c.Contradicting, inf("usage did not climb during the window: the filesystem was already this full before; it may be a contributing condition rather than the event"))
			}
			if best.Value >= 99.5 {
				ctx = 1
			}
			c.Score += ctx
			if name := topName(*best); name != "" {
				c.Entities = append(c.Entities, Entity{Kind: "filesystem", Key: "fs:" + name, Label: name, Values: map[string]any{"role": "full", "pct": best.Top[0].Value}})
			}
		}
		c.NextSteps = []string{"du -x on the mount to find what grew (logs, core dumps, temp files); check deleted-but-open files (lsof +L1)"}
		out = append(out, c)
	}

	// ---- upstream unreachable: connect() attempts piling up in SYN_SENT
	{
		c := Candidate{ID: "upstream_unreachable", Title: "Upstream unreachable (connections stuck in SYN_SENT)", Category: "network"}
		if ss, ok := sv.get("socket.syn_sent"); ok && ss.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(ss), inf("SYN_SENT sockets are local connect() calls with no answer from the peer"))
			if to, ok := sv.get("netstat.tcp_timeouts_per_s"); ok && to.Fired {
				c.Score += 2
				c.Supporting = append(c.Supporting, f(to), inf("TCP retransmission timeouts rose with them: handshakes are timing out, not just slow"))
			}
			if len(ss.Top) > 0 && ss.Top[0].Value >= 0.8*ss.Value {
				c.Score++
				c.Supporting = append(c.Supporting, inf(fmt.Sprintf("%s accounts for %s of %s: one upstream is not answering", ss.Top[0].Name, num(ss.Top[0].Value), num(ss.Value))))
			}
			for _, t := range ss.Top {
				c.Entities = append(c.Entities, Entity{Kind: "endpoint", Key: t.Name, Label: t.Name, Values: map[string]any{"role": "unanswered_connect", "sockets": t.Value}})
			}
		}
		c.NextSteps = []string{"check the upstream's health and the path to it (security groups, routes, DNS answer pointing at a dead address)",
			"client connect timeouts and retry storms amplify this: check pool and timeout settings"}
		out = append(out, c)
	}

	// ---- memory leak: one process's resident memory keeps growing
	{
		c := Candidate{ID: "memory_leak", Title: "Memory growth in one process (possible leak)", Category: "memory"}
		if g, ok := sv.get("process.max_rss_growth_mb"); ok && g.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(g))
			if u, ok := sv.get("memory.mem_used_pct"); ok && u.Trend == "rising" {
				c.Score += 2
				c.Supporting = append(c.Supporting, Evidence{Kind: "fact", Text: indText(u), Ref: refState}, inf("node memory use rose along with it (meminfo): the growth is real allocation, not accounting"))
			}
			if name := topName(g); name != "" {
				c.Entities = append(c.Entities, Entity{Kind: "process", Key: "rss:" + name, Label: name, Values: map[string]any{"role": "rss_growth", "mb": g.Top[0].Value}})
			}
			c.Contradicting = append(c.Contradicting, inf("growth within a two-minute window cannot tell a leak from a legitimate working-set increase (cache warm-up, a large request); slow leaks over hours are outside what the recorder sees"))
		}
		c.NextSteps = []string{"compare the process's RSS over a longer period (metrics) and take a heap profile if it keeps growing"}
		out = append(out, c)
	}

	// ---- ephemeral port exhaustion: TIME_WAIT piling up toward one destination
	// (catalog #22: Heroku, Cloudflare, Box). connect()/bind() fail with
	// EADDRNOTAVAIL / EADDRINUSE once the local port range is used up for a
	// (source ip, destination ip:port) tuple.
	{
		c := Candidate{ID: "port_exhaustion", Title: "Ephemeral port exhaustion (TIME_WAIT accumulation)", Category: "network"}
		if tw, ok := sv.get("socket.time_wait"); ok && tw.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(tw), inf("each actively closed connection holds its local port for 60 s in TIME_WAIT; short-lived connections at a high rate use up the port range"))
			ctx := 0.0
			if tw.Trend == "rising" {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("the TIME_WAIT count kept growing over the fault window: connections are opened and closed faster than ports are released"))
			}
			if len(tw.Top) > 0 && tw.Top[0].Value >= 14116 {
				ctx = 1
				c.Supporting = append(c.Supporting, inf(fmt.Sprintf("%s alone holds %s TIME_WAIT sockets, at least half of the default local port range (28,232) for that destination", tw.Top[0].Name, num(tw.Top[0].Value))))
			}
			c.Score += ctx
			for _, t := range tw.Top {
				c.Entities = append(c.Entities, Entity{Kind: "endpoint", Key: t.Name, Label: t.Name, Values: map[string]any{"role": "time_wait", "sockets": t.Value}})
			}
		}
		c.NextSteps = []string{"reuse connections (keep-alive, pooling) instead of one connection per request",
			"check net.ipv4.ip_local_port_range and whether tcp_tw_reuse applies (it does not for inbound or non-timestamped connections)"}
		out = append(out, c)
	}

	// ---- storage error: the kernel reports I/O errors and the filesystem
	// went read-only (catalog #18: Heroku filesystem corruption).
	{
		c := Candidate{ID: "storage_error", Title: "Storage I/O errors (filesystem errors, read-only remount)", Category: "disk"}
		k, kok := sv.get("kmsg.kernel_warnings")
		kio := kok && k.Fired && storageErrRe.MatchString(k.Detail)
		if kio {
			c.Score += 2
			c.Supporting = append(c.Supporting, Evidence{Kind: "fact", Text: "kernel log: " + trunc(k.Detail, 300), Ref: "state keyframes kmsg"},
				inf("the block layer or the filesystem reported failed I/O: applications see EIO"))
		for _, t := range k.Top { // device named by the log, joined to its mount (fs component)
				c.Entities = append(c.Entities, Entity{Kind: "filesystem", Key: "fs:" + t.Name, Label: t.Name, Values: map[string]any{"role": "io_errors", "records": t.Value}})
			}
			c.Contradicting = append(c.Contradicting, inf("only the kernel log reports it: on ext4 since Linux 6.5 an error remount does not change the mount flags, so no second source can confirm the read-only state"))
		}
		if ro, ok := sv.get("fs.read_only_count"); ok && ro.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(ro), inf("a filesystem that was writable at baseline is now read-only: the kernel remounted it after errors, so writes fail with EROFS"))
			for _, t := range ro.Top {
				c.Entities = append(c.Entities, Entity{Kind: "filesystem", Key: "fs:" + t.Name, Label: t.Name, Values: map[string]any{"role": "read_only"}})
			}
			if kio {
				c.Score++
			}
		}
		c.NextSteps = []string{"dmesg for the device and sector; check the device's health (SMART, cloud volume status) before remounting",
			"fsck before remounting read-write"}
		out = append(out, c)
	}

	// ---- I/O stall: tasks stuck in uninterruptible sleep while the device
	// completes nothing (catalog #34: hung device, suspended volume, dead NFS).
	// Distinct from saturation: saturation means the device is busy.
	{
		c := Candidate{ID: "io_stall", Title: "I/O stall (tasks blocked on a device that completes nothing)", Category: "disk"}
		if d, ok := sv.get("process.d_state_threads"); ok && d.Fired {
			c.Score += 2
			c.Supporting = append(c.Supporting, f(d), inf("threads in uninterruptible sleep (D state) wait for I/O or a kernel lock and cannot be killed until it completes"))
			if b, ok := sv.get("sched.procs_blocked"); ok && b.Fired {
				c.Score += 2
				c.Supporting = append(c.Supporting, f(b), inf("the scheduler's own count of tasks blocked on I/O (/proc/stat) agrees"))
			}
			ctx := 0.0
			if d.Trend == "rising" {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("the number of blocked threads kept growing: nothing is completing, new requests join the queue"))
			}
			if u, ok := sv.get("disk.busiest_util_pct"); !ok || !u.Fired {
				ctx = 1
				c.Supporting = append(c.Supporting, inf("no disk became busy at the same time: the requests are not being served at all, rather than served slowly"))
			} else {
				// a busy device is completing requests: blocked threads are then
				// queued behind a saturated device, not stuck on a dead one.
				// Scored (-2) after experiment N (fsync_storm), where the text
				// alone left io_stall first; see docs/investigation.md.
				c.Score -= 2
				c.Contradicting = append(c.Contradicting, f(u), inf("a disk was busy: requests are being completed, so this is saturation rather than a stall"))
			}
			c.Score += ctx
			for _, t := range d.Top {
				c.Entities = append(c.Entities, Entity{Kind: "process", Key: "dstate:" + t.Name, Label: t.Name, Values: map[string]any{"role": "blocked", "threads": t.Value}})
			}
		}
		c.NextSteps = []string{"cat /proc/<pid>/stack (or the wchan column) of the blocked threads: the kernel function names the device or lock",
			"for network filesystems, check the server; for block devices, the device or volume status"}
		out = append(out, c)
	}
	return out
}

var storageErrRe = regexp.MustCompile(`(?i)i/o error|blk_update_request|buffer i/o error|ext4-fs error|xfs.*(error|shutdown)|remounting filesystem read-only|journal (aborted|has aborted)`)

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
