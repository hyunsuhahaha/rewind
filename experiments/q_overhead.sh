#!/usr/bin/env bash
# Experiment Q2: cost of the trace flags, and runtime on/off (docs/trace-join.md).
#
# Same load in every condition: tracedemo sends RATE requests/s as OTLP JSON
# spans (one batch per second) for DUR s. The agent's CPU time (utime+stime
# from /proc) over that window is compared between
#   off      no feature: the receiver answers 404, spans are dropped
#   ingest   trace_ingest: spans parsed, pid/tid mapped, kept in the ring
#   trigger  trace_ingest,trace_trigger (threshold 600 s: checked, never fires)
#   waits    trace_ingest,trace_waits, events mode: every traced wait sent as an event
#   ringnd   trace_ingest,trace_waits, ring mode, no drain: rings read only when spans arrive
#   ring     trace_ingest,trace_waits, ring mode, drained into the agent every second
# DEMO_ARGS: extra tracedemo flags (e.g. "-fsync-n 40" for many waits per thread)
# Besides the agent's CPU, the kernel time of REWIND's BPF programs
# (kernel.bpf_stats_enabled=1, run_time_ns from the program fds' fdinfo):
# it runs on the application's threads and is not in the agent's CPU.
# Then, in the ingest condition, the flag is turned off and on again through
# PATCH /api/control while the agent runs, and the receiver's answers, the
# span ring and the audit history are recorded.
#
# Must run as root. usage: q_overhead.sh REWIND TRACEDEMO OUTDIR [REPS]
set -uo pipefail
BIN=${1:?rewind}; DEMO=${2:?tracedemo}; OUT=${3:?outdir}; REPS=${4:-3}
DUR=${DUR:-40}; RATE=${RATE:-2000}
PORT=9193; API=http://127.0.0.1:$PORT; D=${RUNROOT:-/root/rw/q2-run}
mkdir -p "$OUT"
ticks() { awk '{print $14+$15}' "/proc/$1/stat"; }
bpfns() { cat /proc/"$1"/fdinfo/* 2>/dev/null | awk '/^run_time_ns:/{s+=$2} END{print s+0}'; }
sysctl -qw kernel.bpf_stats_enabled=1
one_span() { python3 - <<'PY'
import json,os,time
n=time.time_ns()
print(json.dumps({"resourceSpans":[{"resource":{"attributes":[{"key":"process.pid","value":{"intValue":str(os.getpid())}}]},
 "scopeSpans":[{"spans":[{"traceId":os.urandom(16).hex(),"spanId":os.urandom(8).hex(),"name":"probe","startTimeUnixNano":str(n-1000000),"endTimeUnixNano":str(n)}]}]}]}))
PY
}
post() { curl -s -o /dev/null -w '%{http_code}' -XPOST $API/v1/traces -H 'Content-Type: application/json' -d "$(one_span)"; }
patch() { # $1 = features json
  local v; v=$(curl -s $API/api/control | python3 -c 'import json,sys; j=json.load(sys.stdin); print(j.get("controls",j)["version"])')
  curl -s -o /dev/null -w '%{http_code}' -XPATCH $API/api/control -H 'Content-Type: application/json' \
    -d "{\"base_version\":$v,\"actor\":\"q2\",\"reason\":\"toggle test\",\"features\":$1}"
}
held() { curl -s $API/api/status | python3 -c 'import json,sys; t=json.load(sys.stdin)["status"].get("traces"); print(t["held"] if t else "null")'; }

run_one() { # cond rep
  local cond=$1 rep=$2 feat=""
  case $cond in ingest) feat="--features trace_ingest" ;; waits) feat="--features trace_ingest,trace_waits --trace-waits-mode events" ;; ring) feat="--features trace_ingest,trace_waits --trace-waits-mode ring --trace-waits-drain 1s" ;; ringnd) feat="--features trace_ingest,trace_waits --trace-waits-mode ring --trace-waits-drain 0" ;; trigger) feat="--features trace_ingest,trace_trigger --trace-trigger-ms 600000" ;; esac
  rm -rf "$D"; mkdir -p "$D/b" "$D/demo"
  # shellcheck disable=SC2086
  "$BIN" agent --bundle-dir "$D/b" --listen 127.0.0.1:$PORT --no-auto-trigger $feat > "$D/agent.log" 2>&1 &
  local apid=$!
  for _ in $(seq 40); do curl -sf $API/api/status >/dev/null && break; sleep 0.5; done
  sleep 5
  local t0; t0=$(ticks $apid); local b0; b0=$(bpfns $apid)
  "$DEMO" -otlp $API/v1/traces -duration ${DUR}s -rate "$RATE" -compute-ms 1 ${DEMO_ARGS:-} -dir "$D/demo" > "$D/demo.out" 2>&1
  local t1; t1=$(ticks $apid); local b1; b1=$(bpfns $apid)
  local rss; rss=$(awk '/VmRSS/{print $2}' /proc/$apid/status)
  local h; h=$(held)
  local ev; ev=$(curl -s $API/api/status | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; t=s.get("traces") or {}; print(json.dumps({"events_received": s.get("userspace_events_received"), "queue_dropped": s.get("userspace_queue_dropped"), "wait_store": t.get("wait_store"), "wait_rings": t.get("wait_rings")}))')
  echo "$ev" > "$D/kernel_sources.json"
  local tog="{}"
  if [ "$cond" = ingest ]; then
    local a b c d e f
    a=$(post); b=$(patch '{"trace_ingest":false}'); c=$(post); d=$(held); e=$(patch '{"trace_ingest":true}'); f=$(post)
    local hist; hist=$(curl -s "$API/api/control/history?n=10" | python3 -c 'import json,sys; j=json.load(sys.stdin); h=j.get("history",j) if isinstance(j,dict) else j; print(len([x for x in h if x.get("actor")=="q2"]))')
    tog=$(printf '{"post_on":%s,"patch_off":%s,"post_off":%s,"held_off":"%s","patch_on":%s,"post_on_again":%s,"audit_entries":%s}' "$a" "$b" "$c" "$d" "$e" "$f" "$hist")
  fi
  kill -INT $apid; wait $apid 2>/dev/null
  local hz; hz=$(getconf CLK_TCK)
  python3 - "$cond" "$rep" "$t0" "$t1" "$hz" "$rss" "$h" "$DUR" "$D/demo.out" "$tog" "$b0" "$b1" <<'PY' | tee -a "$OUT/results.jsonl"
import json,sys
cond,rep,t0,t1,hz,rss,held,dur,demo,tog,b0,b1=sys.argv[1:]
d=json.loads(open(demo).read().strip().splitlines()[-1])
cpu=(int(t1)-int(t0))/int(hz)
print(json.dumps({"cond":cond,"rep":int(rep),"agent_cpu_s":round(cpu,2),"agent_cpu_pct":round(100*cpu/float(dur),2),
  "bpf_cpu_pct":round(100*(int(b1)-int(b0))/1e9/float(dur),2),
  "spans_sent":d["spans_sent"],"spans_per_s":round(d["spans_sent"]/float(dur)),"export_status":d["export_status"],
  "rss_kb":int(rss),"spans_held":None if held=="null" else int(held),"toggle":json.loads(tog),
  "kernel":json.load(open(demo.rsplit("/",1)[0]+"/kernel_sources.json"))}))
PY
  rm -rf "$D"
}
for rep in $(seq "$REPS"); do for c in ${CONDS:-off ingest trigger waits ringnd ring}; do run_one $c "$rep"; done; done
echo "wrote $OUT/results.jsonl"
