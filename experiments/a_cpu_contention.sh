#!/bin/bash
# Experiment A — CPU contention.
# Ground truth (kept in results only, never given to the analyzer):
#   stress-ng CPU hogs (2 x nCPU workers) start after a quiet baseline.
EXP=a_cpu_contention
source "$(dirname "$0")/lib.sh"
WARMUP=${WARMUP:-40}
STRESS=${STRESS:-45}
N=$(( $(nproc) * 2 ))

start_agent
log "agent up; warmup ${WARMUP}s (baseline + pre-incident history)"
timeout $((WARMUP + STRESS + 20)) "$RWBENCH" victim --duration $((WARMUP + STRESS + 10))s > "$OUT/ground_truth_victim.json" &
CLEANUP_HOOKS+=("pkill -f 'rwbench victim'")
sleep "$WARMUP"
T0=$(date +%s.%N)
log "inject: stress-ng --cpu $N for ${STRESS}s"
CLEANUP_HOOKS+=("pkill -f stress-ng")
timeout $((STRESS + 10)) stress-ng --cpu "$N" --timeout "${STRESS}s" --metrics-brief > "$OUT/stress.log" 2>&1 &
R=$(wait_incident 150 "$T0") || { log "no incident persisted"; exit 1; }
log "incident: $R (id state detect_latency_s)"
wait_jobs
echo "{\"injected_at_unix\": $T0, \"injector\": \"stress-ng --cpu $N\", \"detect_latency_s\": ${R##* }, \"expected_category\": \"cpu\"}" > "$OUT/ground_truth.json"
scrape_metrics metrics.prom
collect_bundle "${R%% *}"
