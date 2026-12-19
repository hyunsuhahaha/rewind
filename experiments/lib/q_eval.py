#!/usr/bin/env python3
"""Score one experiment Q run: REWIND's joined kernel waits vs the demo's ground truth.

usage: q_eval.py RUN_DIR FAULT TID REP [FEATS]  -> one JSON line on stdout

Ground truth per request (tracedemo, independent of REWIND's events):
  run_delay_ns  the worker thread's run-queue wait during the request (/proc/thread-self/schedstat)
  fsync_ns      time inside fsync (an upper bound on the request's block I/O wait)
Spans are taken from the bundle's traces.json, i.e. only those inside the incident window.
"""
import json
import os
import statistics
import sys

d, fault, tid, rep = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
feats = sys.argv[5] if len(sys.argv) > 5 else "base"
MIN = 0.05  # same as tracejoin.MinExplained


def env(p):
    out = {}
    for line in open(p):
        k, _, v = line.strip().partition("=")
        if k:
            out[k] = float(v)
    return out


def io_wait(t):
    """time off the CPU inside fsync (I/O, journal, locks), not run-queue wait"""
    return max(t.get("fsync_ns", 0) - max(t.get("fsync_run_delay_ns", 0), 0), 0)


def truth_dominant(t):
    """the larger of the request's two kernel waits; label of a slow request"""
    cpu, blk = max(t["run_delay_ns"], 0), io_wait(t)
    return "cpu_wait" if cpu >= blk else "block_io"


res = {"fault": fault, "tid": tid, "precision": "thread" if tid else "process", "rep": rep, "feats": feats}
tm = env(os.path.join(d, "times.env"))
tp = os.path.join(d, "traces.json")
try:
    res["demo"] = json.loads(open(os.path.join(d, "demo.out")).read().strip().splitlines()[-1])
except (OSError, ValueError, IndexError):
    pass
if not os.path.exists(tp):
    res["triggered"] = False
    print(json.dumps(res))
    sys.exit(0)
res["triggered"] = True
try:
    st = json.load(open(os.path.join(d, "status.json")))["status"]
    inc = (st.get("incidents") or [])[0]  # automatic triggers are off: the first incident is the trace trigger
    res["incident_state"] = inc.get("state")
    res["seal_mode"] = inc.get("seal_mode")
    from datetime import datetime
    tw = datetime.fromisoformat(inc["trigger_wall"].replace("Z", "+00:00")).timestamp()
    res["trigger_after_fault_s"] = round(tw - tm["t_fault"], 2)
except (OSError, ValueError, IndexError, KeyError):
    pass
try:
    res["verify_ok"] = json.load(open(os.path.join(d, "verify.json"))).get("ok")
except (OSError, ValueError):
    res["verify_ok"] = None

tr = json.load(open(tp))
truth = {}
for line in open(os.path.join(d, "truth.jsonl")):
    t = json.loads(line)
    truth[t["span_id"]] = t
t_fault, t_end = tm["t_fault"] * 1e9, tm["t_end"] * 1e9

spans = [s for s in tr["spans"] if s["span_id"] in truth]
res["spans_in_bundle"] = len(tr["spans"])
res["spans_matched"] = len(spans)
res["precisions"] = sorted({s["kernel"]["precision"] for s in spans})
phase = {"baseline": [], "fault": []}
for s in spans:
    if s["end_unix_ns"] < t_fault:
        phase["baseline"].append(s)
    elif s["start_unix_ns"] >= t_fault + 1e9 and s["end_unix_ns"] <= t_end:
        phase["fault"].append(s)
res["n_baseline"], res["n_fault"] = len(phase["baseline"]), len(phase["fault"])


def dur(s):
    return s["end_unix_ns"] - s["start_unix_ns"]


def p95(v):
    v = sorted(v)
    return v[min(len(v) - 1, int(0.95 * (len(v) - 1) + 0.5))] if v else None


# what REWIND attributed vs what really happened, in the fault phase
f = phase["fault"]
tc = sum(max(truth[s["span_id"]]["run_delay_ns"], 0) for s in f)
jc = sum(s["kernel"]["cpu_wait_ns"] for s in f)
over = sum(max(0, s["kernel"]["cpu_wait_ns"] - max(truth[s["span_id"]]["run_delay_ns"], 0)) for s in f)
res["fault_true_cpu_wait_ms"] = round(tc / 1e6, 1)
res["fault_joined_cpu_wait_ms"] = round(jc / 1e6, 1)
res["cpu_coverage"] = round(min(jc, tc) / tc, 3) if tc else None  # share of the real wait found (capped)
res["cpu_excess_share"] = round(over / jc, 3) if jc else None  # share of the attributed wait that the span did not have
fs = [s for s in f if truth[s["span_id"]]["kind"] == "fsync"]
tb = sum(io_wait(truth[s["span_id"]]) for s in fs)
jb = sum(max(s["kernel"]["block_io_ns"], s["kernel"].get("io_sleep_ns", 0)) for s in fs)  # I/O wait, as tracejoin.IOWaitNs
res["fault_true_io_wait_ms"] = round(tb / 1e6, 1)
res["fault_joined_block_ms"] = round(jb / 1e6, 1)
res["block_coverage"] = round(jb / tb, 3) if tb else None
jio = lambda s: max(s["kernel"]["block_io_ns"], s["kernel"].get("io_sleep_ns", 0))
ob = sum(max(0, jio(s) - io_wait(truth[s["span_id"]])) for s in fs)
res["io_excess_share"] = round(ob / jb, 3) if jb else None  # share of the attributed I/O wait the request did not have

# Slow requests: longer than SLOW x the baseline median of their kind. For
# each, REWIND's dominant cause vs the truth label (the larger real wait).
SLOW = 3
med = {k: statistics.median([dur(s) for s in phase["baseline"] if truth[s["span_id"]]["kind"] == k] or [0]) for k in ("compute", "fsync")}
for name, sel in phase.items():
    slow = [s for s in sel if med[truth[s["span_id"]]["kind"]] and dur(s) > SLOW * med[truth[s["span_id"]]["kind"]]]
    res[f"{name}_slow"] = len(slow)
    if name == "baseline":  # no fault: how often REWIND blames a wait at all
        res["baseline_attributed"] = round(sum(s["kernel"]["dominant"] != "none" for s in sel) / len(sel), 4) if sel else None
    if not slow:
        continue
    lab = {}
    for s in slow:
        key = f'{truth_dominant(truth[s["span_id"]])}->{s["kernel"]["dominant"]}'
        lab[key] = lab.get(key, 0) + 1
    res[f"{name}_confusion"] = lab
    ok = sum(1 for s in slow if s["kernel"]["dominant"] == truth_dominant(truth[s["span_id"]]))
    res[f"{name}_agree"] = round(ok / len(slow), 3)
    res[f"{name}_named"] = round(sum(s["kernel"]["dominant"] != "none" for s in slow) / len(slow), 3)
    named = [s for s in slow if s["kernel"]["dominant"] != "none"]
    if named:  # precision of a named cause
        res[f"{name}_named_correct"] = round(sum(s["kernel"]["dominant"] == truth_dominant(truth[s["span_id"]]) for s in named) / len(named), 3)
if f:
    res["fault_explained_median"] = round(statistics.median(s["kernel"]["explained"] for s in f), 3)
print(json.dumps(res))
