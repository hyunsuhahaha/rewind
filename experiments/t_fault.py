#!/usr/bin/env python3
"""Experiment T: kernel history ring vs user-space history when the agent is impaired.

Question: when the agent cannot run (stopped) or barely runs (CPU-starved) at the
time of an incident, which history store keeps more of the events just before
the trigger?

Conditions (store x record):
  user-sampled    --history user, plain object (default deployment)
  kernel-sampled  --history kernel --history-record sampled, 32 MiB/bank
  user-full       --history user, plain object, policy "record every sched/block event"
                  (threshold 0, 1 in 1; the governor stays active, as in production)
  kernel-full     --history kernel --history-record full, 32 MiB/bank

Faults (load: stress-ng --switch <ncpu> for the whole run):
  none      trigger after the baseline
  stallN    SIGSTOP the agent for N s, SIGCONT, trigger at once
  throttleN SIGSTOP/SIGCONT duty cycle (RUN_MS running per 100 ms) for N s,
            trigger while still throttled, keep throttling until the capture ends

Per run (CLOCK_MONOTONIC, the clock of event timestamps): T0 fault start, T1
trigger sent, F freeze (manifest pre window end). From pre-events.jsonl.gz:
events in [T0, T0+1s] (onset), in [F-1s, F] (last second), in [T0, F],
F - newest pre event, F - oldest pre event, 100 ms bins. Reference rate
measured by the agent before the fault: emitted_per_s for sampled conditions,
seen_per_s (every measured event) for full conditions.

Needs root (privileged container with --pid=host), stress-ng.
Run from the repo root: python3 experiments/t_fault.py [reps]
"""
import gzip, json, os, signal, subprocess, sys, tempfile, threading, time, urllib.request

REPS = int(sys.argv[1]) if len(sys.argv) > 1 else 3
OUT = os.environ.get("OUT", "results/t_fault")
RUN_MS = float(os.environ.get("RUN_MS", "10"))
BASE_S = 6
NCPU = os.cpu_count()
API = "http://127.0.0.1:9090"
BIN = "/tmp/rewind-t"
POLICY_FULL = "/tmp/rewind-t-full-policy.json"

CONDITIONS = {
    "user-sampled": ["--history", "user", "--kernel-ring=off"],
    "kernel-sampled": ["--history", "kernel", "--history-record", "sampled", "--kernel-ring-mb", "32"],
    "user-full": ["--history", "user", "--kernel-ring=off", "--policy", POLICY_FULL],
    "kernel-full": ["--history", "kernel", "--history-record", "full", "--kernel-ring-mb", "32"],
}
FAULTS = ["none", "stall5", "stall30", "throttle10"]
if len(sys.argv) > 2:
    CONDITIONS = {k: CONDITIONS[k] for k in sys.argv[2].split(",")}
if len(sys.argv) > 3:
    FAULTS = sys.argv[3].split(",")


def mono():
    return time.clock_gettime_ns(time.CLOCK_MONOTONIC)


def api(path, body=None, timeout=10):
    req = urllib.request.Request(API + path, method="POST" if body is not None else "GET")
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, data, timeout=timeout) as r:
        return json.load(r)


def full_policy():
    p = json.loads(subprocess.run([BIN, "agent", "--print-policy"], capture_output=True, text=True, check=True).stdout)
    p["normal"].update(sched_threshold_us=0, sched_sample_1_in_n=1, block_threshold_us=0, block_sample_1_in_n=1)
    json.dump(p, open(POLICY_FULL, "w"), indent=1)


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


class Throttle(threading.Thread):
    def __init__(self, pid):
        super().__init__(daemon=True)
        self.pid, self.stop = pid, threading.Event()

    def run(self):
        while not self.stop.is_set():
            os.kill(self.pid, signal.SIGSTOP)
            time.sleep((100 - RUN_MS) / 1000)
            os.kill(self.pid, signal.SIGCONT)
            time.sleep(RUN_MS / 1000)
        os.kill(self.pid, signal.SIGCONT)


def wait_persisted(timeout):
    t0 = time.time()
    while time.time() - t0 < timeout:
        try:
            inc = api("/api/status", timeout=5)["status"].get("incidents") or []
        except Exception:
            inc = []
        done = [x for x in inc if x.get("state") == "persisted"]
        if done:
            return done[-1]
        time.sleep(0.5)
    raise RuntimeError("incident not persisted")


