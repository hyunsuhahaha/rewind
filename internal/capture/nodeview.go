package capture

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"rewind/internal/snapshot"
)

// NodeView is the live picture of the node for the console's main screen:
// every network namespace that has a process is one workload (on Kubernetes,
// one pod), with what the last two keyframes say about it. It is computed
// from data the agent already holds; nothing extra is collected.
type NodeView struct {
	TsMonoNs uint64            `json:"ts_mono_ns"`
	Node     NodeViewNode      `json:"node"`
	Recorder NodeViewRecorder  `json:"recorder"`
	Agent    NodeViewAgent     `json:"agent"`
	Groups   []NodeViewGroup   `json:"groups"`
	Links    []NodeViewLink    `json:"links"`
	Firing   []NodeViewFiring  `json:"firing"`
	Note     string            `json:"note,omitempty"`
}

type NodeViewNode struct {
	Hostname   string  `json:"hostname"`
	Kernel     string  `json:"kernel"`
	CPUs       int     `json:"cpus"`
	CPUBusy    float64 `json:"cpu_busy_cores"`
	MemTotal   uint64  `json:"mem_total_bytes"`
	MemUsed    uint64  `json:"mem_used_bytes"`
	Processes  int     `json:"processes"`
	Sockets    int     `json:"sockets"`
	Namespaces int     `json:"netns"`
}

type NodeViewRecorder struct {
	State      string  `json:"state"`
	Mode       string  `json:"mode"`
	Governor   int     `json:"governor_level"`
	HistoryS   float64 `json:"history_seconds"`
	IncidentID string  `json:"incident_id,omitempty"`
	Keyframes  uint64  `json:"keyframes"`
}

type NodeViewAgent struct {
	PID        uint32             `json:"pid"`
	CPUCores   float64            `json:"cpu_cores"`
	RSSBytes   uint64             `json:"rss_bytes"`
	KeyframeUs float64            `json:"keyframe_wall_us"`
	NetNS      *snapshot.NetNSCost `json:"netns_walk,omitempty"`
	Hooks      int                `json:"hooks"`
}

// NodeViewGroup: one network namespace (pod) or, for the agent's/host's
// netns, the host itself.
type NodeViewGroup struct {
	ID        string         `json:"id"`   // netns inode, "host"
	Kind      string         `json:"kind"` // host | pod
	Name      string         `json:"name"`
	Namespace string         `json:"namespace,omitempty"` // Kubernetes namespace when known
	Owner     string         `json:"owner"`               // main process name
	Processes int            `json:"processes"`
	Threads   int            `json:"threads"`
	DThreads  int            `json:"d_threads"`
	CPUCores  float64        `json:"cpu_cores"`
	RSSBytes  uint64         `json:"rss_bytes"`
	MemMax    uint64         `json:"mem_limit_bytes,omitempty"`
	FDPct     float64        `json:"fd_max_pct"` // highest fd-table use vs RLIMIT_NOFILE of a process in it
	Sockets   map[string]int `json:"sockets"`    // by TCP state
	ListenFull int           `json:"listen_full"`
	Retrans   uint32         `json:"retrans_total"`
	Top       []NodeViewProc `json:"top"`
	Signals   []NodeViewSignal `json:"signals"`
	Health    string         `json:"health"` // ok | warning | critical
}

type NodeViewProc struct {
	PID      uint32  `json:"pid"`
	Comm     string  `json:"comm"`
	CPUCores float64 `json:"cpu_cores"`
	RSSBytes uint64  `json:"rss_bytes"`
	Threads  uint32  `json:"threads"`
}

// NodeViewSignal: a live condition read off the keyframe. Not a diagnosis:
// the investigation engine decides causes, on a bundle.
type NodeViewSignal struct {
	Key      string `json:"key"`
	Text     string `json:"text"`
	Severity string `json:"severity"` // warning | critical
}

type NodeViewLink struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Port  uint16 `json:"port"`
	Count int    `json:"count"`
}

