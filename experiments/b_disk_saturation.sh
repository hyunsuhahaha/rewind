#!/bin/bash
# Experiment B — Disk I/O saturation on a dedicated, size-limited test file.
EXP=b_disk_saturation
source "$(dirname "$0")/lib.sh"
WARMUP=${WARMUP:-40}
RUNTIME=${RUNTIME:-45}
FDIR=/var/tmp/rewind-fio
SIZE=${SIZE:-2G}

# never write to user data: dedicated directory, removed afterwards
mkdir -p "$FDIR"
CLEANUP_HOOKS+=("pkill -x fio" "rm -rf $FDIR")
FREE_KB=$(df --output=avail -k /var/tmp | tail -1)
[ "$FREE_KB" -gt $((8 * 1024 * 1024)) ] || { log "need >= 8 GiB free on /var/tmp"; exit 1; }

start_agent
log "agent up; warmup ${WARMUP}s"
sleep "$WARMUP"
T0=$(date +%s.%N)
log "inject: fio randwrite direct=1 iodepth=64 numjobs=4 size=$SIZE for ${RUNTIME}s"
timeout $((RUNTIME + 30)) fio --name=rewind-sat --directory="$FDIR" --size="$SIZE" --rw=randwrite --bs=4k \
  --direct=1 --ioengine=libaio --iodepth=64 --numjobs=4 --time_based --runtime="$RUNTIME" --group_reporting \
  --output-format=json > "$OUT/ground_truth_fio.json" 2>"$OUT/fio.err" &
R=$(wait_incident 160 "$T0") || { log "no incident persisted"; exit 1; }
log "incident: $R (id state detect_latency_s)"
wait_jobs
echo "{\"injected_at_unix\": $T0, \"injector\": \"fio randwrite 4k qd64 x4 on $FDIR\", \"detect_latency_s\": ${R##* }, \"expected_category\": \"disk\"}" > "$OUT/ground_truth.json"
scrape_metrics metrics.prom
collect_bundle "${R%% *}"
