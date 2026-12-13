#!/usr/bin/env bash
# Experiment M: with the shipped defaults, is each fault (a) detected by the
# automatic trigger and (b) named by the investigation engine?
#
# Unlike L (every component on every keyframe, manual trigger, indicators
# only), M runs the agent exactly as shipped: default controls, automatic
# trigger on. Per scenario: 30 s baseline (any bundle here is a false
# trigger), inject at t0, wait DETECT_S for an automatic trigger; if none,
# trigger manually at t0+DETECT_S (= "not detected", but the bundle is still
# analysed: an operator pressing the button must get an answer). Then
# `rewind analyze` scores the bundle: rank and verdict of the expected cause.
#
# The engine rules were frozen before this run (docs/investigation.md).
# Safety: same confinement as L (experiments/lib/scenarios.sh).
set -u
cd "$(dirname "$0")/.."
OUT=${OUT:-results/m_detect_identify}; mkdir -p "$OUT"
[ -z "${KEEP:-}" ] && { : > "$OUT/results.jsonl"; : > "$OUT/run.log"; }
BASE_S=${BASE_S:-30}; DETECT_S=${DETECT_S:-12}; REPS=${REPS:-2}
CG=/sys/fs/cgroup/rewind-m; SCR=/var/tmp/rewind-m; BDIR=/var/lib/rewind-m; PORT=9498
NS=rwl; NCPU=$(nproc)
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
mono() { python3 -c 'import time;print(time.clock_gettime_ns(time.CLOCK_MONOTONIC))'; }
AGENT=""; FAULT_PIDS=""; CUR=""
kill_faults() {
  local pids=$FAULT_PIDS
  for p in $FAULT_PIDS; do pkill -TERM -P "$p" 2>/dev/null; kill -TERM "$p" 2>/dev/null; done
  sleep 1
  for p in $FAULT_PIDS; do pkill -KILL -P "$p" 2>/dev/null; kill -KILL "$p" 2>/dev/null; done
  FAULT_PIDS=""
  for f in $(find "$CG" -name cgroup.procs 2>/dev/null); do for p in $(cat "$f"); do kill -KILL "$p" 2>/dev/null; done; done
  for p in $pids; do wait "$p" 2>/dev/null; done
}
hook() { declare -F "$1_$2" >/dev/null && "$1_$2"; return 0; }
cleanup() {
  [ -n "$CUR" ] && hook stop "$CUR"
  kill_faults
  [ -n "$CUR" ] && hook undo "$CUR"
  [ -n "$AGENT" ] && { kill -TERM "$AGENT" 2>/dev/null; wait "$AGENT" 2>/dev/null; }
  ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null
  if [ -d "$CG" ]; then find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir "$CG" 2>/dev/null; fi
  rm -rf "$SCR" "$BDIR"
}
trap cleanup EXIT
mkdir -p "$SCR" "$CG"
# one controller per write: a combined write is rejected as a whole
# (EINVAL) on a freshly booted WSL kernel, which silently left scenarios
# without pids.max / io.max after a VM restart
for c in cpu memory pids io; do echo "+$c" > "$CG/cgroup.subtree_control" 2>/dev/null; done
for c in cpu memory pids io; do
  grep -qw "$c" "$CG/cgroup.subtree_control" || { echo "cgroup controller $c not enabled under $CG: aborting" >&2; exit 1; }
done
. experiments/lib/scenarios.sh