type NodeViewFiring struct {
	Rule   string `json:"rule"`
	Signal string `json:"signal"`
	Above  int    `json:"consecutive_above"`
}

// podLogDirs maps a pod UID to namespace/name from the kubelet's
// /var/log/pods/<namespace>_<name>_<uid> directory names (only names are
// read, no log content). Absent off Kubernetes or without the mount.
var (
	podDirMu   sync.Mutex
	podDirAt   time.Time
	podDirs    map[string][2]string
	podUIDRe   = regexp.MustCompile(`pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})`)
)

func podNames() map[string][2]string {
	podDirMu.Lock()
	defer podDirMu.Unlock()
	if time.Since(podDirAt) < 30*time.Second && podDirs != nil {
		return podDirs
	}
	podDirAt = time.Now()
	podDirs = map[string][2]string{}
	ents, err := os.ReadDir("/var/log/pods")
	if err != nil {
		return podDirs
	}
	for _, e := range ents {
		p := strings.Split(e.Name(), "_")
		if len(p) == 3 {
			podDirs[p[2]] = [2]string{p[0], p[1]}
		}
	}
	return podDirs
}

func (r *Recorder) noteViewKeyframe(k *snapshot.Keyframe) {
	r.viewMu.Lock()
	r.viewPrev, r.viewCur = r.viewCur, k
	r.viewMu.Unlock()
}

