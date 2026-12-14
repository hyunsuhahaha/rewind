#!/bin/bash
# Experiment D — Observer overload.
# Normal policy is set to "record every sched event" with a small ring buffer,
# then context-switch load is ramped up. We verify: bounded memory, counted
# kernel loss, governor coarsening, collection continuing during snapshot.
EXP=d_observer_overload
source "$(dirname "$0")/lib.sh"
POL="$OUT/policy.json"
"$REWIND" agent --print-policy | python3 -c '
import json,sys
p=json.load(sys.stdin)
p["normal"].update(sched_threshold_us=0, sched_sample_1_in_n=1, block_threshold_us=0, block_sample_1_in_n=1)
p["incident"]["manual"].update(sched_threshold_us=0, sched_sample_1_in_n=1)
for r in p["trigger"]["rules"]: r["enabled"]=False
json.dump(p,open(sys.argv[1],"w"),indent=2)' "$POL"

start_agent --policy "$POL" --ringbuf-mb 1 --capture 15s --cooldown 5s
CLEANUP_HOOKS+=("pkill -f stress-ng")
echo "t,stage,workers,seen,emitted,lost,received,governor,state,rss_mb,alloc_mb,ring_mb,snap_mb,oldest_s" > "$OUT/timeseries.csv"
sample() { # stage workers
  curl -sf "$API/metrics" | python3 -c '
import sys,re
v={}
for l in sys.stdin:
    if l.startswith("#"): continue
    k,_,x=l.rpartition(" ")
    v[k]=float(x)
g=lambda k: v.get(k,0)
seen=sum(x for k,x in v.items() if k.startswith("rewind_kernel_events_seen_total"))
em=sum(x for k,x in v.items() if k.startswith("rewind_kernel_events_emitted_total"))
lost=sum(x for k,x in v.items() if k.startswith("rewind_kernel_events_lost_total"))
st=[k.split(chr(34))[1] for k,x in v.items() if k.startswith("rewind_recorder_state") and x==1]
R="rewind_"
cols=[sys.argv[1],sys.argv[2],sys.argv[3],"%.0f"%seen,"%.0f"%em,"%.0f"%lost,"%.0f"%g(R+"userspace_events_received_total"),"%.0f"%g(R+"governor_level"),st[0] if st else "",
  "%.1f"%(g(R+"agent_resident_memory_bytes")/2**20),"%.1f"%(g(R+"buffer_allocated_bytes")/2**20),"%.1f"%(g(R+"rolling_buffer_bytes")/2**20),"%.1f"%(g(R+"snapshot_buffer_bytes")/2**20),"%.1f"%g(R+"oldest_event_age_seconds")]
print(",".join(cols))' "$(date +%s)" "$1" "$2" >> "$OUT/timeseries.csv"
}
STAGES=(0 2 8 24 48)
for w in "${STAGES[@]}"; do
  log "stage: stress-ng --switch $w"
  [ "$w" -gt 0 ] && timeout 30 stress-ng --switch "$w" --timeout 20s >/dev/null 2>&1 &
  for _ in $(seq 1 10); do sample "s$w" "$w"; sleep 2; done
  if [ "$w" = 24 ]; then
    log "manual trigger under load (snapshot during flood)"
    curl -s -XPOST "$API/api/trigger" -H "Content-Type: application/json" -d '{"note":"overload snapshot test"}' >> "$OUT/run.log"; echo >> "$OUT/run.log"
  fi
  wait_jobs
done
for _ in $(seq 1 15); do sample "cooldown" 0; sleep 2; done
R=$(wait_incident 60) || { log "no incident persisted"; exit 1; }
log "incident: $R"
curl -sf "$API/api/status" | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; json.dump({"adaptations":s["recent_adaptations"],"rolling":s["rolling"],"map_memlock":s["bpf_map_memlock_bytes"]},open(sys.argv[1],"w"),indent=2)' "$OUT/status_end.json"
scrape_metrics metrics.prom
collect_bundle "${R%% *}"
column -s, -t "$OUT/timeseries.csv" | tee -a "$OUT/run.log"
