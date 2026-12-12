#!/bin/bash
# Experiment G: can run-queue delay come from the kernel's sched_info at
# sched_switch alone (no wakeup hook, no per-task state)?
#   agreement  tls method vs sched_info method on the same switches, 4 loads
#   cost       switch throughput: none | si-only probe | rewind agent (tls), REPS reps
#              + bpf_stats ns/call of si-only
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PROBE="$ROOT/bin/siprobe"; REWIND="$ROOT/bin/rewind"; RWBENCH="$ROOT/bin/rwbench"
BPFTOOL=$(ls /usr/lib/linux-tools/*/bpftool 2>/dev/null | head -1)
OUT="$ROOT/results/g_schedinfo_probe"; rm -rf "$OUT"; mkdir -p "$OUT"
REPS=${REPS:-5}; T=${T:-10}; STATS_ORIG=$(cat /proc/sys/kernel/bpf_stats_enabled)
PID=""
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
cleanup() { [ -n "$PID" ] && kill -TERM "$PID" 2>/dev/null; wait 2>/dev/null; echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled; rm -rf /var/lib/rewind-g; }
trap cleanup EXIT
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }

log "agreement under 4 loads"
for load in idle http switch cpu_oversub; do
  case $load in
    idle) L="sleep $((T+2))";;
    http) L="$RWBENCH http --duration $((T+2))s --conns 32 --work-us 200";;
    switch) L="stress-ng --switch 4 --timeout $((T+2))s";;
    cpu_oversub) L="stress-ng --cpu 24 --timeout $((T+2))s";;
  esac
  $L >/dev/null 2>&1 &
  sleep 1
  "$PROBE" cmp --duration ${T}s | python3 -c 'import json,sys; j=json.load(sys.stdin); j["load"]=sys.argv[1]; print(json.dumps(j))' "$load" >> "$OUT/agreement.jsonl"
  wait
done

log "cost: switch throughput none | si_only | rewind(tls), $REPS reps"
echo "rep,cond,rate" > "$OUT/cost.csv"
sw() { stress-ng --switch 4 --timeout ${T}s --metrics --yaml "$OUT/sw.yaml" >/dev/null 2>&1
  python3 -c 'import sys,re; t=open(sys.argv[1]).read(); m=re.search(r"bogo-ops-per-second-real-time:\s*([0-9.]+)",t); print(m.group(1) if m else "nan")' "$OUT/sw.yaml"; }
for rep in $(seq 1 "$REPS"); do
  case $((rep % 3)) in 0) conds=(none si tls);; 1) conds=(si tls none);; 2) conds=(tls none si);; esac
  for c in "${conds[@]}"; do
    PID=""
    case $c in
      si) "$PROBE" si-only --duration 1000s >/dev/null 2>&1 & PID=$!; sleep 2;;
      tls) mkdir -p /var/lib/rewind-g; "$REWIND" agent --bundle-dir /var/lib/rewind-g --listen 127.0.0.1:9298 --no-auto-trigger --sched-backend tls >/dev/null 2>&1 & PID=$!; sleep 4;;
    esac
    r=$(sw)
    [ -n "$PID" ] && kill -TERM "$PID" 2>/dev/null && wait "$PID" 2>/dev/null; PID=""
    echo "$rep,$c,$r" >> "$OUT/cost.csv"; sleep 1
  done
  log "  rep $rep done"
done

log "bpf_stats: si_only under switch"
echo 1 > /proc/sys/kernel/bpf_stats_enabled
"$PROBE" si-only --duration 1000s >/dev/null 2>&1 & PID=$!; sleep 2
snap() { "$BPFTOOL" prog show -j | python3 -c 'import json,sys; print(json.dumps({p["name"]:[p.get("run_time_ns",0),p.get("run_cnt",0)] for p in json.load(sys.stdin) if p.get("name")=="si_only"}))'; }
b=$(snap); t0=$(date +%s.%N); sw >/dev/null; t1=$(date +%s.%N); a=$(snap)
kill -TERM $PID; wait $PID 2>/dev/null; PID=""
echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled
python3 - "$b" "$a" "$t0" "$t1" > "$OUT/kernel.json" <<'PY'
import json,sys
b,a,t0,t1=json.loads(sys.argv[1]),json.loads(sys.argv[2]),float(sys.argv[3]),float(sys.argv[4])
el=t1-t0; ns=a["si_only"][0]-b["si_only"][0]; c=a["si_only"][1]-b["si_only"][1]
print(json.dumps({"program":"si_only","calls_per_s":round(c/el),"ns_per_call":round(ns/c,1) if c else 0,"cores":round(ns/el/1e9,4)}))
PY

python3 - "$OUT" <<'PY' | tee "$OUT/summary.txt"
import csv,json,sys,statistics as st
out=sys.argv[1]
def q(h,p):
    n=sum(h); acc=0
    for i,c in enumerate(h):
        acc+=c
        if n and acc>=p*n: return 0 if i==0 else 2**(i-1)  # lower bound of log2(us) bucket
    return None
print("== agreement (same switches, both methods)")
for l in open(f"{out}/agreement.jsonl"):
    j=json.loads(l); a=j["acc"]; b=a["Both"] or 1
    print(f"{j['load']:11s} switches={a['Switches']:>9} both={a['Both']/max(a['Switches'],1)*100:5.1f}% only_tls={a['OnlyTls']} only_si={a['OnlySi']} neither={a['Neither']}"
          f" | agree(<=10us)={a['Agree']/b*100:5.1f}% si_less={a['SiLess']/b*100:5.2f}% si_more={a['SiMore']/b*100:5.2f}%"
          f" | mean tls {a['SumTlsNs']/b/1e3:.1f}us si {a['SumSiNs']/b/1e3:.1f}us"
          f" | p50 tls>={q(a['TlsLog2'],.5)} si>={q(a['SiLog2'],.5)} p99 tls>={q(a['TlsLog2'],.99)} si>={q(a['SiLog2'],.99)} us")
rows=list(csv.DictReader(open(f"{out}/cost.csv")))
print("== lru vs tls (agent backends) on the same switches")
for l in open(f"{out}/agreement.jsonl"):
    j=json.loads(l); a=j["acc"]; b=a["LtBoth"] or 1
    print(f"{j['load']:11s} both={a['LtBoth']} agree(<=1us)={a['LtAgree1us']/b*100:.3f}% mean|diff|={a['LtSumAbsdiffNs']/b:.0f}ns only_tls={a['LtOnlyTls']} only_lru={a['LtOnlyLru']}")
print("== cost: stress-ng --switch throughput (median [min-max])")
base=None
for c in ("none","si","tls"):
    v=[float(r["rate"]) for r in rows if r["cond"]==c and r["rate"]!="nan"]
    m=st.median(v); base=base or m
    print(f"{c:5s} {m:.0f} [{min(v):.0f}-{max(v):.0f}] ({(m/base-1)*100:+.1f}%)")
print("== kernel:", open(f"{out}/kernel.json").read().strip())
PY
