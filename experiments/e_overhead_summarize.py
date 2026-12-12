#!/usr/bin/env python3
"""Summarize experiment E (overhead & side-effect audit). Prints a report and writes summary.json."""
import csv, glob, json, os, statistics as st, sys

out = sys.argv[1]
S = {}

# ---- Part 1
rows = list(csv.DictReader(open(f"{out}/part1.csv")))
p1 = {}
for wl in ("switch", "fio", "http"):
    d = {}
    for cond in ("none", "normal"):
        r = [x for x in rows if x["workload"] == wl and x["cond"] == cond]
        def col(k):
            v = [float(x[k]) for x in r if x[k] not in ("", "nan")]
            return {"median": round(st.median(v), 1), "min": round(min(v), 1), "max": round(max(v), 1)} if v else None
        d[cond] = {"rate": col("rate"), "p50_us": col("p50_us"), "p99_us": col("p99_us"), "agent_cpu_cores": col("agent_cpu_cores")}
    n, m = d["none"], d["normal"]
    ch = lambda k: round((m[k]["median"] / n[k]["median"] - 1) * 100, 2) if n.get(k) and m.get(k) and n[k]["median"] else None
    # overlap of [min,max] ranges: if they overlap the difference is not separable from noise at this rep count
    ov = lambda k: (n.get(k) and m.get(k)) and not (m[k]["max"] < n[k]["min"] or m[k]["min"] > n[k]["max"])
    d["change_pct"] = {"rate": ch("rate"), "p50": ch("p50_us"), "p99": ch("p99_us")}
    d["ranges_overlap"] = {"rate": ov("rate"), "p99": ov("p99_us")}
    p1[wl] = d
S["part1_hook_worst_case"] = p1

# ---- Part 2
S["part2_bpf_runtime"] = [json.loads(l) for l in open(f"{out}/part2.jsonl")] if os.path.exists(f"{out}/part2.jsonl") else []

# ---- Part 3
runs = []
for wf in sorted(glob.glob(f"{out}/part3_run*.agent.csv")):
    base = wf[: -len(".agent.csv")]
    ag = list(csv.DictReader(open(wf)))
    wlrows = {int(r["unix"]): r for r in csv.DictReader(open(base + ".workload.csv"))}
    # per-second deltas, labelled by recorder state
    phases = {}
    prev = None
    for r in ag:
        if prev:
            dt = max(1, int(r["unix"]) - int(prev["unix"]))
            rec = {
                "agent_cpu": (int(r["agent_cpu_ticks"]) - int(prev["agent_cpu_ticks"])) / 100 / dt,
                "agent_write_mb": (int(r["agent_write_bytes"]) - int(prev["agent_write_bytes"])) / 2**20,
                "sys_write_mb": (int(r["sys_sectors_written"]) - int(prev["sys_sectors_written"])) * 512 / 2**20,
                "rss_mb": int(r["agent_rss_kb"]) / 1024,
                "disk_queue": float(r["disk_queue"] or 0),
            }
            w = wlrows.get(int(r["unix"]))
            if w and int(w["count"]) > 0:
                rec["throughput"] = int(w["count"])
                rec["p99_us"] = int(w["p99_us"])
            phases.setdefault(r["state"], []).append(rec)
        prev = r
    summ = {}
    for ph, recs in phases.items():
        agg = lambda k, f=st.median: round(f([x[k] for x in recs if k in x]), 3) if any(k in x for x in recs) else None
        summ[ph] = {"seconds": len(recs), "agent_cpu_median": agg("agent_cpu"), "agent_cpu_max": agg("agent_cpu", max),
                    "agent_write_mb_total": round(sum(x["agent_write_mb"] for x in recs), 2),
                    "sys_write_mb_per_s_median": agg("sys_write_mb"), "rss_mb_max": agg("rss_mb", max),
                    "disk_queue_max": agg("disk_queue", max),
                    "throughput_median": agg("throughput"), "p99_us_median": agg("p99_us"), "p99_us_max": agg("p99_us", max)}
    # persist window: the 3 seconds after CAPTURING ends (PERSISTING is often < 1 s,
    # so per-second sampling may label its writes as COOLDOWN)
    seq = [r["state"] for r in ag]
    pw = None
    if "CAPTURING" in seq:
        last_cap = max(i for i, x in enumerate(seq) if x == "CAPTURING")
        win = ag[last_cap: last_cap + 4]
        if len(win) >= 2:
            w0, w1 = win[0], win[-1]
            secs = int(w1["unix"]) - int(w0["unix"])
            tps = [int(wlrows[int(x["unix"])]["p99_us"]) for x in win[1:] if int(x["unix"]) in wlrows and int(wlrows[int(x["unix"])]["count"]) > 0]
            pw = {"seconds": secs,
                  "agent_cpu_s": round((int(w1["agent_cpu_ticks"]) - int(w0["agent_cpu_ticks"])) / 100, 2),
                  "agent_write_mb": round((int(w1["agent_write_bytes"]) - int(w0["agent_write_bytes"])) / 2**20, 2),
                  "sys_write_mb": round((int(w1["sys_sectors_written"]) - int(w0["sys_sectors_written"])) * 512 / 2**20, 2),
                  "disk_queue_max": max(float(x["disk_queue"] or 0) for x in win),
                  "workload_p99_us_max": max(tps) if tps else None}
    inc = json.load(open(base + ".incidents.json")) if os.path.exists(base + ".incidents.json") else []
    if isinstance(inc, dict):
        inc = inc.get("incidents", [])
    auto = [i for i in inc if (i.get("trigger_type") or i.get("trigger", {}).get("type")) != "manual"]
    # the status poller itself (1 HTTP request/s to the agent) also appears in the data; noted, not hidden
    tl = open(base + ".triggers.log").read().splitlines() if os.path.exists(base + ".triggers.log") else []
    selfev = [json.loads(l) for l in open(base + ".self_events.jsonl")] if os.path.exists(base + ".self_events.jsonl") else []
    runs.append({"run": os.path.basename(base), "phases": summ, "incidents": len(inc), "auto_triggered_incidents": len(auto),
                 "auto_incident_types": [i.get("trigger_type") for i in auto],
                 "trigger_log_lines": len(tl), "rejected_triggers": sum(1 for l in tl if "accepted=false" in l),
                 "persist_window": pw, "bundle_bytes": int(open(base + ".bundle_bytes").read().strip() or 0) if os.path.exists(base + ".bundle_bytes") else None,
                 "rewind_own_events_in_bundle": selfev})
