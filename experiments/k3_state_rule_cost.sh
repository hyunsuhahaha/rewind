#!/usr/bin/env bash
# Experiment K3: cost of what was added for state-based detection.
#   1. task iterator record 96 -> 112 bytes (fd fields): tasks-iter cost per
#      snapshot, same conditions as experiment H (idle, 5,000 processes)
#   2. fs component (statfs per block-device filesystem): cost per collection
#   3. state-rule evaluation (snapshot.Detector) per periodic keyframe, read
#      from the running agent's own accounting (/api/status), idle and with
#      5,000 processes
# Load is synthetic and local (sleep processes). Nothing else is touched.
set -u
cd "$(dirname "$0")/.."
OUT=results/k3_state_rule_cost; mkdir -p "$OUT"; : > "$OUT/runs.jsonl"; : > "$OUT/run.log"
REPS=${REPS:-3}; N=${N:-50}; SETTLE=${SETTLE:-90}
PORT=9396; BDIR=/var/lib/rewind-k3
GEN_PIDS=""; AGENT=""
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
cleanup() {
  [ -n "$AGENT" ] && { kill -INT "$AGENT" 2>/dev/null; wait "$AGENT" 2>/dev/null; }
  for p in $GEN_PIDS; do kill "$p" 2>/dev/null; done; wait 2>/dev/null
  rm -rf "$BDIR"
}
trap cleanup EXIT
spawn_procs() { for _ in $(seq "$1"); do sleep 3600 & GEN_PIDS="$GEN_PIDS $!"; done; }
emit() { python3 -c 'import json,sys; d=json.loads(sys.argv[1]); d.update(json.loads(sys.argv[2])); print(json.dumps(d))' "$1" "$2" >> "$OUT/runs.jsonl"; }

for cond in idle procs5000; do
  [ "$cond" = procs5000 ] && spawn_procs 5000
  nproc_now=$(ls -d /proc/[0-9]* | wc -l)
  log "== $cond ($nproc_now processes)"
  for rep in $(seq "$REPS"); do
    ./bin/snapbench -method tasks-iter -n "$N" -label "$cond" | while read -r l; do emit "$l" "{\"part\":\"tasks_iter\",\"rep\":$rep,\"procs\":$nproc_now}"; done
    ./bin/snapbench -components -n "$N" -gap 20ms -label "$cond" | grep '"component":"fs"' | while read -r l; do emit "$l" "{\"part\":\"fs_component\",\"rep\":$rep}"; done
  done
  rm -rf "$BDIR"
  ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:$PORT --no-auto-trigger >"$OUT/agent-$cond.log" 2>&1 &
  AGENT=$!
  sleep "$SETTLE"
  s=$(curl -s 127.0.0.1:$PORT/api/status | python3 -c 'import json,sys; k=json.load(sys.stdin)["status"]["keyframes"]; print(json.dumps({"state_rules":k.get("state_rules"),"keyframe_last":k.get("last")}))')
  emit "{\"label\":\"$cond\",\"part\":\"detector\",\"procs\":$nproc_now}" "$s"
  log "  detector: $s"
  kill -INT "$AGENT"; wait "$AGENT" 2>/dev/null; AGENT=""
done
python3 - "$OUT" <<'PY' | tee "$OUT/summary.txt"
import json, sys, statistics as st
rows = [json.loads(l) for l in open(sys.argv[1] + "/runs.jsonl")]
for cond in ("idle", "procs5000"):
    ti = [r for r in rows if r["part"] == "tasks_iter" and r["label"] == cond]
    fs = [r for r in rows if r["part"] == "fs_component" and r["label"] == cond]
    de = [r for r in rows if r["part"] == "detector" and r["label"] == cond]
    if ti:
        v = [r["cpu_us_per_snap"] for r in ti]
        print(f"{cond:10} tasks-iter cpu/snapshot  median {st.median(v):.0f} us [{min(v):.0f}-{max(v):.0f}]  ({ti[0]['procs']} processes)")
    if fs:
        v = [r["cpu_us_p50"] for r in fs]
        print(f"{cond:10} fs component cpu p50     median {st.median(v):.0f} us [{min(v):.0f}-{max(v):.0f}]  wall p95 {max(r['wall_us_p95'] for r in fs):.0f} us")
    for r in de:
        d = r.get("state_rules") or {}
        print(f"{cond:10} state rules per keyframe mean {d.get('mean_us')} us, max {d.get('max_us')} us over {d.get('evaluations')} keyframes "
              f"-> {d.get('mean_us', 0) / 2e6:.6f} cores at a 2 s keyframe interval")
PY
