#!/bin/bash
# Experiment U calibration: in-kernel trigger thresholds vs false fires under
# stress-ng --switch (30 s) and fires under stress-ng --cpu 32 (8 s).
# Root, privileged container, --pid=host. bash experiments/u_calibrate.sh
go build -o /tmp/rw ./cmd/rewind
mono() { python3 -c 'import time;print(time.clock_gettime_ns(time.CLOCK_MONOTONIC))'; }
inc() { curl -s 127.0.0.1:9090/api/status | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; print(len(s.get("incidents") or []))'; }
for TH in 20000 50000 100000; do for CNT in 5 20; do
  B=$(mktemp -d)
  /tmp/rw agent --bundle-dir $B --listen 127.0.0.1:9090 --no-auto-trigger --keyframes=false --seal=false --capture 5s --cooldown 1s \
    --history kernel --history-record full --kernel-ring-mb 32 --kernel-trigger-sched-us $TH --kernel-trigger-count $CNT --kernel-trigger-window 100ms > /tmp/agent.log 2>&1 &
  A=$!; sleep 3
  stress-ng --switch 8 -t 40s >/dev/null 2>&1 & S=$!
  sleep 30; FP=$(inc)
  T0=$(mono); stress-ng --cpu 32 -t 8s >/dev/null 2>&1 & C=$!
  sleep 8; wait $C; sleep 2
  N=$(inc)
  FT=$(grep -h '"ts_mono_ns"' $B/incident-*/trigger.json 2>/dev/null | head -0)
  D=$(python3 - "$B" "$T0" <<'PY'
import json,glob,sys
b,t0=sys.argv[1],int(sys.argv[2]); out=[]
for d in sorted(glob.glob(b+"/incident-*")):
    try: t=json.load(open(d+"/manifest.json"))["trigger"]
    except Exception: continue
    out.append("%.2f"%((t["ts_mono_ns"]-t0)/1e9))
print(",".join(out))
PY
)
  echo "th=${TH}us count=$CNT  fires_under_switch_30s=$FP  total=$N  fire_times_rel_overload_start=[$D]"
  kill $S 2>/dev/null; wait $S 2>/dev/null; kill $A; wait $A 2>/dev/null; rm -rf $B
done; done
