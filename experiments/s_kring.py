#!/usr/bin/env python3
"""Experiment S (raw labels M1, M2): kernel history ring (docs/kernel-ring.md).

M1 overhead: user-sampled vs kernel-sampled vs kernel-full vs no agent, under a
context-switch load (stress-ng --switch). Per run: workload throughput (bogo
ops/s), agent CPU (/proc/<pid>/stat), BPF program time (prog fdinfo
run_time_ns with kernel.bpf_stats_enabled=1), events seen/kept by the kernel.
Each agent run ends with a manual trigger; the bundle's capture-stats give the
freeze cost and the kernel ring's swap counters.

M2 retention: kernel-full at several ring sizes under the same load; the
agent's measured per-CPU history (status) after the load has run long enough
to wrap.

Needs root (privileged container with --pid=host), kernel >= 5.12, stress-ng.
Run from the repo root: python3 experiments/s_kring.py [reps]
"""
import json, os, re, subprocess, sys, tempfile, time, urllib.request

REPS = int(sys.argv[1]) if len(sys.argv) > 1 else 3
OUT = os.environ.get("OUT", "results/s_kring")
LOAD_S = int(os.environ.get("LOAD_S", "20"))
WORKERS = os.cpu_count()
API = "http://127.0.0.1:9090"
BIN = "/tmp/rewind-s"
HZ = os.sysconf("SC_CLK_TCK")

CONDITIONS = {
    "none": None,
    "user-sampled": ["--history", "user", "--kernel-ring=on"],
    "kernel-sampled": ["--history", "kernel", "--history-record", "sampled", "--kernel-ring-mb", "32"],
    "kernel-full": ["--history", "kernel", "--history-record", "full", "--kernel-ring-mb", "32"],
}
SIZES_MB = [8, 32, 128]


def api(path, body=None, method=None):
    req = urllib.request.Request(API + path, method=method or ("POST" if body is not None else "GET"))
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, data, timeout=10) as r:
        return json.load(r)


def cpu_s(pid):
    f = open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()
    return (int(f[11]) + int(f[12])) / HZ


def bpf_time(pid):
    """sum of run_time_ns / run_cnt over the agent's BPF program fds"""
    ns = cnt = 0
    d = f"/proc/{pid}/fdinfo"
    for fd in os.listdir(d):
        try:
            t = open(os.path.join(d, fd)).read()
        except OSError:
            continue
        if "prog_type:" not in t:
            continue
        m1, m2 = re.search(r"run_time_ns:\s+(\d+)", t), re.search(r"run_cnt:\s+(\d+)", t)
        if m1 and m2:
            ns += int(m1.group(1))
            cnt += int(m2.group(1))
    return ns, cnt


def stats_counts():
    st = api("/api/status")["status"]
    s = st.get("last_sample") or {}
    seen = sum(v.get("seen_total", 0) for v in (s.get("kernel_sources") or {}).values())
    em = sum(v.get("emitted_total", 0) for v in (s.get("kernel_sources") or {}).values())
    return seen, em, st


def start_agent(flags, bdir, log):
    p = subprocess.Popen([BIN, "agent", "--bundle-dir", bdir, "--listen", "127.0.0.1:9090", "--no-auto-trigger",
                          "--keyframes=false", "--seal=false", "--capture", "5s", "--cooldown", "1s"] + flags,
                         stdout=log, stderr=subprocess.STDOUT)
    for _ in range(100):
        try:
            api("/readyz")
            return p
        except Exception:
            time.sleep(0.1)
    p.kill()
    raise RuntimeError("agent did not become ready")


def stress(seconds):
    return subprocess.Popen(["stress-ng", "--switch", str(WORKERS), "-t", f"{seconds}s", "--metrics-brief"],
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)


def bogo(out):
    for l in out.splitlines():
        f = l.split()
        if "switch" in f:
            i = f.index("switch")
            try:
                return float(f[i + 5])  # bogo ops/s (real time)
            except (IndexError, ValueError):
                pass
    return None


def wait_persisted(n, timeout=60):
    t0 = time.time()
    while time.time() - t0 < timeout:
        inc = api("/api/status")["status"].get("incidents") or []
        if len([x for x in inc if x.get("state") == "persisted"]) >= n:
            return inc
        time.sleep(0.5)
    raise RuntimeError("incident not persisted")