def analyse(d, t0, t1):
    man = json.load(open(os.path.join(d, "manifest.json")))
    pre = man["observation"]["pre"]
    F = pre["to_mono_ns"]
    lo = t0 - 5_000_000_000
    nb = max(1, (F - lo) // 100_000_000 + 1)
    bins = [0] * nb
    n_on = n_last = n_fault = 0
    newest = oldest = None
    with gzip.open(os.path.join(d, "pre-events.jsonl.gz"), "rt") as f:
        for line in f:
            ts = json.loads(line)["ts_mono_ns"]
            newest = ts if newest is None or ts > newest else newest
            oldest = ts if oldest is None or ts < oldest else oldest
            if lo <= ts <= F:
                bins[(ts - lo) // 100_000_000] += 1
            if t0 <= ts <= F:
                n_fault += 1
                if ts <= t0 + 1_000_000_000:
                    n_on += 1
            if F - 1_000_000_000 <= ts <= F:
                n_last += 1
    cs = json.load(open(os.path.join(d, "capture-stats.json")))
    return {"freeze_mono": F, "trigger_to_freeze_s": (F - t1) / 1e9, "fault_to_freeze_s": (F - t0) / 1e9,
            "pre_events": pre["events"], "pre_seconds": pre["seconds"],
            "n_onset_1s": n_on, "n_last_1s": n_last, "n_fault_window": n_fault,
            "newest_gap_s": None if newest is None else (F - newest) / 1e9,
            "oldest_s": None if oldest is None else (F - oldest) / 1e9,
            "bins_100ms_from_t0_minus_5s": bins,
            "kernel_lost": man["loss"].get("kernel_ringbuf_lost"),
            "userspace_queue_dropped": man["loss"].get("userspace_queue_dropped"),
            "end_reason": cs.get("end_reason"), "kernel_ring": cs.get("kernel_ring")}


def run(cond, fault, rep, log):
    kind = fault.rstrip("0123456789")
    secs = float(fault[len(kind):] or 0)
    rec = {"exp": "T", "condition": cond, "fault": fault, "fault_kind": kind, "fault_s": secs, "rep": rep, "ncpu": NCPU,
           "run_ms": RUN_MS if kind == "throttle" else None}
    bdir = tempfile.mkdtemp()
    p = start_agent(CONDITIONS[cond], bdir, log)
    load = subprocess.Popen(["stress-ng", "--switch", str(NCPU), "-t", "120s"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    th = None
    try:
        time.sleep(BASE_S)
        st = api("/api/status")["status"]
        h = st.get("history_store") or {}
        rec["before"] = {"seen_per_s": h.get("seen_per_s"), "emitted_per_s": h.get("emitted_per_s"),
                         "governor_level": st.get("governor_level"), "store": h.get("store"),
                         "recording_full": h.get("recording_full"),
                         "kernel": {k: (h.get("kernel") or {}).get(k) for k in ("min_retained_s", "max_retained_s", "slots_per_cpu")}}
        full = cond.endswith("full")
        rec["ref_rate"] = h.get("seen_per_s") if full else h.get("emitted_per_s")
        t0 = mono()
        if kind == "stall":
            os.kill(p.pid, signal.SIGSTOP)
            time.sleep(secs)
            os.kill(p.pid, signal.SIGCONT)
        elif kind == "throttle":
            th = Throttle(p.pid)
            th.start()
            time.sleep(secs)
        else:
            t0 = mono() - 1  # no fault: the window starts at the trigger
        t1 = mono()
        api("/api/trigger", {"note": f"t {cond} {fault} {rep}"}, timeout=60)
        rec["trigger_call_s"] = (mono() - t1) / 1e9
        if th:  # throttled through the capture window (5 s), not through persisting
            time.sleep(6)
            th.stop.set()
            th.join(5)
            th = None
        inc = wait_persisted(180)
        rec["t0_mono"], rec["t1_mono"] = t0, t1
        rec.update(analyse(inc["dir"], t0, t1))
        st = api("/api/status")["status"]
        rec["after_governor_level"] = st.get("governor_level")
        rec["adaptations"] = (st.get("recent_adaptations") or [])[-5:]
        v = subprocess.run([BIN, "verify", inc["dir"]], capture_output=True, text=True)
        vr = json.loads(v.stdout) if v.stdout.strip().startswith("{") else {"ok": False}
        rec["verify_ok"] = vr.get("ok")
        rec["verify_failed"] = [c for c in vr.get("checks", []) if not c.get("ok")]
    except Exception as e:  # keep the run, mark it
        rec["error"] = repr(e)
    finally:
        if th:
            th.stop.set()
            th.join(5)
        try:
            os.kill(p.pid, signal.SIGCONT)
        except OSError:
            pass
        load.kill()
        load.wait()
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
    full_policy()
    dirty = subprocess.run(["git", "status", "--porcelain", "--untracked-files=no"], capture_output=True, text=True).stdout.strip()
    meta = {"kernel": os.uname().release, "cpus": NCPU, "load": f"stress-ng --switch {NCPU}",
            "run_ms_per_100ms": RUN_MS, "reps": REPS, "ringbuf": "default 8 MiB", "kernel_ring": "32 MiB/bank",
            "conditions": CONDITIONS, "faults": FAULTS,
            "commit": subprocess.run(["git", "rev-parse", "--short", "HEAD"], capture_output=True, text=True).stdout.strip() + ("+dirty" if dirty else ""),
            "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
    json.dump(meta, open(os.path.join(OUT, "meta.json"), "w"), indent=1)
    log = open(os.path.join(OUT, "agent.log"), "a")
    out = open(os.path.join(OUT, "runs.jsonl"), "a")
    conds = list(CONDITIONS)
    for rep in range(REPS):
        for fault in FAULTS:
            for cond in (conds if rep % 2 == 0 else conds[::-1]):
                r = run(cond, fault, rep, log)
                out.write(json.dumps(r) + "\n")
                out.flush()
                print(json.dumps({k: r.get(k) for k in ("condition", "fault", "rep", "ref_rate", "n_onset_1s", "n_last_1s",
                                                       "newest_gap_s", "trigger_to_freeze_s", "kernel_lost", "verify_ok", "error")}), flush=True)


if __name__ == "__main__":
    main()
