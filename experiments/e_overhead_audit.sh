#!/bin/bash
# Experiment E: overhead & side-effect audit of REWIND itself.
#
#  Part 1  per-hook worst case: workloads that hammer each hook family,
#          none vs normal, interleaved, REPS reps.
#            switch  stress-ng --switch (sched_switch/wakeup on every op)
#            fio     4k direct randwrite (block insert/issue/complete per IO)
#            http    rwbench http (realistic mixed service)
#  Part 2  in-kernel eBPF run time, measured by the kernel (bpf_stats):
#          this cost is paid inside the workload's threads, NOT in the agent's
#          CPU time, so agent CPU alone under-reports overhead.
#  Part 3  capture lifecycle timeline (auto triggers ON): per-second workload
#          throughput/p99, agent CPU, agent disk writes, system disk writes,
#          disk queue depth and recorder state through NORMAL -> CAPTURING ->
#          PERSISTING -> COOLDOWN. Checks whether REWIND's own activity
#          (persist I/O, capture) triggers further incidents.
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REWIND="$ROOT/bin/rewind"; RWBENCH="$ROOT/bin/rwbench"
BPFTOOL=$(ls /usr/lib/linux-tools/*/bpftool 2>/dev/null | head -1)
OUT="$ROOT/results/e_overhead_audit"; rm -rf "$OUT"; mkdir -p "$OUT"
REPS=${REPS:-5}; T=${T:-10}
PORT=9296; API="http://127.0.0.1:$PORT"
BDIR=/var/lib/rewind-audit; FIODIR=/var/tmp/rewind-audit-fio
AGENT=""; STATS_ORIG=$(cat /proc/sys/kernel/bpf_stats_enabled)
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
cleanup() {
  [ -n "$AGENT" ] && kill -INT "$AGENT" 2>/dev/null && wait "$AGENT" 2>/dev/null
  echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled
  rm -rf "$FIODIR" "$BDIR"
}
trap cleanup EXIT
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }
mkdir -p "$FIODIR"

start_agent() { # extra flags...
  rm -rf "$BDIR"; mkdir -p "$BDIR"
  "$REWIND" agent --bundle-dir "$BDIR" --listen "127.0.0.1:$PORT" "$@" >>"$OUT/agent.log" 2>&1 &
  AGENT=$!
  for _ in $(seq 1 50); do curl -sf "$API/api/status" >/dev/null && break; sleep 0.2; done
  sleep 3
}
stop_agent() { [ -n "$AGENT" ] && kill -INT "$AGENT" 2>/dev/null && wait "$AGENT" 2>/dev/null; AGENT=""; }

wl_switch() { stress-ng --switch 4 --timeout ${T}s --metrics --yaml "$OUT/sw.yaml" >/dev/null 2>&1
  python3 -c 'import sys,re; t=open(sys.argv[1]).read(); m=re.search(r"bogo-ops-per-second-real-time:\s*([0-9.]+)",t); print("%s,," % (m.group(1) if m else "nan"))' "$OUT/sw.yaml"; }
wl_fio() { fio --name=a --directory="$FIODIR" --rw=randwrite --bs=4k --direct=1 --ioengine=libaio --iodepth=32 \
    --size=512M --time_based --runtime=${T} --output-format=json 2>/dev/null > "$OUT/fio.json"
  python3 -c 'import json,sys; j=json.load(open(sys.argv[1]))["jobs"][0]["write"]; p=j["clat_ns"]["percentile"]; print("%.1f,%.1f,%.1f" % (j["iops"], p["50.000000"]/1e3, p["99.000000"]/1e3))' "$OUT/fio.json"; }
wl_http() { "$RWBENCH" http --duration ${T}s --conns 32 --work-us 200 | python3 -c 'import json,sys; j=json.load(sys.stdin); print("%.1f,%.0f,%.0f" % (j["throughput_per_s"], j["p50_us"], j["p99_us"]))'; }

# ---------------------------------------------------------------- Part 1
log "part 1: per-hook worst case, $REPS reps x {switch,fio,http} x {none,normal}"
echo "rep,workload,cond,rate,p50_us,p99_us,agent_cpu_cores" > "$OUT/part1.csv"
for rep in $(seq 1 "$REPS"); do
  for wl in switch fio http; do
    conds=(none normal); [ $((rep % 2)) = 0 ] && conds=(normal none)   # alternate order
    for cond in "${conds[@]}"; do
      [ "$cond" = normal ] && start_agent --no-auto-trigger
      c0=0; [ -n "$AGENT" ] && c0=$(awk '{print $14+$15}' /proc/$AGENT/stat); t0=$(date +%s.%N)
      res=$(wl_$wl)
      cpu=0; [ -n "$AGENT" ] && cpu=$(echo "($(awk '{print $14+$15}' /proc/$AGENT/stat) - $c0)/100/($(date +%s.%N)-$t0)" | bc -l)
      stop_agent
      printf "%s,%s,%s,%s,%.4f\n" "$rep" "$wl" "$cond" "$res" "$cpu" >> "$OUT/part1.csv"
      sleep 1
    done
  done
  log "  rep $rep done"
done

# ---------------------------------------------------------------- Part 2
log "part 2: in-kernel eBPF run time (bpf_stats)"
echo 1 > /proc/sys/kernel/bpf_stats_enabled
start_agent --no-auto-trigger
progs() { "$BPFTOOL" prog show -j | python3 -c '
import json,sys
out={}
# our programs are all named rw_* (bpftool here reports no pid info)
for p in json.load(sys.stdin):
    if p.get("name","").startswith("rw_"):
        out[p.get("name","?")]=[p.get("run_time_ns",0),p.get("run_cnt",0)]
print(json.dumps(out))' "$AGENT"; }
for wl in http switch; do
  b=$(progs); t0=$(date +%s.%N); r=$(wl_$wl); t1=$(date +%s.%N); a=$(progs)
  python3 - "$wl" "$b" "$a" "$t0" "$t1" "$(nproc)" >> "$OUT/part2.jsonl" <<'PY'
import json,sys
wl,b,a,t0,t1,ncpu=sys.argv[1],json.loads(sys.argv[2]),json.loads(sys.argv[3]),float(sys.argv[4]),float(sys.argv[5]),int(sys.argv[6])
el=t1-t0; rows={}; tot_ns=tot_cnt=0
for k,(ns,cnt) in a.items():
    dns,dc=ns-b.get(k,[0,0])[0],cnt-b.get(k,[0,0])[1]
    tot_ns+=dns; tot_cnt+=dc
    rows[k]={"calls_per_s":round(dc/el),"ns_per_call":round(dns/dc,1) if dc else 0,"cores":round(dns/el/1e9,4)}
print(json.dumps({"workload":wl,"elapsed_s":round(el,2),"total_cores":round(tot_ns/el/1e9,4),
  "total_share_of_node_pct":round(tot_ns/el/1e9/ncpu*100,3),"calls_per_s":round(tot_cnt/el),
  "mean_ns_per_call":round(tot_ns/tot_cnt,1) if tot_cnt else 0,"programs":rows}))
PY
done
stop_agent
echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled

# ---------------------------------------------------------------- Part 3
log "part 3: capture lifecycle timeline x${RUNS:-3} (auto triggers ON, workload from t=0, manual trigger t=55s, capture 15s, cooldown 30s)"
disk_sectors() { awk 'FNR==NR{d[$1]=1;next} ($3 in d){s+=$10} END{print s+0}' <(ls /sys/block) /proc/diskstats; }
for run in $(seq 1 "${RUNS:-3}"); do
  # The workload runs for the whole window, so the trigger baseline is learned
  # WITH the workload (it is "normal"); only REWIND's own capture/persist differ.
  start_agent --capture 15s --cooldown 30s
  TL="$OUT/part3_run${run}"
  "$RWBENCH" http --duration 110s --conns 16 --work-us 200 --timeline "$TL.workload.csv" > "$TL.workload.json" &
  BP=$!
  echo "unix,agent_cpu_ticks,agent_write_bytes,agent_rss_kb,sys_sectors_written,state,disk_queue,disk_util" > "$TL.agent.csv"
  trig_at=$(( $(date +%s) + 55 )); fired=0
  while kill -0 $BP 2>/dev/null; do
    now=$(date +%s)
    if [ $fired = 0 ] && [ "$now" -ge "$trig_at" ]; then
      curl -sf -XPOST "$API/api/trigger" -H "Content-Type: application/json" -d '{"note":"audit"}' > "$TL.trigger.json"; fired=1
    fi
    st=$(curl -sf "$API/api/status" | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; l=s.get("last_sample") or {}; print("%s,%s,%s" % (s["state"], l.get("disk_queue_depth",""), l.get("disk_util","")))')
    echo "$now,$(awk '{print $14+$15}' /proc/$AGENT/stat),$(awk '/^write_bytes/{print $2}' /proc/$AGENT/io),$(awk '/^VmRSS/{print $2}' /proc/$AGENT/status),$(disk_sectors),$st" >> "$TL.agent.csv"
    sleep 1
  done
  wait $BP
  sleep 20   # observe the tail of cooldown for late self-triggers
  curl -sf "$API/api/incidents" > "$TL.incidents.json"
  grep -E 'msg=trigger' "$OUT/agent.log" | tail -n 50 > "$TL.triggers.log"
  # does the bundle contain REWIND's own block I/O? (feedback check)
  for d in "$BDIR"/incident-*; do
    [ -d "$d" ] || continue
    for f in pre post; do
      zcat "$d/$f-events.jsonl.gz" | python3 -c '
import json,sys,collections
c=collections.Counter(); own=collections.Counter()
for l in sys.stdin:
    e=json.loads(l); c[e["type"]]+=1
    if e.get("comm","").startswith("rewind"): own[e["type"]]+=1
print(json.dumps({"phase":sys.argv[1],"events":dict(c),"rewind_own_events":dict(own)}))' "$f" >> "$TL.self_events.jsonl"
    done
  done
  du -sb "$BDIR" | awk '{print $1}' > "$TL.bundle_bytes"
  stop_agent
  log "  run $run done"
done
python3 "$ROOT/experiments/e_overhead_summarize.py" "$OUT" | tee "$OUT/summary.txt"