// NodeView builds the main-screen picture from the last two keyframes.
func (r *Recorder) NodeView() NodeView {
	st := r.Status()
	v := NodeView{Node: NodeViewNode{Hostname: st.Node.Hostname, Kernel: st.Node.KernelRelease, CPUs: st.Node.NumCPU},
		Recorder: NodeViewRecorder{State: string(st.State), Mode: st.Mode, Governor: st.GovernorLevel, HistoryS: st.OldestAgeSec, IncidentID: st.IncidentID},
		Agent:    NodeViewAgent{PID: uint32(os.Getpid()), Hooks: len(st.AttachedHooks)},
		Groups:   []NodeViewGroup{}, Links: []NodeViewLink{}, Firing: []NodeViewFiring{}}
	if st.Keyframes != nil {
		v.Recorder.Keyframes = st.Keyframes.Taken
		v.Agent.NetNS = st.Keyframes.NetNS
		if c, ok := st.Keyframes.Last.(keyframeCost); ok {
			v.Agent.KeyframeUs = c.WallUs
		}
	}
	for _, t := range st.TriggerRules {
		if t.ConsecutiveAbove > 0 {
			v.Firing = append(v.Firing, NodeViewFiring{Rule: t.Name, Signal: t.Signal, Above: t.ConsecutiveAbove})
		}
	}
	r.viewMu.Lock()
	prev, cur := r.viewPrev, r.viewCur
	r.viewMu.Unlock()
	if cur == nil {
		v.Note = "no keyframe yet (state keyframes disabled or starting)"
		return v
	}
	v.TsMonoNs = cur.Ts()
	dt := 0.0
	prevCPU := map[snapshot.ProcID]uint64{}
	if prev != nil {
		dt = float64(int64(cur.Ts())-int64(prev.Ts())) / 1e9
		for i := range prev.Processes {
			prevCPU[prev.Processes[i].ID()] = prev.Processes[i].CPUNs
		}
	}
	cores := func(p *snapshot.Process) float64 {
		if dt <= 0 {
			return 0
		}
		if c, ok := prevCPU[p.ID()]; ok && p.CPUNs >= c {
			return float64(p.CPUNs-c) / 1e9 / dt
		}
		return 0
	}

	// cgroups: path by id (pod UID), memory limit
	type cg struct {
		path string
		max  uint64
	}
	cgs := map[uint64]cg{}
	if raw, ok := cur.Components["cgroup"]; ok {
		var cs []snapshot.CgroupStat
		if json.Unmarshal(raw, &cs) == nil {
			for _, c := range cs {
				cgs[c.ID] = cg{c.Path, c.MemMax}
			}
		}
	}
	if raw, ok := cur.Components["memory"]; ok {
		var m snapshot.MemState
		if json.Unmarshal(raw, &m) == nil {
			v.Node.MemTotal = m.Meminfo["MemTotal"]
			if a := m.Meminfo["MemAvailable"]; v.Node.MemTotal > a {
				v.Node.MemUsed = v.Node.MemTotal - a
			}
		}
	}

	hostNS := uint32(0)
	for i := range cur.Processes {
		if cur.Processes[i].HostPID == 1 {
			hostNS = cur.Processes[i].NetNS
		}
	}
	self := snapshot.SelfNetNS()
	key := func(ns uint32) string {
		if ns == 0 || ns == self || ns == hostNS {
			return "host"
		}
		return fmt.Sprint(ns)
	}
	groups := map[string]*NodeViewGroup{}
	get := func(id string) *NodeViewGroup {
		g, ok := groups[id]
		if !ok {
			g = &NodeViewGroup{ID: id, Kind: "pod", Sockets: map[string]int{}, Top: []NodeViewProc{}, Signals: []NodeViewSignal{}}
			if id == "host" {
				g.Kind, g.Name = "host", "host"
			}
			groups[id] = g
		}
		return g
	}
	pods := podNames()
	procsBy := map[string][]NodeViewProc{}
	lowest := map[string]snapshot.Process{}
	for i := range cur.Processes {
		p := &cur.Processes[i]
		c := cores(p)
		v.Node.CPUBusy += c
		if p.PID == v.Agent.PID || p.HostPID == v.Agent.PID {
			v.Agent.CPUCores, v.Agent.RSSBytes = c, p.RSSBytes
		}
		id := key(p.NetNS)
		g := get(id)
		g.Processes++
		g.Threads += int(p.Threads)
		g.DThreads += int(p.DThreads)
		g.CPUCores += c
		g.RSSBytes += p.RSSBytes
		if p.NoFile > 0 && p.FDNext > 0 {
			if pct := float64(p.FDNext) / float64(p.NoFile) * 100; pct > g.FDPct {
				g.FDPct = pct
			}
		}
		if g.Kind == "pod" {
			if c, ok := cgs[p.CgroupID]; ok {
				if m := podUIDRe.FindStringSubmatch(c.path); m != nil {
					uid := strings.ReplaceAll(m[1], "_", "-")
					if n, ok := pods[uid]; ok {
						g.Namespace, g.Name = n[0], n[1]
					} else if g.Name == "" {
						g.Name = "pod-" + uid[:8]
					}
				}
				if c.max > g.MemMax {
					g.MemMax = c.max
				}
			}
			if p.Comm != "pause" {
				if l, ok := lowest[id]; !ok || p.HostPID < l.HostPID {
					lowest[id] = *p
				}
			}
		}
		procsBy[id] = append(procsBy[id], NodeViewProc{PID: p.PID, Comm: p.Comm, CPUCores: round2(c), RSSBytes: p.RSSBytes, Threads: p.Threads})
	}
	v.Node.Processes = len(cur.Processes)
	v.Node.Sockets = len(cur.Sockets)
	for id, ps := range procsBy {
		sort.Slice(ps, func(i, j int) bool {
			if ps[i].CPUCores != ps[j].CPUCores {
				return ps[i].CPUCores > ps[j].CPUCores
			}
			return ps[i].RSSBytes > ps[j].RSSBytes
		})
		if len(ps) > 5 {
			ps = ps[:5]
		}
		groups[id].Top = ps
	}
	for id, l := range lowest {
		g := groups[id]
		g.Owner = l.Comm
		if g.Name == "" {
			g.Name = l.Comm
		}
	}

	// sockets: per-state counts, and links between namespaces: an outbound
	// connection whose destination is an address one namespace listens on
	listenAt := map[netip.AddrPort]string{}
	addrOf := map[netip.Addr]string{}
	for i := range cur.Sockets {
		s := &cur.Sockets[i]
		id := key(s.NetNS)
		if s.State == 10 && !s.Src.IsUnspecified() && !s.Src.IsLoopback() {
			listenAt[netip.AddrPortFrom(s.Src, s.SPort)] = id
		}
		if !s.Src.IsUnspecified() && !s.Src.IsLoopback() {
			addrOf[s.Src] = id
		}
	}
	links := map[[3]string]*NodeViewLink{}
	for i := range cur.Sockets {
		s := &cur.Sockets[i]
		id := key(s.NetNS)
		g := get(id)
		g.Sockets[snapshot.StateName(s.State)]++
		g.Retrans += s.Retrans
		if s.State == 10 && s.SendQ > 0 && s.RecvQ >= s.SendQ {
			g.ListenFull++
		}
		if s.State == 1 || s.State == 2 || s.State == 6 {
			to, ok := listenAt[netip.AddrPortFrom(s.Dst, s.DPort)]
			if !ok {
				to, ok = addrOf[s.Dst]
			}
			if ok && to != id && !s.Dst.IsLoopback() {
				k := [3]string{id, to, fmt.Sprint(s.DPort)}
				if links[k] == nil {
					links[k] = &NodeViewLink{From: id, To: to, Port: s.DPort}
				}
				links[k].Count++
			}
		}
	}
	for _, l := range links {
		v.Links = append(v.Links, *l)
	}
	sort.Slice(v.Links, func(i, j int) bool { return v.Links[i].Count > v.Links[j].Count })

	for _, g := range groups {
		g.CPUCores = round2(g.CPUCores)
		g.FDPct = round2(g.FDPct)
		g.signals()
		v.Groups = append(v.Groups, *g)
	}
	v.Node.CPUBusy = round2(v.Node.CPUBusy)
	v.Node.Namespaces = len(groups)
	sort.Slice(v.Groups, func(i, j int) bool {
		if (v.Groups[i].Kind == "host") != (v.Groups[j].Kind == "host") {
			return v.Groups[i].Kind == "host"
		}
		return v.Groups[i].Name < v.Groups[j].Name
	})
	return v
}