bundles() { ls -d "$BDIR"/incident-* 2>/dev/null | grep -v '\.partial'; }
wait_persisted() { # dir
  for _ in $(seq 120); do [ -f "$1/manifest.json" ] && return 0; sleep 0.5; done; return 1
}
run() { # scenario rep
  local s=$1 rep=$2
  CUR=$s
  log "== $s rep $rep"
  rm -rf "$BDIR"
  # AGENT_ARGS: extra agent flags for comparison runs (e.g. --keyframe-host-netns-only)
  # AGENT_PREFIX: run the agent through a wrapper, e.g. setpriv with only
  # the Helm chart's capabilities (it execs, so $! stays the agent)
  ${AGENT_PREFIX:-} ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:$PORT --capture 6s --cooldown 2s ${AGENT_ARGS:-} >"$OUT/agent-$s.log" 2>&1 &
  AGENT=$!
  for _ in $(seq 60); do curl -sf 127.0.0.1:$PORT/api/status >/dev/null && break; sleep 0.5; done
  if [ "$s" = tcp_loss ]; then fault_tcp_loss; tc qdisc change dev rwlveth0 root netem loss 0% delay 5ms; fi
  # background that belongs to the scenario but is not the fault (e.g. the
  # victim service of a noisy neighbour): runs through the baseline too
  hook pre "$s"
  sleep "$BASE_S"
  local false_before; false_before=$(bundles | wc -l)
  local t0; t0=$(mono)
  if [ "$s" = tcp_loss ]; then tc qdisc change dev rwlveth0 root netem loss 15% delay 5ms; else "fault_$s"; fi
  # wait for an automatic trigger after t0
  local b="" how="manual"
  local deadline=$(( $(date +%s%N) + DETECT_S * 1000000000 ))
  while [ "$(date +%s%N)" -lt "$deadline" ]; do
    for d in $(ls -d "$BDIR"/incident-* "$BDIR"/*.partial 2>/dev/null); do
      [ -f "$d/manifest.json" ] || continue
      local ts; ts=$(python3 -c "import json;print(json.load(open('$d/manifest.json'))['trigger']['ts_mono_ns'])")
      [ "$ts" -gt "$t0" ] && { b=$d; how=auto; break; }
    done
    [ -n "$b" ] && break
    # a capture in progress also counts: its manifest appears after persisting
    if curl -s 127.0.0.1:$PORT/api/status | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]["state"]; sys.exit(0 if s in ("CAPTURING","PERSISTING") else 1)' 2>/dev/null; then
      how=auto_pending
    fi
    [ "$how" = auto_pending ] && break
    sleep 0.5
  done
  if [ "$how" = auto_pending ]; then
    for _ in $(seq 60); do
      for d in $(bundles); do
        [ -f "$d/manifest.json" ] || continue
        local ts; ts=$(python3 -c "import json;print(json.load(open('$d/manifest.json'))['trigger']['ts_mono_ns'])")
        [ "$ts" -gt "$t0" ] && { b=$d; break; }
      done
      [ -n "$b" ] && break; sleep 0.5
    done
    how=auto
    [ -z "$b" ] && how=manual
  fi
  if [ -z "$b" ]; then
    how=manual
    local before; before=$(bundles)
    curl -sf -XPOST 127.0.0.1:$PORT/api/trigger -H 'Content-Type: application/json' -d "{\"note\":\"experiment-m $s\"}" >/dev/null
    for _ in $(seq 120); do
      for d in $(bundles); do echo "$before" | grep -qx "$d" || b=$d; done
      [ -n "$b" ] && wait_persisted "$b" && break; sleep 0.5
    done
  fi
  hook stop "$s"
  kill_faults
  hook undo "$s"
  CUR=""
  ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null
  kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""
  if [ -z "$b" ]; then log "  no bundle"; return; fi
  local cause_var="CAUSE_$s" culprit_var="CULPRIT_$s"
  ./bin/rewind analyze "$b" > "$OUT/analysis-$s-$rep.json" 2>/dev/null
  python3 - "$b" "$OUT/analysis-$s-$rep.json" "$s" "$rep" "$how" "$t0" "$false_before" "${!cause_var}" "${!culprit_var:-}" >> "$OUT/results.jsonl" <<'PY'
import json, sys
b, af, s, rep, how, t0, fb, cause, culprit = sys.argv[1:]
m = json.load(open(f"{b}/manifest.json")); a = json.load(open(af))
cands = a["candidates"]
rank = next((i + 1 for i, c in enumerate(cands) if c["id"] == cause and c["verdict"] != "not_supported"), None) if cause else None
print(json.dumps({
    "scenario": s, "rep": int(rep), "trigger": how, "trigger_type": m["trigger"]["type"],
    "latency_s": round((m["trigger"]["ts_mono_ns"] - int(t0)) / 1e9, 2),
    "false_triggers_in_baseline": int(fb),
    "expected": cause, "verdict": a["verdict"],
    "top": {"id": cands[0]["id"], "verdict": cands[0]["verdict"], "score": cands[0]["score"]},
    "expected_rank": rank,
    "expected_verdict": next((c["verdict"] for c in cands if c["id"] == cause), None),
    "others_supported": [c["id"] for c in cands if c["verdict"] == "supported" and c["id"] != cause],
    "entities": [e["label"] for c in cands[:1] for e in c["entities"]][:4],
    # does the expected candidate name the culprit (process, mount, endpoint)?
    "culprit": culprit or None,
    "culprit_named": (any(culprit in e["label"] for c in cands if c["id"] == cause for e in c["entities"])
                      if culprit else None),
}))
PY
  python3 experiments/m_summarize.py "$OUT" --last | tee -a "$OUT/run.log"
  find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null
  rm -rf "${SCR:?}"/*
  sleep 3
}
log "node: $NCPU cpus, kernel $(uname -r); baseline ${BASE_S}s, detect window ${DETECT_S}s, reps $REPS, shipped defaults"
for rep in $(seq "${REP_START:-1}" "$REPS"); do
  for s in ${ONLY:-$ALL}; do run "$s" "$rep"; done
done
python3 experiments/m_summarize.py "$OUT" | tee "$OUT/summary.txt"
