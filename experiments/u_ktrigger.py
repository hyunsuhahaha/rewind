#!/usr/bin/env python3
"""Experiment U: in-kernel trigger vs the agent's trigger when the incident
also stops the agent.

Question: when an incident (CPU overload) starts and the agent cannot run at
the same time, does the in-kernel trigger keep the onset of the incident,
which experiment T showed the agent-triggered kernel ring loses?

Load: stress-ng --switch <ncpu> for the whole run. Fault at T0: stress-ng
--cpu 4*ncpu (run-queue waits rise) and SIGSTOP of the agent for STALL s,
then SIGCONT. Agent-triggered conditions get a manual trigger right after
SIGCONT (the earliest the agent could trigger); in-kernel conditions wait for
the agent to take the kernel's freeze over.

Conditions:
  user-sampled      default deployment, manual trigger
  kernel-full       kernel ring full, manual trigger (experiment T)
  kernel-full-kt    kernel ring full, in-kernel trigger
  kernel-sampled-kt kernel ring sampled, in-kernel trigger
In-kernel trigger: KT_COUNT run-queue waits >= KT_US within 100 ms
(calibrated: no fire in 30 s of the switch load alone, see the report).

Per run: T0, trigger time (manifest), freeze F, events kept in [T0-1s, T0]
and [T0, T0+1s], F - T0, verify. Raw: results/u_ktrigger/runs.jsonl
Run from the repo root (root, privileged container, --pid=host):
python3 experiments/u_ktrigger.py [reps] [stalls]
"""
import json, os, runpy, signal, subprocess, sys, tempfile, time, gzip

_argv, sys.argv = sys.argv, sys.argv[:1]  # t_fault.py reads its own arguments at import
t = runpy.run_path(os.path.join(os.path.dirname(__file__), "t_fault.py"), run_name="lib")
sys.argv = _argv
REPS = int(sys.argv[1]) if len(sys.argv) > 1 else 3
STALLS = [int(x) for x in (sys.argv[2] if len(sys.argv) > 2 else "5,30").split(",")]
OUT = os.environ.get("OUT", "results/u_ktrigger")
KT_US = int(os.environ.get("KT_US", "20000"))
KT_COUNT = int(os.environ.get("KT_COUNT", "20"))
NCPU = os.cpu_count()
BIN = "/tmp/rewind-t"  # the binary t_fault.py's helpers start
KT = ["--kernel-trigger-sched-us", str(KT_US), "--kernel-trigger-count", str(KT_COUNT), "--kernel-trigger-window", "100ms"]
COND = {
    "user-sampled": (["--history", "user", "--kernel-ring=off"], False),
    "kernel-full": (["--history", "kernel", "--history-record", "full", "--kernel-ring-mb", "32"], False),
    "kernel-full-kt": (["--history", "kernel", "--history-record", "full", "--kernel-ring-mb", "32"] + KT, True),
    "kernel-sampled-kt": (["--history", "kernel", "--history-record", "sampled", "--kernel-ring-mb", "32"] + KT, True),
}
if len(sys.argv) > 3:
    COND = {k: COND[k] for k in sys.argv[3].split(",")}


def counts(d, t0):
    out = {"pre_before_1s": 0, "pre_onset_1s": 0, "post_onset_1s": 0}
    for name, key in (("pre-events.jsonl.gz", "pre"), ("post-events.jsonl.gz", "post")):
        p = os.path.join(d, name)
        if not os.path.exists(p):
            continue
        with gzip.open(p, "rt") as f:
            for line in f:
                ts = json.loads(line)["ts_mono_ns"]
                if key == "pre" and t0 - 1_000_000_000 <= ts < t0:
                    out["pre_before_1s"] += 1
                if t0 <= ts < t0 + 1_000_000_000:
                    out[key + "_onset_1s"] += 1
    return out


