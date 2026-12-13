#!/usr/bin/env bash
# Experiment L: does each state component help name the cause of a fault?
#
# For every scenario: start the agent with every component collected at every
# keyframe (set through the control API, which this also exercises), record a
# 30 s baseline, inject the fault, trigger manually after FAULT_S, and score
# the bundle's trigger keyframe against the baseline (snapbench -indicators).
#
# Safety (spec): every fault is confined to resources created here and removed
# afterwards - a dedicated cgroup subtree (/sys/fs/cgroup/rewind-l), a scratch
# directory, a dedicated veth pair + netns for packet loss, loopback ports.
# No real interface, service or existing data is touched.
set -u
cd "$(dirname "$0")/.."
OUT=results/l_fault_scenarios; mkdir -p "$OUT"
[ -z "${KEEP:-}" ] && { : > "$OUT/indicators.jsonl"; : > "$OUT/run.log"; }
BASE_S=${BASE_S:-30}; FAULT_S=${FAULT_S:-20}; REPS=${REPS:-2}
CG=/sys/fs/cgroup/rewind-l; SCR=/var/tmp/rewind-l; BDIR=/var/lib/rewind-l; PORT=9497
NS=rwl; NCPU=$(nproc)
ONLY=${ONLY:-}
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
mono() { python3 -c 'import time;print(time.clock_gettime_ns(time.CLOCK_MONOTONIC))'; }
AGENT=""; FAULT_PIDS=""
kill_faults() {
  local pids=$FAULT_PIDS
  for p in $FAULT_PIDS; do pkill -TERM -P "$p" 2>/dev/null; kill -TERM "$p" 2>/dev/null; done
  sleep 1
  for p in $FAULT_PIDS; do pkill -KILL -P "$p" 2>/dev/null; kill -KILL "$p" 2>/dev/null; done
  FAULT_PIDS=""
  # anything left in our cgroups
  for f in $(find "$CG" -name cgroup.procs 2>/dev/null); do for p in $(cat "$f"); do kill -KILL "$p" 2>/dev/null; done; done
  # wait only for the fault processes: a bare `wait` would also wait for the agent
  for p in $pids; do wait "$p" 2>/dev/null; done
}
cleanup() {
  kill_faults
  [ -n "$AGENT" ] && kill -TERM "$AGENT" 2>/dev/null; wait 2>/dev/null
  ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null
  if [ -d "$CG" ]; then find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir "$CG" 2>/dev/null; fi
  rm -rf "$SCR" "$BDIR"
}
trap cleanup EXIT
mkdir -p "$SCR" "$CG"
for c in cpu memory pids io; do echo "+$c" > "$CG/cgroup.subtree_control" 2>/dev/null; done
. experiments/lib/scenarios.sh

# ---------------------------------------------------------------- driver
start_agent() {
  rm -rf "$BDIR"
  ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:$PORT --no-auto-trigger --capture 6s --cooldown 2s >"$OUT/agent-$1.log" 2>&1 &
  AGENT=$!
  for _ in $(seq 60); do curl -sf 127.0.0.1:$PORT/api/control >/dev/null && break; sleep 0.5; done
  # every component on every keyframe, through the control API (as an operator would)
  local v; v=$(curl -s 127.0.0.1:$PORT/api/control | python3 -c 'import json,sys;print(json.load(sys.stdin)["controls"]["version"])')
  curl -sf -XPATCH 127.0.0.1:$PORT/api/control -H 'Content-Type: application/json' -d "{\"base_version\":$v,\"actor\":\"experiment-l\",\"reason\":\"evaluate every component\",
    \"components\":{\"sched\":\"keyframe\",\"memory\":\"keyframe\",\"slab\":\"keyframe\",\"disk\":\"keyframe\",\"netstat\":\"keyframe\",\"cgroup\":\"keyframe\",\"kmsg\":\"keyframe\",\"interrupts\":\"keyframe\",\"limits\":\"keyframe\"}}" >/dev/null \
    || log "  WARN: control patch failed"
}
wait_bundle() {
  for _ in $(seq 120); do
    local d; d=$(ls -d "$BDIR"/incident-* 2>/dev/null | grep -v '\.partial' | head -1)
    [ -n "$d" ] && [ -f "$d/manifest.json" ] && { echo "$d"; return 0; }
    sleep 0.5
  done
  return 1
}
run() { # scenario rep
  local s=$1 rep=$2
  log "== $s rep $rep"
  start_agent "$s"
  if [ "$s" = tcp_loss ]; then fault_tcp_loss; tc qdisc change dev rwlveth0 root netem loss 0% delay 5ms; fi
  sleep "$BASE_S"
  local t0; t0=$(mono)
  if [ "$s" = tcp_loss ]; then tc qdisc change dev rwlveth0 root netem loss 15% delay 5ms; else "fault_$s"; fi
  sleep "$FAULT_S"
  curl -sf -XPOST 127.0.0.1:$PORT/api/trigger -H 'Content-Type: application/json' -d "{\"note\":\"experiment-l $s\"}" >/dev/null
  local b; b=$(wait_bundle) || { log "  no bundle"; kill_faults; kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""; return; }
  kill_faults
  ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null
  kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""
  local exp_var="EXPECT_$s"
  ./bin/snapbench -indicators "$b" -fault-start "$t0" -label "$s" \
    | python3 -c "import json,sys; r=json.load(sys.stdin); r['rep']=$rep; r['expect']='${!exp_var}'.split(); print(json.dumps(r))" >> "$OUT/indicators.jsonl"
  python3 - "$OUT/indicators.jsonl" <<'PY' | tee -a "$OUT/run.log"
import json,sys
r=[json.loads(l) for l in open(sys.argv[1])][-1]
fired=[f"{i['component']}.{i['name']}" for i in r["indicators"] if i["fired"]]
hit=[e for e in r["expect"] if e in fired]
print(f"   expected hit {len(hit)}/{len(r['expect'])}: {hit}  | fired: {fired}")
PY
  find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null
  rm -rf "${SCR:?}"/*
  sleep 3
}
log "node: $NCPU cpus, kernel $(uname -r); baseline ${BASE_S}s, fault ${FAULT_S}s, reps $REPS"
for rep in $(seq "$REPS"); do
  for s in ${ONLY:-$ALL}; do run "$s" "$rep"; done
done
python3 experiments/l_summarize.py "$OUT" | tee "$OUT/summary.txt"
