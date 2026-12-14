#!/bin/bash
# Benchmark: same workload under 4 conditions, interleaved, REPS repetitions.
#   none        recorder not running
#   normal      recorder in Normal Mode (auto triggers off so it stays normal)
#   incident    recorder in Incident Mode for the whole run (manual trigger)
#   continuous  comparison baseline: every event recorded continuously to disk
# Output: results/bench/raw.csv and results/bench/summary.json
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REWIND="$ROOT/bin/rewind"; RWBENCH="$ROOT/bin/rwbench"
OUT="$ROOT/results/bench"; mkdir -p "$OUT"
REPS=${REPS:-5}; DUR=${DUR:-20}; WARM=${WARM:-6}; CONNS=${CONNS:-32}; WORK=${WORK:-200}
PORT=9295; API="http://127.0.0.1:$PORT"
BDIR=/var/lib/rewind-bench; DUMP=/var/tmp/rewind-continuous.jsonl.gz
AGENT=""
cleanup() { [ -n "$AGENT" ] && kill -INT "$AGENT" 2>/dev/null && wait "$AGENT" 2>/dev/null; rm -f "$DUMP"; }
trap cleanup EXIT
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }

proc_cpu() { awk '{print ($14+$15)/100}' "/proc/$1/stat" 2>/dev/null || echo 0; }
proc_wbytes() { awk '/^write_bytes/{print $2}' "/proc/$1/io" 2>/dev/null || echo 0; }
proc_rss() { awk '/^VmRSS/{print $2*1024}' "/proc/$1/status" 2>/dev/null || echo 0; }
metric_sum() { curl -sf "$API/metrics" | awk -v p="$1" 'index($1,p)==1{s+=$2} END{printf "%.0f", s+0}'; }

echo "rep,cond,throughput,p50_us,p95_us,p99_us,agent_cpu_cores,agent_rss_max_mb,bpf_map_mb,disk_write_mb,seen,emitted,lost,loss_rate,history_s,persist_s,bundle_mb" > "$OUT/raw.csv"

run_one() { # rep cond
  local rep=$1 cond=$2 flags=()
  rm -rf "$BDIR"; mkdir -p "$BDIR"; rm -f "$DUMP"
  case $cond in
    none) ;;
    normal) flags=(--no-auto-trigger) ;;
    incident) flags=(--no-auto-trigger --capture $((DUR + 4))s) ;;
    continuous) flags=(--continuous-dump "$DUMP") ;;
  esac
  if [ "$cond" != none ]; then
    "$REWIND" agent --bundle-dir "$BDIR" --listen "127.0.0.1:$PORT" "${flags[@]}" >"$OUT/agent-$cond-$rep.log" 2>&1 &
    AGENT=$!
    for _ in $(seq 1 50); do curl -sf "$API/api/status" >/dev/null && break; sleep 0.2; done
  fi
  sleep "$WARM"
  [ "$cond" = incident ] && curl -sf -XPOST "$API/api/trigger" -H "Content-Type: application/json" -d '{"note":"bench"}' >/dev/null
  local c0=0 w0=0 s0=0 e0=0 l0=0
  if [ -n "$AGENT" ]; then
    c0=$(proc_cpu $AGENT); w0=$(proc_wbytes $AGENT)
    s0=$(metric_sum rewind_kernel_events_seen_total); e0=$(metric_sum rewind_kernel_events_emitted_total); l0=$(metric_sum rewind_kernel_events_lost_total)
  fi
  local t0=$(date +%s.%N) rssmax=0
  timeout $((DUR + 15)) "$RWBENCH" http --duration ${DUR}s --conns "$CONNS" --work-us "$WORK" > /tmp/rwb.json &
  local BP=$!
  while kill -0 $BP 2>/dev/null; do
    if [ -n "$AGENT" ]; then r=$(proc_rss $AGENT); [ "${r%.*}" -gt "${rssmax%.*}" ] && rssmax=$r; fi
    sleep 1
  done
  wait $BP
  local t1=$(date +%s.%N)
  local cpu=0 wb=0 se=0 em=0 lo=0 hist=0 pers=0 bmb=0 map=0
  if [ -n "$AGENT" ]; then
    cpu=$(echo "($(proc_cpu $AGENT) - $c0) / ($t1 - $t0)" | bc -l)
    se=$(( $(metric_sum rewind_kernel_events_seen_total) - s0 )); em=$(( $(metric_sum rewind_kernel_events_emitted_total) - e0 )); lo=$(( $(metric_sum rewind_kernel_events_lost_total) - l0 ))
    hist=$(curl -sf "$API/metrics" | awk '/^rewind_oldest_event_age_seconds/{print $2}')
    map=$(echo "$(metric_sum rewind_bpf_map_memlock_bytes) / 1048576" | bc -l)
    if [ "$cond" = incident ]; then
      for _ in $(seq 1 60); do
        st=$(curl -sf "$API/api/status" | python3 -c 'import json,sys; i=json.load(sys.stdin)["status"]["incidents"]; print(i[0]["state"] if i else "")')
        [ "$st" = persisted ] && break; sleep 1
      done
      pers=$(curl -sf "$API/metrics" | awk '/^rewind_incident_persist_duration_seconds/{print $2}')
      bmb=$(echo "$(curl -sf "$API/metrics" | awk '/^rewind_incident_bundle_bytes/{print $2}') / 1048576" | bc -l)
    fi
    wb=$(echo "($(proc_wbytes $AGENT) - $w0) / 1048576" | bc -l)
    kill -INT "$AGENT"; wait "$AGENT" 2>/dev/null; AGENT=""
    [ "$cond" = continuous ] && [ -f "$DUMP" ] && wb=$(echo "$(stat -c %s "$DUMP") / 1048576" | bc -l)
  fi
  local lr=0; [ $((em + lo)) -gt 0 ] && lr=$(echo "$lo / ($em + $lo)" | bc -l)
  python3 - "$rep" "$cond" "$cpu" "$rssmax" "$map" "$wb" "$se" "$em" "$lo" "$lr" "$hist" "$pers" "$bmb" >> "$OUT/raw.csv" <<'PY'
import json,sys
r=json.load(open("/tmp/rwb.json"))
a=sys.argv[1:]
f=lambda x: float(x or 0)
print(",".join([a[0],a[1],f"{r['throughput_per_s']:.1f}",f"{r['p50_us']:.0f}",f"{r['p95_us']:.0f}",f"{r['p99_us']:.0f}",
  f"{f(a[2]):.4f}",f"{f(a[3])/2**20:.1f}",f"{f(a[4]):.1f}",f"{f(a[5]):.1f}",a[6],a[7],a[8],f"{f(a[9]):.5f}",f"{f(a[10]):.1f}",f"{f(a[11]):.3f}",f"{f(a[12]):.2f}"]))
PY
  tail -1 "$OUT/raw.csv"
}

for rep in $(seq 1 "$REPS"); do
  for cond in none normal incident continuous; do run_one "$rep" "$cond"; done
done
python3 "$ROOT/bench/summarize.py" "$OUT/raw.csv" > "$OUT/summary.json"
cat "$OUT/summary.json"
