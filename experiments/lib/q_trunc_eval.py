#!/usr/bin/env python3
"""Score one Q4 run: truncated spans and how much of the true wait they keep.

usage: q_trunc_eval.py RUN_DIR EXPORT_S REP FSYNCS -> one JSON line
Truth: the demo's per-request run-queue wait (schedstat). Spans: the
bundle's traces.json; only spans with ring sums ("waits") are scored.
"""
import gzip
import json
import os
import statistics
import sys

d, exp_s, rep, sleeps = sys.argv[1], float(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4])
res = {"fsyncs": sleeps, "export_s": exp_s, "rep": rep}
try:
    res["ring"] = json.load(open(os.path.join(d, "traces_status_mid.json"))).get("wait_rings")
except (OSError, ValueError):
    pass
tp = os.path.join(d, "traces.json.gz")
if not os.path.exists(tp):
    res["error"] = "no bundle"
    print(json.dumps(res))
    sys.exit(0)
truth = {t["span_id"]: t for t in map(json.loads, gzip.open(os.path.join(d, "truth.jsonl.gz"), "rt"))}
spans = [s for s in json.load(gzip.open(tp, "rt"))["spans"] if s["span_id"] in truth]
w = [s for s in spans if s.get("waits")]
res["spans"], res["with_waits"] = len(spans), len(w)
# spans without sums: started before the process's first batch arrived (not yet traced)
res["no_waits_share"] = round(1 - len(w) / len(spans), 4) if spans else None
tr = [s for s in w if s["waits"].get("truncated")]
ok = [s for s in w if not s["waits"].get("truncated")]
res["truncated"] = len(tr)
res["truncated_share"] = round(len(tr) / len(w), 4) if w else None


def cov(ss):
    t = sum(max(truth[s["span_id"]]["run_delay_ns"], 0) for s in ss)
    j = sum(s["kernel"]["cpu_wait_ns"] for s in ss)
    return round(j / t, 3) if t else None


def io_wait(t):
    return max(t.get("fsync_ns", 0) - max(t.get("fsync_run_delay_ns", 0), 0), 0)


def iocov(ss):
    ss = [s for s in ss if truth[s["span_id"]]["kind"] == "fsync"]
    t = sum(io_wait(truth[s["span_id"]]) for s in ss)
    j = sum(max(s["kernel"]["block_io_ns"], s["kernel"].get("io_sleep_ns", 0)) for s in ss)
    return round(j / t, 3) if t else None


def named(ss):
    """share of spans with a real wait >= 5% of their length that got a cause"""
    sel = [s for s in ss if max(truth[s["span_id"]]["run_delay_ns"], 0) + max(truth[s["span_id"]].get("fsync_ns", 0), 0) >= 0.05 * (s["end_unix_ns"] - s["start_unix_ns"])]
    return round(sum(s["kernel"]["dominant"] != "none" for s in sel) / len(sel), 3) if sel else None


res["cpu_coverage_all"], res["cpu_coverage_ok"], res["cpu_coverage_truncated"] = cov(w), cov(ok), cov(tr)
res["io_coverage_all"], res["io_coverage_ok"], res["io_coverage_truncated"] = iocov(w), iocov(ok), iocov(tr)
res["named_ok"], res["named_truncated"] = named(ok), named(tr)
res["truncated_fsync_share"] = round(sum(truth[s["span_id"]]["kind"] == "fsync" for s in tr) / len(tr), 3) if tr else None
# how much of a truncated span's duration lay before the ring's reach
if tr:
    res["truncated_dur_ms_median"] = round(statistics.median((s["end_unix_ns"] - s["start_unix_ns"]) / 1e6 for s in tr), 1)
rw = [s["waits"]["runq_waits"] for s in w]
if rw:
    res["runq_waits_per_span_median"] = statistics.median(rw)
print(json.dumps(res))