// signals: conditions worth a glance, with thresholds of the same order as
// the state rules (internal/trigger) so the picture and the triggers agree.
func (g *NodeViewGroup) signals() {
	add := func(key, sev, text string) { g.Signals = append(g.Signals, NodeViewSignal{key, text, sev}) }
	if g.ListenFull > 0 {
		add("listen_full", "critical", fmt.Sprintf("%d listener(s) with a full accept queue", g.ListenFull))
	}
	if n := g.Sockets["CLOSE_WAIT"]; n >= 50 {
		sev := "warning"
		if n >= 200 {
			sev = "critical"
		}
		add("close_wait", sev, fmt.Sprintf("%d CLOSE_WAIT sockets", n))
	}
	if n := g.Sockets["TIME_WAIT"]; n >= 5000 {
		sev := "warning"
		if n >= 10000 {
			sev = "critical"
		}
		add("time_wait", sev, fmt.Sprintf("%d TIME_WAIT sockets", n))
	}
	if n := g.Sockets["SYN_SENT"]; n >= 20 {
		add("syn_sent", "warning", fmt.Sprintf("%d connections stuck in SYN_SENT", n))
	}
	if g.FDPct >= 80 {
		sev := "warning"
		if g.FDPct >= 95 {
			sev = "critical"
		}
		add("fd", sev, fmt.Sprintf("fd table at %.0f%% of RLIMIT_NOFILE", g.FDPct))
	}
	if g.DThreads >= 8 {
		add("d_state", "warning", fmt.Sprintf("%d threads in uninterruptible sleep", g.DThreads))
	}
	if g.MemMax > 0 && float64(g.RSSBytes) >= 0.9*float64(g.MemMax) {
		add("memory", "critical", fmt.Sprintf("RSS at %.0f%% of the memory limit", float64(g.RSSBytes)/float64(g.MemMax)*100))
	}
	g.Health = "ok"
	for _, s := range g.Signals {
		if s.Severity == "critical" {
			g.Health = "critical"
			break
		}
		g.Health = "warning"
	}
}

func round2(x float64) float64 { return float64(int64(x*100+0.5)) / 100 }
