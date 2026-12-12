#!/bin/bash
# Shared harness for REWIND experiments. Source from an experiment script.
# Every experiment: isolated resources, hard time limits, cleanup on exit.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REWIND="$ROOT/bin/rewind"
RWBENCH="$ROOT/bin/rwbench"
PORT="${PORT:-9290}"
API="http://127.0.0.1:$PORT"
EXP="${EXP:?EXP must be set}"
OUT="$ROOT/results/$EXP"
BDIR="/var/lib/rewind-exp/$EXP"
AGENT_PID=""
CLEANUP_HOOKS=()

[ "$(id -u)" = 0 ] || { echo "run as root (eBPF)"; exit 1; }
mkdir -p "$OUT"
rm -rf "$BDIR" && mkdir -p "$BDIR"

log() { echo "[$(date +%H:%M:%S)] $*" | tee -a "$OUT/run.log"; }

on_exit() {
  for h in "${CLEANUP_HOOKS[@]}"; do eval "$h" >/dev/null 2>&1 || true; done
  if [ -n "$AGENT_PID" ] && kill -0 "$AGENT_PID" 2>/dev/null; then
    # always keep the live evidence of how the trigger engine saw the run
    curl -sf "$API/api/samples?last=900" > "$OUT/live_samples.json" || true
    curl -sf "$API/api/status" | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; json.dump({"trigger_rules":s["trigger_rules"],"incidents":s["incidents"],"trigger_counts":s["trigger_counts"],"adaptations":s["recent_adaptations"]},open(sys.argv[1],"w"),indent=2)' "$OUT/live_status.json" || true
    kill -INT "$AGENT_PID"; wait "$AGENT_PID" 2>/dev/null
  fi
}
trap on_exit EXIT
trap 'exit 130' INT TERM

start_agent() { # extra agent flags...
  "$REWIND" agent --bundle-dir "$BDIR" --listen "127.0.0.1:$PORT" "$@" >"$OUT/agent.log" 2>&1 &
  AGENT_PID=$!
  for _ in $(seq 1 50); do curl -sf "$API/api/status" >/dev/null && return 0; sleep 0.2; done
  log "agent failed to start"; cat "$OUT/agent.log"; exit 1
}

status_field() { curl -sf "$API/api/status" | python3 -c "import json,sys; s=json.load(sys.stdin)['status']; print(eval(sys.argv[1]))" "$1"; }

# wait until an incident that was TRIGGERED AFTER the injection time reaches a
# final state; prints "<id> <state> <detect_latency_s>". Incidents triggered
# before the injection are logged as false positives (they are not scored).
wait_incident() { # timeout_s injected_at_unix
  local deadline=$((SECONDS + $1)) since=${2:-0}
  while [ $SECONDS -lt $deadline ]; do
    local st
    st=$(curl -sf "$API/api/status" | python3 -c '
import json,sys,datetime
since=float(sys.argv[1]); out=sys.argv[2]
s=json.load(sys.stdin)["status"]
def ts(i): return datetime.datetime.fromisoformat(i["trigger_wall"].replace("Z","+00:00")).timestamp()
inc=s.get("incidents") or []
fp=[{"id":i["id"],"trigger":i["trigger_type"],"trigger_wall":i["trigger_wall"]} for i in inc if ts(i)<since]
json.dump(fp,open(out,"w"),indent=2)
ok=[i for i in inc if ts(i)>=since and i["state"] in ("persisted","failed","skipped_low_disk")]
last=ok[-1] if ok else None
print("%s %s %.1f" % (last["id"], last["state"], ts(last)-since) if last else "")' "$since" "$OUT/pre_injection_incidents.json" 2>/dev/null)
    if [ -n "$st" ]; then echo "$st"; return 0; fi
    sleep 1
  done
  return 1
}

# wait for background jobs except the agent
wait_jobs() {
  local p
  for p in $(jobs -p); do [ "$p" = "$AGENT_PID" ] || wait "$p" 2>/dev/null; done
}

scrape_metrics() { curl -sf "$API/metrics" | grep '^rewind_' > "$OUT/$1"; }

collect_bundle() { # id
  local id=$1 dir="$BDIR/incident-$1"
  [ -d "$dir" ] || dir="$BDIR/incident-$1.incomplete"
  mkdir -p "$ROOT/results/bundles"
  rm -rf "$ROOT/results/bundles/$(basename "$dir")"
  cp -r "$dir" "$ROOT/results/bundles/"
  "$REWIND" verify "$dir" > "$OUT/verify.json"; echo "verify_exit=$?" >> "$OUT/run.log"
  python3 - "$dir" "$OUT" <<'PY'
import json,sys,os
d,out=sys.argv[1],sys.argv[2]
m=json.load(open(os.path.join(d,"manifest.json")))
a=json.load(open(os.path.join(d,"analysis.json")))
v=json.load(open(os.path.join(out,"verify.json")))
s={"incident_id":m["incident_id"],"status":m["status"],"trigger":{k:m["trigger"][k] for k in ("type","signal","observed","threshold","ts_wall")},
   "scope":m["trigger"]["scope"],"pre_seconds":m["observation"]["pre"]["seconds"],"pre_events":m["observation"]["pre"]["events"],
   "post_seconds":m["observation"]["post"]["seconds"],"post_events":m["observation"]["post"]["events"],"end_reason":m["observation"]["capture_end_reason"],
   "kernel_lost":m["loss"]["kernel_ringbuf_lost"],"userspace_dropped":m["loss"]["userspace_dropped"],
   "verdict":a["verdict"],"summary":a["summary"],
   "candidates":[{"id":c["id"],"verdict":c["verdict"],"score":c["score"]} for c in a["candidates"]],
   "verify_ok":v["ok"],"related_signals":len(m["related_signals"]),
   "bundle_bytes":sum(f["bytes"] for f in m["files"])}
json.dump(s,open(os.path.join(out,"summary.json"),"w"),indent=2)
print(json.dumps(s,indent=2))
PY
}
