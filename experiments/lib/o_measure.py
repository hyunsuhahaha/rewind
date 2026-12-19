#!/usr/bin/env python3
"""Summarise one experiment O run into one JSON line (stdout).

usage: o_measure.py RUN_DIR SCENARIO MODE REP
RUN_DIR holds: times.env (t_fault, t_trig, t_end), probe.csv, agent io/stat
snapshots (io.fault0, io.fault1, io.done, stat.*), status.json, verify.json.
"""
import json
import os
import statistics
import sys

d, scen, mode, rep = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
CLK = os.sysconf("SC_CLK_TCK")


def env(path):
    out = {}
    for line in open(path):
        k, _, v = line.strip().partition("=")
        if k:
            out[k] = float(v)
    return out


def proc_io(name):
    p = os.path.join(d, name)
    if not os.path.exists(p):
        return None
    out = {}
    for line in open(p):
        k, _, v = line.partition(":")
        if v.strip():
            out[k.strip()] = int(v)
    return out


def proc_cpu(name):
    p = os.path.join(d, name)
    if not os.path.exists(p):
        return None
    f = open(p).read().rsplit(")", 1)[1].split()
    return (int(f[11]) + int(f[12])) / CLK  # utime + stime (fields 14, 15)


def pct(v, p):
    if not v:
        return None
    s = sorted(v)
    return s[min(len(s) - 1, int(p * (len(s) - 1) + 0.5))]


t = env(os.path.join(d, "times.env"))
res = {"scenario": scen, "mode": mode, "rep": rep,
       "fault_s": round(t["t_end"] - t["t_fault"], 1), "trigger_after_fault_s": round(t["t_trig"] - t["t_fault"], 1)}

# observer cost inside the fault window [fault start, fault end]
io0, io1, io2 = proc_io("io.fault0"), proc_io("io.fault1"), proc_io("io.done")
c0, c1, c2 = proc_cpu("stat.fault0"), proc_cpu("stat.fault1"), proc_cpu("stat.done")
if io0 and io1:
    res["agent_disk_write_mb_in_fault"] = round((io1["write_bytes"] - io0["write_bytes"]) / 2**20, 2)
    res["agent_write_syscalls_in_fault"] = io1["syscw"] - io0["syscw"]
if io0 and io2:
    res["agent_disk_write_mb_total"] = round((io2["write_bytes"] - io0["write_bytes"]) / 2**20, 2)
if c0 is not None and c1 is not None:
    res["agent_cpu_s_in_fault"] = round(c1 - c0, 2)
if c0 is not None and c2 is not None:
    res["agent_cpu_s_total"] = round(c2 - c0, 2)

# application probe: after the capture ended (persistence happens here) until the fault ends
lo, hi = t["t_trig"] + t.get("capture_s", 10), t["t_end"]
lat = []
for line in open(os.path.join(d, "probe.csv")):
    try:
        ts, ms = line.strip().split(",")
        ts, ms = float(ts), float(ms)
    except ValueError:
        continue
    if lo <= ts <= hi:
        lat.append(ms)
res["probe_window_s"] = round(hi - lo, 1)
res["probe_n"] = len(lat)
if lat:
    res["probe_p50_ms"] = round(statistics.median(lat), 2)
    res["probe_p99_ms"] = round(pct(lat, 0.99), 2)
    res["probe_max_ms"] = round(max(lat), 2)

# what the agent decided and produced
sp = os.path.join(d, "status.json")
if os.path.exists(sp):
    try:
        st = json.load(open(sp))["status"]
        inc = (st.get("incidents") or [{}])[-1]
        for k in ("state", "seal_mode", "seal_reason", "seal_held_seconds", "persist_seconds", "bundle_bytes", "capture_seconds"):
            if k in inc:
                res[k] = inc[k]
    except (ValueError, KeyError):
        res["status_error"] = "unreadable status.json"
vp = os.path.join(d, "verify.json")
if os.path.exists(vp):
    try:
        v = json.load(open(vp))
        res["bundle_verified"] = bool(v.get("ok"))
    except ValueError:
        res["bundle_verified"] = False
print(json.dumps(res))
