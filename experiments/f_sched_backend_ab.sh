#!/bin/bash
# Experiment F: scheduler-hook backend A/B (lru hash vs task local storage).
#   cost        workload rate/p99 under none | lru | tls, interleaved, REPS reps
#   kernel      in-kernel eBPF ns/call and cores per backend (bpf_stats)
#   correctness both backends must report the same run-queue delay distribution
#               for the same load (seen events/s, p50/p99 of the histogram)
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REWIND="$ROOT/bin/rewind"; RWBENCH="$ROOT/bin/rwbench"
BPFTOOL=$(ls /usr/lib/linux-tools/*/bpftool 2>/dev/null | head -1)
OUT="$ROOT/results/f_sched_backend_ab"; rm -rf "$OUT"; mkdir -p "$OUT"
REPS=${REPS:-5}; T=${T:-10}
PORT=9297; API="http://127.0.0.1:$PORT"; BDIR=/var/lib/rewind-ab
AGENT=""; STATS_ORIG=$(cat /proc/sys/kernel/bpf_stats_enabled)
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
cleanup() { [ -n "$AGENT" ] && kill -INT "$AGENT" 2>/dev/null && wait "$AGENT" 2>/dev/null; echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled; rm -rf "$BDIR"; }
trap cleanup EXIT
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }

start_agent() { # backend
  rm -rf "$BDIR"; mkdir -p "$BDIR"
  "$REWIND" agent --bundle-dir "$BDIR" --listen "127.0.0.1:$PORT" --no-auto-trigger --sched-backend "$1" >>"$OUT/agent.log" 2>&1 &
  AGENT=$!
  for _ in $(seq 1 50); do curl -sf "$API/api/status" >/dev/null && break; sleep 0.2; done
  got=$(curl -sf "$API/api/status" | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"]["sched_backend"])')
  [ "$got" = "$1" ] || { log "backend mismatch: wanted $1 got $got"; exit 1; }
  sleep 3
}
stop_agent() { [ -n "$AGENT" ] && kill -INT "$AGENT" 2>/dev/null && wait "$AGENT" 2>/dev/null; AGENT=""; }
wl_switch() { stress-ng --switch 4 --timeout ${T}s --metrics --yaml "$OUT/sw.yaml" >/dev/null 2>&1
  python3 -c 'import sys,re; t=open(sys.argv[1]).read(); m=re.search(r"bogo-ops-per-second-real-time:\s*([0-9.]+)",t); print("%s,," % (m.group(1) if m else "nan"))' "$OUT/sw.yaml"; }
wl_http() { "$RWBENCH" http --duration ${T}s --conns 32 --work-us 200 | python3 -c 'import json,sys; j=json.load(sys.stdin); print("%.1f,%.0f,%.0f" % (j["throughput_per_s"], j["p50_us"], j["p99_us"]))'; }
# what the agent measured during the run: sched seen/s and histogram p50/p99 (median over samples)
agent_view() { curl -sf "$API/api/samples?last=$((T-1))" | python3 -c '
import json,sys,statistics as st
s=json.load(sys.stdin) or [{}]
f=lambda g: st.median([g(x) for x in s]) if s else 0
print("%.0f,%.0f,%.0f" % (f(lambda x: x["kernel_sources"]["sched"]["seen"]/max(x["interval_s"],1e-3)), f(lambda x: x["sched_delay"]["p50_le_us"]), f(lambda x: x["sched_delay"]["p99_le_us"])))'; }

log "cost: $REPS reps x {switch,http} x {none,lru,tls}"
echo "rep,workload,cond,rate,p50_us,p99_us,agent_cpu,sched_seen_per_s,agent_p50_le_us,agent_p99_le_us" > "$OUT/cost.csv"
for rep in $(seq 1 "$REPS"); do
  for wl in switch http; do
    # rotate order each rep to spread drift across conditions
    case $((rep % 3)) in 0) conds=(none lru tls);; 1) conds=(lru tls none);; 2) conds=(tls none lru);; esac
    for cond in "${conds[@]}"; do
      [ "$cond" != none ] && start_agent "$cond"
      c0=0; [ -n "$AGENT" ] && c0=$(awk '{print $14+$15}' /proc/$AGENT/stat); t0=$(date +%s.%N)
      res=$(wl_$wl)
      cpu=0; view=",,"
      if [ -n "$AGENT" ]; then
        cpu=$(echo "($(awk '{print $14+$15}' /proc/$AGENT/stat) - $c0)/100/($(date +%s.%N)-$t0)" | bc -l)
        view=$(agent_view)
      fi
      stop_agent
      printf "%s,%s,%s,%s,%.4f,%s\n" "$rep" "$wl" "$cond" "$res" "$cpu" "$view" >> "$OUT/cost.csv"
      sleep 1
    done
  done
  log "  rep $rep done"
done

log "kernel: bpf_stats per backend"
progs() { "$BPFTOOL" prog show -j | python3 -c '
import json,sys
out={}
for p in json.load(sys.stdin):
    if p.get("name","").startswith("rw_"): out[p["name"]]=[p.get("run_time_ns",0),p.get("run_cnt",0)]
print(json.dumps(out))'; }
echo 1 > /proc/sys/kernel/bpf_stats_enabled
for be in lru tls; do
  start_agent "$be"
  for wl in switch http; do
    b=$(progs); t0=$(date +%s.%N); wl_$wl >/dev/null; t1=$(date +%s.%N); a=$(progs)
    python3 - "$be" "$wl" "$b" "$a" "$t0" "$t1" "$(nproc)" >> "$OUT/kernel.jsonl" <<'PY'
import json,sys
be,wl,b,a,t0,t1,ncpu=sys.argv[1],sys.argv[2],json.loads(sys.argv[3]),json.loads(sys.argv[4]),float(sys.argv[5]),float(sys.argv[6]),int(sys.argv[7])
el=t1-t0; rows={}; tn=tc=0
for k,(ns,cnt) in a.items():
    dns,dc=ns-b.get(k,[0,0])[0],cnt-b.get(k,[0,0])[1]; tn+=dns; tc+=dc
    if dc: rows[k]={"calls_per_s":round(dc/el),"ns_per_call":round(dns/dc,1),"cores":round(dns/el/1e9,4)}
print(json.dumps({"backend":be,"workload":wl,"total_cores":round(tn/el/1e9,4),"share_of_node_pct":round(tn/el/1e9/ncpu*100,3),
  "calls_per_s":round(tc/el),"mean_ns_per_call":round(tn/tc,1) if tc else 0,"programs":rows}))
PY
  done
  stop_agent
done
echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled

python3 - "$OUT" <<'PY' | tee "$OUT/summary.txt"
import csv,json,sys,statistics as st
out=sys.argv[1]; rows=list(csv.DictReader(open(f"{out}/cost.csv")))
S={"cost":{},"kernel":[json.loads(l) for l in open(f"{out}/kernel.jsonl")]}
print("== cost (median [min-max]; change vs none)")
for wl in ("switch","http"):
    S["cost"][wl]={}
    base=None
    for c in ("none","lru","tls"):
        r=[x for x in rows if x["workload"]==wl and x["cond"]==c]
        g=lambda k: [float(x[k]) for x in r if x[k] not in ("","nan")]
        rate=g("rate"); p99=g("p99_us"); cpu=g("agent_cpu")
        d={"rate":[st.median(rate),min(rate),max(rate)] if rate else None,"p99_us":st.median(p99) if p99 else None,
           "agent_cpu":st.median(cpu) if cpu else None,
           "agent_sched_seen_per_s":st.median(g("sched_seen_per_s")) if g("sched_seen_per_s") else None,
           "agent_p50_le_us":st.median(g("agent_p50_le_us")) if g("agent_p50_le_us") else None,
           "agent_p99_le_us":st.median(g("agent_p99_le_us")) if g("agent_p99_le_us") else None}
        if c=="none": base=d
        d["rate_change_pct"]=round((d["rate"][0]/base["rate"][0]-1)*100,2) if base and d["rate"] else None
        S["cost"][wl][c]=d
        print(f"{wl:6s} {c:4s} rate {d['rate'][0]:.0f} [{d['rate'][1]:.0f}-{d['rate'][2]:.0f}] ({d['rate_change_pct']}%)"
              + (f" p99 {d['p99_us']:.0f}us" if d['p99_us'] else "")
              + (f" agent_cpu {d['agent_cpu']:.3f} | agent saw {d['agent_sched_seen_per_s']:.0f} waits/s p50<={d['agent_p50_le_us']:.0f} p99<={d['agent_p99_le_us']:.0f}us" if c!="none" else ""))
print("== kernel (bpf_stats)")
for k in S["kernel"]:
    print(f"{k['backend']:4s} {k['workload']:6s} {k['calls_per_s']:>8}/s mean {k['mean_ns_per_call']:>7} ns/call = {k['total_cores']} cores ({k['share_of_node_pct']}% node)")
    for n,v in sorted(k["programs"].items(), key=lambda kv:-kv[1]["cores"])[:3]:
        print(f"           {n:22s} {v['calls_per_s']:>8}/s {v['ns_per_call']:>7} ns {v['cores']} cores")
json.dump(S,open(f"{out}/summary.json","w"),indent=2)
PY
