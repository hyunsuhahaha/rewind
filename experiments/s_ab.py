#!/usr/bin/env python3
"""Experiment S3-S5 (raw labels M3, M4-padded, M5-object): A/B, user-sampled vs kernel-sampled (and the plain object),
alternating, load only (no trigger). Per-program BPF time by program id.
Run like s_kring.py: python3 experiments/s_ab.py [pairs]"""
import json, os, re, runpy, subprocess, sys, tempfile, time
m = runpy.run_path(os.path.join(os.path.dirname(__file__), "s_kring.py"), run_name="lib")
PAIRS = int(sys.argv[1]) if len(sys.argv) > 1 else 4
OUT = os.environ.get("OUT", "results/s_kring")
COND = {"user-sampled": ["--history", "user", "--kernel-ring=on"], "user-plain-object": ["--history", "user", "--kernel-ring=off"],
        "kernel-sampled": ["--history", "kernel", "--history-record", "sampled", "--kernel-ring-mb", "32"],
        "kernel-full": ["--history", "kernel", "--history-record", "full", "--kernel-ring-mb", "32"]}
if len(sys.argv) > 2:  # which conditions, comma separated
    COND = {k: COND[k] for k in sys.argv[2].split(",")}


def progs(pid):
    out = {}
    d = f"/proc/{pid}/fdinfo"
    for fd in os.listdir(d):
        try:
            t = open(os.path.join(d, fd)).read()
        except OSError:
            continue
        pid_m = re.search(r"prog_id:\s+(\d+)", t)
        if not pid_m or "prog_type:" not in t:
            continue
        ns, cnt = re.search(r"run_time_ns:\s+(\d+)", t), re.search(r"run_cnt:\s+(\d+)", t)
        out[pid_m.group(1)] = (int(ns.group(1)), int(cnt.group(1)))
    return out


def main():
    subprocess.run(["go", "build", "-o", m["BIN"], "./cmd/rewind"], check=True)
    open("/proc/sys/kernel/bpf_stats_enabled", "w").write("1")
    log = open("/dev/null", "w")
    f = open(os.path.join(OUT, "ab.jsonl"), "a")
    for i in range(PAIRS):
        for c in (list(COND) if i % 2 == 0 else list(COND)[::-1]):
            p = m["start_agent"](COND[c], tempfile.mkdtemp(), log)
            try:
                time.sleep(3)
                c0, p0 = m["cpu_s"](p.pid), progs(p.pid)
                t0 = time.time()
                s = m["stress"](15)
                out, _ = s.communicate()
                dt = time.time() - t0
                c1, p1 = m["cpu_s"](p.pid), progs(p.pid)
                per = {k: {"ns": p1[k][0] - p0[k][0], "runs": p1[k][1] - p0[k][1]} for k in p1 if k in p0}
                tot_ns, tot_runs = sum(v["ns"] for v in per.values()), sum(v["runs"] for v in per.values())
                r = {"exp": os.environ.get("EXP", "S3"), "condition": c, "pair": i, "bogo_ops_s": m["bogo"](out), "agent_cpu_cores": (c1 - c0) / dt,
                     "bpf_cpu_cores": tot_ns / 1e9 / dt, "bpf_ns_per_run": tot_ns / max(1, tot_runs), "progs": per}
                print(json.dumps({k: r[k] for k in ("condition", "pair", "bogo_ops_s", "bpf_cpu_cores", "bpf_ns_per_run")}), flush=True)
                f.write(json.dumps(r) + "\n"); f.flush()
            finally:
                p.terminate(); p.wait(10)


main()
