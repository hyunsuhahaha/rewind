#!/usr/bin/env bash
# Experiment O: what the observer spends while the node is in a fault, by how
# the incident is persisted (docs/dynamic-seal.md has the report).
#
#   modes   off    no agent (baseline for the application probe)
#           write  --seal=false: bundle built on the node right after capture
#           raw    --seal-mode raw: raw seal right after capture
#           auto   --seal-mode auto: chosen from measured pressure (hold while the disk is saturated)
#   faults  disk   4 x dd oflag=direct 1 MiB writes in a loop, same filesystem as the bundles
#           cpu    2 x nproc busy loops
#
# Timeline per run: agent start -> WARM s -> fault start -> +5 s manual trigger
# -> capture CAPTURE s -> fault keeps going until FAULT s after its start ->
# fault stop -> wait until the bundle is materialised (or WAIT_MAX s).
# POLICY=file.json selects a capture policy (experiments/o_policy_heavy.json:
# record every event, so the pre/post buffers fill as on a busy node).
# Must run as root (eBPF). Usage:
#   o_dynamic_seal.sh BIN OUTDIR [REPS] ["disk cpu"] ["off write raw auto"]
set -uo pipefail
BIN=${1:?rewind binary}; OUT=${2:?output dir}; REPS=${3:-3}
SCENS=${4:-"disk cpu"}; MODES=${5:-"off write raw auto"}
WARM=${WARM:-30}; FAULT=${FAULT:-45}; CAPTURE=${CAPTURE:-10}; TRIG_AFTER=${TRIG_AFTER:-5}; WAIT_MAX=${WAIT_MAX:-120}
PORT=9190; API=http://127.0.0.1:$PORT
HERE=$(cd "$(dirname "$0")" && pwd)
RUNROOT=${RUNROOT:-/root/rw/o-run}
mkdir -p "$OUT"; RES="$OUT/results.jsonl"; touch "$RES"
now() { date +%s.%N; }

fault_start() { # $1 scenario $2 dir; starts a process group, prints its pgid
  case $1 in
    disk) setsid bash -c 'for i in 1 2 3 4; do (while :; do dd if=/dev/zero of="$0/fill$i" bs=1M count=256 oflag=direct status=none; done) & done; wait' "$2" &>/dev/null & ;;
    cpu)  setsid bash -c 'for i in $(seq $(( $(nproc) * 2 ))); do (while :; do :; done) & done; wait' &>/dev/null & ;;
  esac
  echo $!
}

run_one() { # scenario mode rep
  local scen=$1 mode=$2 rep=$3 d="$RUNROOT" apid="" ppid fpid
  rm -rf "$d"; mkdir -p "$d/b"
  if [ "$scen" = disk ]; then python3 "$HERE/lib/probe.py" fsync "$d/probe.dat" > "$d/probe.csv" & else python3 "$HERE/lib/probe.py" sched > "$d/probe.csv" & fi
  ppid=$!
  if [ "$mode" != off ]; then
    local flags=(--seal-mode "$mode")
    [ "$mode" = write ] && flags=(--seal=false)
    [ -n "${POLICY:-}" ] && flags+=(--policy "$POLICY")
    "$BIN" agent --bundle-dir "$d/b" --listen 127.0.0.1:$PORT --capture ${CAPTURE}s --cooldown 10s --no-auto-trigger \
      --materialize-quiet 10s --min-free-mb 100 --max-total-mb 4096 "${flags[@]}" > "$d/agent.log" 2>&1 &
    apid=$!
    for _ in $(seq 40); do curl -sf $API/api/status >/dev/null && break; sleep 0.5; done
  fi
  sleep "$WARM"
  [ -n "$apid" ] && cp /proc/$apid/io "$d/io.fault0" && cp /proc/$apid/stat "$d/stat.fault0"
  local t_fault; t_fault=$(now)
  fpid=$(fault_start "$scen" "$d")
  sleep "$TRIG_AFTER"
  local t_trig; t_trig=$(now)
  [ -n "$apid" ] && curl -sf -XPOST $API/api/trigger -H 'Content-Type: application/json' -d "{\"note\":\"exp-O $scen $mode $rep\"}" > "$d/trigger.json"
  sleep "$(python3 -c "print(max(0, $t_fault + $FAULT - $(now)))")"
  [ -n "$apid" ] && cp /proc/$apid/io "$d/io.fault1" && cp /proc/$apid/stat "$d/stat.fault1"
  kill -- -"$fpid" 2>/dev/null; sleep 0.5; pkill -f "of=$d/fill" 2>/dev/null
  local t_end; t_end=$(now)
  printf 't_fault=%s\nt_trig=%s\nt_end=%s\ncapture_s=%s\n' "$t_fault" "$t_trig" "$t_end" "$CAPTURE" > "$d/times.env"
  if [ -n "$apid" ]; then
    local id; id=$(python3 -c "import json;print(json.load(open('$d/trigger.json')).get('incident_id',''))" 2>/dev/null)
    for _ in $(seq "$WAIT_MAX"); do
      [ -d "$d/b/incident-$id" ] && break
      sleep 1
    done
    sleep 1
    curl -sf $API/api/status > "$d/status.json"
    curl -sf "$API/api/incidents/$id/verify" > "$d/verify.json"
    cp /proc/$apid/io "$d/io.done"; cp /proc/$apid/stat "$d/stat.done"
    kill -INT "$apid"; wait "$apid" 2>/dev/null
  fi
  kill "$ppid" 2>/dev/null; wait "$ppid" 2>/dev/null
  python3 "$HERE/lib/o_measure.py" "$d" "$scen" "$mode" "$rep" | tee -a "$RES"
  mkdir -p "$OUT/logs"; cp "$d/agent.log" "$OUT/logs/$scen-$mode-$rep.log" 2>/dev/null; cp "$d/verify.json" "$OUT/logs/$scen-$mode-$rep.verify.json" 2>/dev/null
  rm -rf "$d"
}

for rep in $(seq "$REPS"); do
  for scen in $SCENS; do
    m=($MODES)
    # rotate the mode order each repetition (order effects: page cache, disk state)
    for i in "${!m[@]}"; do run_one "$scen" "${m[$(( (i + rep - 1) % ${#m[@]} ))]}" "$rep"; done
  done
done
echo "wrote $RES"
