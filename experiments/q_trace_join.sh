#!/usr/bin/env bash
# Experiment Q: join OpenTelemetry spans with kernel evidence (docs/trace-join.md).
#
# One run: agent with --features trace_ingest,trace_trigger (automatic
# triggers off, so only a slow span can freeze evidence) -> tracedemo sends
# compute/fsync requests as OTLP spans -> WARM s of baseline -> fault for
# FAULT s -> a slow span triggers the incident -> the bundle's traces.json
# (spans joined with the kernel events) is compared with the demo's ground
# truth (per-thread run-queue wait from schedstat, fsync time).
#
#   faults  cpu   4 x nproc busy loops
#           disk  8 x dd oflag=direct 4 MiB writes, same filesystem as the demo's fsync file
#   tid     1     spans carry thread.id  -> join per thread
#           0     no thread.id           -> join per process
#
#   feats   base  trace_ingest,trace_trigger
#           waits + trace_waits --trace-waits-mode events: every traced wait sent as an event
#           ring  + trace_waits --trace-waits-mode ring: per-thread wait rings in the kernel
#
# Must run as root (eBPF). usage: q_trace_join.sh REWIND TRACEDEMO OUTDIR [REPS] ["cpu disk"] ["1 0"] ["base"]
set -uo pipefail
BIN=${1:?rewind}; DEMO=${2:?tracedemo}; OUT=${3:?outdir}; REPS=${4:-3}
FAULTS=${5:-"cpu disk"}; TIDS=${6:-"1 0"}; FEATS=${7:-base}
WARM=${WARM:-20}; FAULT=${FAULT:-25}; TRIG_MS=${TRIG_MS:-100}; RATE=${RATE:-200}; WORKERS=${WORKERS:-8}
PORT=9192; API=http://127.0.0.1:$PORT
HERE=$(cd "$(dirname "$0")" && pwd)
RUNROOT=${RUNROOT:-/root/rw/q-run}
mkdir -p "$OUT"
now() { date +%s.%N; }

fault_start() { # $1 scenario $2 dir; prints the pgid
  case $1 in
    disk) setsid bash -c 'for i in $(seq 8); do (while :; do dd if=/dev/zero of="$0/fill$i" bs=4M count=64 oflag=direct status=none; done) & done; wait' "$2" &>/dev/null & ;;
    cpu)  setsid bash -c 'for i in $(seq $(( $(nproc) * 4 ))); do (while :; do :; done) & done; wait' &>/dev/null & ;;
  esac
  echo $!
}

run_one() { # fault tid rep feats
  local fault=$1 tid=$2 rep=$3 feats=$4 d="$RUNROOT" name="$1-tid$2-$3"
  local flist=trace_ingest,trace_trigger mode=""
  case $feats in
    waits) flist=$flist,trace_waits; mode="--trace-waits-mode events"; name="waits-$name" ;;
    ring)  flist=$flist,trace_waits; mode="--trace-waits-mode ring"; name="ring-$name" ;;
  esac
  rm -rf "$d"; sync; sleep 5 # previous run's writeback must not land in this baseline
  mkdir -p "$d/b" "$d/demo"
  "$BIN" agent --bundle-dir "$d/b" --listen 127.0.0.1:$PORT --capture 10s --cooldown 60s --no-auto-trigger \
    --materialize-quiet 10s --min-free-mb 100 --max-total-mb 4096 \
    --features "$flist" $mode --trace-trigger-ms "$TRIG_MS" > "$d/agent.log" 2>&1 &
  local apid=$!
  for _ in $(seq 40); do curl -sf $API/api/status >/dev/null && break; sleep 0.5; done
  sleep 3
  local total=$((WARM + FAULT + 5))
  "$DEMO" -otlp $API/v1/traces -duration ${total}s -rate "$RATE" -workers "$WORKERS" -dir "$d/demo" \
    -emit-tid=$([ "$tid" = 1 ] && echo true || echo false) -truth "$d/truth.jsonl" > "$d/demo.out" 2>&1 &
  local dpid=$!
  local t_demo; t_demo=$(now)
  sleep "$WARM"
  local t_fault; t_fault=$(now)
  local fpid; fpid=$(fault_start "$fault" "$d")
  sleep "$FAULT"
  kill -- -"$fpid" 2>/dev/null; sleep 0.5; pkill -f "of=$d/fill" 2>/dev/null
  local t_end; t_end=$(now)
  wait "$dpid"
  printf 't_demo=%s\nt_fault=%s\nt_end=%s\n' "$t_demo" "$t_fault" "$t_end" > "$d/times.env"
  sleep 12 # capture (10 s) ends, seal
  curl -sf $API/api/status > "$d/status.json"
  local id; id=$(python3 -c "
import json; s=json.load(open('$d/status.json'))['status']
inc=s.get('incidents') or []  # automatic triggers are off: every incident is a trace trigger
print(inc[0]['id'] if inc else '')" 2>/dev/null)
  if [ -n "$id" ]; then
    curl -sf "$API/api/incidents/$id/traces" > "$d/traces.json"
    curl -sf "$API/api/incidents/$id/verify" > "$d/verify.json"
  fi
  kill -INT "$apid"; wait "$apid" 2>/dev/null
  mkdir -p "$OUT/$name"
  cp "$d/times.env" "$d/truth.jsonl" "$d/demo.out" "$d/agent.log" "$d/status.json" "$OUT/$name/" 2>/dev/null
  [ -s "$d/traces.json" ] && cp "$d/traces.json" "$d/verify.json" "$OUT/$name/"
  python3 "$HERE/lib/q_eval.py" "$OUT/$name" "$fault" "$tid" "$rep" "$feats" | tee -a "$OUT/results.jsonl"
  rm -rf "$d"
}

for rep in $(seq "$REPS"); do
  for fault in $FAULTS; do
    for tid in $TIDS; do for f in $FEATS; do run_one "$fault" "$tid" "$rep" "$f"; done; done
  done
done
echo "wrote $OUT/results.jsonl"
