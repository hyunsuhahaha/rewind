#!/usr/bin/env bash
# Experiment K: cost of each node-state component collector (one collection),
# across the conditions that matter: idle, CPU saturated (when triggers fire),
# and a node with many cgroups (k8s-like: hundreds of pod/container cgroups).
# Cgroups are created under a dedicated /sys/fs/cgroup/rewind-k subtree and
# removed afterwards; nothing else is touched.
set -u
cd "$(dirname "$0")/.."
OUT=results/k_component_cost; mkdir -p "$OUT"; : > "$OUT/runs.jsonl"; : > "$OUT/run.log"
REPS=${REPS:-3}; N=${N:-50}
CG=/sys/fs/cgroup/rewind-k
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
STRESS=""
cleanup() {
  [ -n "$STRESS" ] && kill $STRESS 2>/dev/null; wait 2>/dev/null
  if [ -d "$CG" ]; then find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir "$CG" 2>/dev/null; fi
}
trap cleanup EXIT
mkcgroups() { # pods x containers, 2 levels below rewind-k
  echo "+cpu +memory +pids" > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null
  mkdir -p "$CG"; echo "+cpu +memory +pids" > "$CG/cgroup.subtree_control"
  for p in $(seq "$1"); do
    mkdir -p "$CG/pod$p"; echo "+cpu +memory +pids" > "$CG/pod$p/cgroup.subtree_control"
    for c in 1 2; do mkdir -p "$CG/pod$p/c$c"; done
  done
}
bench() { # label
  for rep in $(seq "$REPS"); do
    ./bin/snapbench -components -n "$N" -gap 20ms -label "$1" | sed "s/}\$/,\"rep\":$rep}/" >> "$OUT/runs.jsonl"
  done
  log "  $1 done ($(find /sys/fs/cgroup -name cgroup.procs | wc -l) cgroups)"
}
log "node: $(nproc) cpus, $(find /sys/fs/cgroup -name cgroup.procs | wc -l) cgroups, kernel $(uname -r)"
bench idle
stress-ng --cpu $(( $(nproc) * 2 )) --timeout 600s >/dev/null 2>&1 & STRESS=$!
sleep 2
bench cpu_saturated
kill $STRESS; wait $STRESS 2>/dev/null; STRESS=""
mkcgroups 100;  bench cgroups_300
mkcgroups 333;  bench cgroups_1000
python3 experiments/k_summarize.py "$OUT" | tee "$OUT/summary.txt"
