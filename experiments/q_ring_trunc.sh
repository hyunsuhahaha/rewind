#!/usr/bin/env bash
# Experiment Q4: when do the kernel's per-thread wait rings come out
# truncated, and what does it cost the join? (docs/trace-join.md)
#
# The ring keeps a thread's last 1024 waits. A span is summed when its batch
# arrives; if the thread waited more than 1024 times between the span's
# start and the batch's arrival, the start of the span is gone.
# Knobs, under steady CPU contention (4 x nproc busy loops) for the whole run:
#   export  the app's span export interval (OTel BatchSpanProcessor default 5 s)
# AGENT_ARGS: extra agent flags (e.g. "--sched-clock rq")
# DRAIN: --trace-waits-drain (default 1s: the agent copies the rings every
# second; 0: rings are read only when spans arrive, as in round 4)
#   fsyncs  write+fsync rounds per fsync request (tracedemo -fsync-n): each
#           fsync is one or more I/O sleeps (>= 1 ms, always recorded), so
#           this sets how fast a thread fills its ring. (Short sleeps under
#           CPU contention were tried first: the woken thread mostly runs
#           within 50 us, too few waits to fill a worker's ring.)
#
# Per run: agent (trace_ingest,trace_waits, ring) -> contention -> tracedemo
# for DUR s with -export-every E -> ring history sampled from /api/status
# mid-run -> manual trigger -> the bundle's traces.json scored against the
# demo's schedstat ground truth (lib/q_trunc_eval.py).
#
# Must run as root. usage: q_ring_trunc.sh REWIND TRACEDEMO OUTDIR [REPS] ["1 5 15"] ["1 10 40"]
set -uo pipefail
BIN=${1:?rewind}; DEMO=${2:?tracedemo}; OUT=${3:?outdir}; REPS=${4:-2}; EXPORTS=${5:-"1 5 15"}; FSYNCS=${6:-"1 10 40"}
DUR=${DUR:-60}; DRAIN=${DRAIN:-1s}; RATE=${RATE:-200}; PORT=9195; API=http://127.0.0.1:$PORT
HERE=$(cd "$(dirname "$0")" && pwd); D=${RUNROOT:-/root/rw/q4-run}
mkdir -p "$OUT"
for rep in $(seq "$REPS"); do for sl in $FSYNCS; do for e in $EXPORTS; do
  name="fsyncs${sl}-export${e}s-$rep"; rm -rf "$D"; sync; sleep 3; mkdir -p "$D/b" "$D/demo"
  "$BIN" agent --bundle-dir "$D/b" --listen 127.0.0.1:$PORT --capture 5s --no-auto-trigger \
    --features trace_ingest,trace_waits --trace-waits-mode ring --trace-waits-drain "$DRAIN" ${AGENT_ARGS:-} > "$D/agent.log" 2>&1 &
  apid=$!
  for _ in $(seq 40); do curl -sf $API/api/status >/dev/null && break; sleep 0.5; done
  sleep 3
  setsid bash -c 'for i in $(seq $(( $(nproc) * 4 ))); do (while :; do :; done) & done; wait' &>/dev/null &
  cpid=$!
  sleep 2
  "$DEMO" -otlp $API/v1/traces -duration ${DUR}s -rate "$RATE" -export-every ${e}s -fsync-n "$sl" -dir "$D/demo" -truth "$D/truth.jsonl" > "$D/demo.out" 2>&1 &
  dpid=$!
  sleep $((DUR - 3)) # late: with a long export interval the process is traced only after its first batch
  curl -s $API/api/status | python3 -c 'import json,sys; print(json.dumps(json.load(sys.stdin)["status"]["traces"]))' > "$D/traces_status_mid.json"
  wait $dpid
  kill -- -"$cpid" 2>/dev/null
  id=$(curl -s -XPOST $API/api/trigger -H 'Content-Type: application/json' -d '{"note":"q4"}' | python3 -c 'import json,sys; print(json.load(sys.stdin).get("incident_id",""))')
  sleep 8
  [ -n "$id" ] && curl -sf "$API/api/incidents/$id/traces" > "$D/traces.json"
  kill -INT $apid; wait $apid 2>/dev/null
  mkdir -p "$OUT/$name"
  gzip -c "$D/truth.jsonl" > "$OUT/$name/truth.jsonl.gz"
  [ -s "$D/traces.json" ] && gzip -c "$D/traces.json" > "$OUT/$name/traces.json.gz"
  gzip -c "$D/agent.log" > "$OUT/$name/agent.log.gz"
  cp "$D/demo.out" "$D/traces_status_mid.json" "$OUT/$name/"
  python3 "$HERE/lib/q_trunc_eval.py" "$OUT/$name" "$e" "$rep" "$sl" | tee -a "$OUT/results.jsonl"
  rm -rf "$D"
done; done; done
echo "wrote $OUT/results.jsonl"