def m1_run(cond, rep, log):
    rec = {"exp": "M1", "condition": cond, "rep": rep, "load_s": LOAD_S, "workers": WORKERS}
    flags = CONDITIONS[cond]
    if flags is None:
        s = stress(LOAD_S)
        out, _ = s.communicate()
        rec["bogo_ops_s"] = bogo(out)
        return rec
    bdir = tempfile.mkdtemp()
    p = start_agent(flags, bdir, log)
    try:
        time.sleep(3)
        c0, (b0, n0), (s0, e0, _) = cpu_s(p.pid), bpf_time(p.pid), stats_counts()
        t0 = time.time()
        s = stress(LOAD_S)
        out, _ = s.communicate()
        dt = time.time() - t0
        time.sleep(1.2)  # one more sample covering the end of the load
        c1, (b1, n1), (s1, e1, st) = cpu_s(p.pid), bpf_time(p.pid), stats_counts()
        rec.update(bogo_ops_s=bogo(out), wall_s=dt, agent_cpu_cores=(c1 - c0) / dt,
                   bpf_ns=b1 - b0, bpf_runs=n1 - n0, bpf_ns_per_run=(b1 - b0) / max(1, n1 - n0),
                   bpf_cpu_cores=(b1 - b0) / 1e9 / dt, seen=s1 - s0, kept=e1 - e0,
                   received=st.get("userspace_events_received"), rss=None)
        h = st.get("history_store") or {}
        rec["history"] = {k: h.get(k) for k in ("store", "record", "kernel_mb", "recording_full")}
        rec["kernel_ring"] = h.get("kernel")
        # freeze under load
        s = stress(8)
        time.sleep(2)
        api("/api/trigger", {"note": f"m1 {cond} {rep}"})
        s.communicate()
        inc = wait_persisted(1)
        d = inc[-1]["dir"]
        cs = json.load(open(os.path.join(d, "capture-stats.json")))
        man = json.load(open(os.path.join(d, "manifest.json")))
        summ = next((x for x in api("/api/incidents") if x["id"] == inc[-1]["id"]), {})
        rec["incident"] = {"pre_seconds": summ.get("pre_seconds"), "post_seconds": summ.get("post_seconds"),
                           "events": summ.get("events"), "end_reason": cs["end_reason"],
                           "kernel_ring": cs.get("kernel_ring"), "loss": man["loss"]}
        v = subprocess.run([BIN, "verify", d], capture_output=True, text=True)
        vr = json.loads(v.stdout) if v.stdout.strip().startswith("{") else {"ok": False, "checks": [{"name": "run", "ok": False, "detail": v.stderr[-500:]}]}
        rec["verify_ok"] = vr["ok"]
        rec["verify_failed"] = [c for c in vr.get("checks", []) if not c.get("ok")]
    finally:
        p.terminate()
        p.wait(10)
    return rec


def m2_run(mb, rep, log):
    rec = {"exp": "M2", "kernel_mb": mb, "rep": rep, "load_s": LOAD_S, "workers": WORKERS}
    bdir = tempfile.mkdtemp()
    p = start_agent(["--history", "kernel", "--history-record", "full", "--kernel-ring-mb", str(mb),
                     "--kernel-ring-max-mb", "1024"], bdir, log)
    try:
        time.sleep(2)
        s = stress(LOAD_S)
        samples = []
        while s.poll() is None:
            time.sleep(2)
            st = api("/api/status")["status"]
            h = st["history_store"]
            samples.append({"t": time.time(), "seen_per_s": h["seen_per_s"], **{k: h["kernel"][k] for k in (
                "min_retained_s", "max_retained_s", "wrapped_cpus", "records", "capacity", "kernel_bytes", "slots_per_cpu")}})
        rec["bogo_ops_s"] = bogo(s.stdout.read())
        rec["samples"] = samples
        rec["last"] = samples[-1] if samples else None
        rec["map_memlock"] = api("/api/status")["status"].get("bpf_map_memlock_bytes")
    finally:
        p.terminate()
        p.wait(10)
    return rec


def main():
    os.makedirs(OUT, exist_ok=True)
    subprocess.run(["go", "build", "-o", BIN, "./cmd/rewind"], check=True)
    open("/proc/sys/kernel/bpf_stats_enabled", "w").write("1")
    meta = {"kernel": os.uname().release, "cpus": WORKERS, "load": f"stress-ng --switch {WORKERS} -t {LOAD_S}s",
            "commit": subprocess.run(["git", "rev-parse", "--short", "HEAD"], capture_output=True, text=True).stdout.strip() + "+dirty",
            "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
    json.dump(meta, open(os.path.join(OUT, "meta.json"), "w"), indent=1)
    log = open(os.path.join(OUT, "agent.log"), "w")
    with open(os.path.join(OUT, "runs.jsonl"), "a") as f:
        for rep in range(REPS):
            order = list(CONDITIONS)
            order = order[rep % len(order):] + order[:rep % len(order)]  # rotate the order per repetition
            for cond in order:
                r = m1_run(cond, rep, log)
                print(json.dumps({k: r.get(k) for k in ("condition", "rep", "bogo_ops_s", "agent_cpu_cores", "bpf_cpu_cores", "seen", "kept")}), flush=True)
                f.write(json.dumps(r) + "\n")
                f.flush()
            for mb in SIZES_MB:
                r = m2_run(mb, rep, log)
                print(json.dumps({"mb": mb, "rep": rep, "last": r["last"]}), flush=True)
                f.write(json.dumps(r) + "\n")
                f.flush()


if __name__ == "__main__":
    main()