S["part3_capture_lifecycle"] = runs
json.dump(S, open(f"{out}/summary.json", "w"), indent=2)

# ---- report
print("== Part 1: per-hook worst case (median [min-max], none -> normal)")
for wl, d in p1.items():
    n, m = d["none"], d["normal"]
    print(f"{wl:7s} rate {n['rate']['median']} [{n['rate']['min']}-{n['rate']['max']}] -> {m['rate']['median']} [{m['rate']['min']}-{m['rate']['max']}]"
          f"  ({d['change_pct']['rate']}%, overlap={d['ranges_overlap']['rate']})"
          + (f"  p99 {n['p99_us']['median']} -> {m['p99_us']['median']} us ({d['change_pct']['p99']}%)" if n.get("p99_us") else "")
          + f"  agent_cpu {m['agent_cpu_cores']['median']}")
print("== Part 2: in-kernel eBPF run time (kernel bpf_stats)")
for r in S["part2_bpf_runtime"]:
    print(f"{r['workload']:7s} {r['calls_per_s']:>9} calls/s  mean {r['mean_ns_per_call']} ns/call  = {r['total_cores']} cores ({r['total_share_of_node_pct']}% of node)")
    for k, v in sorted(r["programs"].items(), key=lambda kv: -kv[1]["cores"])[:5]:
        print(f"          {k:24s} {v['calls_per_s']:>9}/s {v['ns_per_call']:>7} ns  {v['cores']} cores")
print("== Part 3: capture lifecycle")
for r in runs:
    print(f"{r['run']}: incidents={r['incidents']} auto(self?)={r['auto_triggered_incidents']} {r['auto_incident_types']} rejected={r['rejected_triggers']} bundle={r['bundle_bytes']}")
    for ph in ("NORMAL", "CAPTURING", "PERSISTING", "COOLDOWN"):
        p = r["phases"].get(ph)
        if p:
            print(f"   {ph:10s} {p['seconds']:>3}s cpu med/max {p['agent_cpu_median']}/{p['agent_cpu_max']}  agent_write {p['agent_write_mb_total']} MB"
                  f"  sys_write med {p['sys_write_mb_per_s_median']} MB/s  dq_max {p['disk_queue_max']}  rss_max {p['rss_mb_max']}"
                  f"  thr {p['throughput_median']}  p99 med/max {p['p99_us_median']}/{p['p99_us_max']}")
    if r.get("persist_window"):
        print(f"   persist window (3s after capture): {r['persist_window']}")
    for e in r["rewind_own_events_in_bundle"]:
        if e["rewind_own_events"]:
            print(f"   own events in {e['phase']}: {e['rewind_own_events']} of {sum(e['events'].values())}")