def run(cond, stall, rep, log):
    flags, kt = COND[cond]
    rec = {"exp": "U", "condition": cond, "stall_s": stall, "rep": rep, "kernel_trigger": kt, "kt_us": KT_US, "kt_count": KT_COUNT}
    bdir = tempfile.mkdtemp()
    p = t["start_agent"](flags, bdir, log)
    load = subprocess.Popen(["stress-ng", "--switch", str(NCPU), "-t", "180s"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    hog = None
    try:
        time.sleep(6)
        st = t["api"]("/api/status")["status"]
        rec["incidents_before_fault"] = len(st.get("incidents") or [])  # in-kernel false fires under the switch load
        t0 = t["mono"]()
        hog = subprocess.Popen(["stress-ng", "--cpu", str(4 * NCPU), "-t", f"{stall + 5}s"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        os.kill(p.pid, signal.SIGSTOP)
        time.sleep(stall)
        os.kill(p.pid, signal.SIGCONT)
        t1 = t["mono"]()
        if not kt:
            t["api"]("/api/trigger", {"note": f"u {cond} {stall} {rep}"}, timeout=60)
        inc = t["wait_persisted"](180)
        rec["t0_mono"], rec["resume_mono"] = t0, t1
        man = json.load(open(os.path.join(inc["dir"], "manifest.json")))
        trg = man.get("trigger") or {}
        rec["trigger"] = {k: trg.get(k) for k in ("type", "signal", "observed", "threshold", "ts_mono_ns", "note")}
        rec["trigger_after_t0_s"] = (trg["ts_mono_ns"] - t0) / 1e9
        rec.update(t["analyse"](inc["dir"], t0, t1))
        rec["freeze_after_t0_s"] = (rec["freeze_mono"] - t0) / 1e9
        rec.update(counts(inc["dir"], t0))
        st = t["api"]("/api/status")["status"]
        rec["incidents_total"] = len(st.get("incidents") or [])
        v = subprocess.run([BIN, "verify", inc["dir"]], capture_output=True, text=True)
        vr = json.loads(v.stdout) if v.stdout.strip().startswith("{") else {"ok": False}
        rec["verify_ok"] = vr.get("ok")
        rec["verify_failed"] = [c for c in vr.get("checks", []) if not c.get("ok")]
    except Exception as e:
        rec["error"] = repr(e)
    finally:
        try:
            os.kill(p.pid, signal.SIGCONT)
        except OSError:
            pass
        for x in (hog, load):
            if x:
                x.kill()
                x.wait()
        p.terminate()
        try:
            p.wait(15)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait()
        subprocess.run(["rm", "-rf", bdir])
    return rec


def main():
    os.makedirs(OUT, exist_ok=True)
    subprocess.run(["go", "build", "-o", BIN, "./cmd/rewind"], check=True)
    dirty = subprocess.run(["git", "status", "--porcelain", "--untracked-files=no"], capture_output=True, text=True).stdout.strip()
    json.dump({"kernel": os.uname().release, "cpus": NCPU, "load": f"stress-ng --switch {NCPU}; fault: stress-ng --cpu {4 * NCPU} + SIGSTOP agent",
               "stalls": STALLS, "reps": REPS, "kt": {"sched_us": KT_US, "count": KT_COUNT, "window_ms": 100}, "conditions": {k: v[0] for k, v in COND.items()},
               "commit": subprocess.run(["git", "rev-parse", "--short", "HEAD"], capture_output=True, text=True).stdout.strip() + ("+dirty" if dirty else ""),
               "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}, open(os.path.join(OUT, "meta.json"), "w"), indent=1)
    log = open(os.path.join(OUT, "agent.log"), "a")
    out = open(os.path.join(OUT, "runs.jsonl"), "a")
    conds = list(COND)
    for rep in range(REPS):
        for stall in STALLS:
            for c in (conds if rep % 2 == 0 else conds[::-1]):
                r = run(c, stall, rep, log)
                out.write(json.dumps(r) + "\n")
                out.flush()
                print(json.dumps({k: r.get(k) for k in ("condition", "stall_s", "rep", "trigger_after_t0_s", "freeze_after_t0_s", "pre_before_1s",
                                                       "pre_onset_1s", "post_onset_1s", "pre_seconds", "incidents_before_fault", "verify_ok", "error")}), flush=True)


if __name__ == "__main__":
    main()
