#!/usr/bin/env bash
# Experiment K2: cgroup collector variants (which files per cgroup) vs cgroup count.
# Same dedicated subtree as K (/sys/fs/cgroup/rewind-k), removed afterwards.
set -u
cd "$(dirname "$0")/.."
OUT=results/k2_cgroup_variants; mkdir -p "$OUT"; : > "$OUT/runs.jsonl"; : > "$OUT/run.log"
REPS=${REPS:-3}; N=${N:-30}; CG=/sys/fs/cgroup/rewind-k
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
cleanup() { if [ -d "$CG" ]; then find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir "$CG" 2>/dev/null; fi; }
trap cleanup EXIT
mkcgroups() {
  mkdir -p "$CG"; echo "+cpu +memory +pids" > "$CG/cgroup.subtree_control"
  for p in $(seq "$1"); do mkdir -p "$CG/pod$p"; echo "+cpu +memory +pids" > "$CG/pod$p/cgroup.subtree_control"; for c in 1 2; do mkdir -p "$CG/pod$p/c$c"; done; done
}
bench() {
  local n; n=$(find /sys/fs/cgroup -name cgroup.procs | wc -l)
  for rep in $(seq "$REPS"); do
    ./bin/snapbench -components -variants -n "$N" -gap 20ms -label "cgroups_$n" | sed "s/}\$/,\"rep\":$rep}/" >> "$OUT/runs.jsonl"
  done
  log "  $n cgroups done"
}
bench
mkcgroups 100; bench
mkcgroups 333; bench
python3 experiments/k_summarize.py "$OUT" | tee "$OUT/summary.txt"
