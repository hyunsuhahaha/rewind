#!/usr/bin/env bash
# Experiment P2: what does walking every network namespace cost per keyframe?
#
# N pod-like namespaces (0, 30, 110 = the kubelet's default max-pods), each
# with a "pause" holder and a small service: one listener, 8 established
# connections (16 sockets). The agent runs as shipped with the automatic
# trigger off, once walking every netns and once with
# --keyframe-host-netns-only (the behaviour before per-netns collection),
# and once with only the Helm chart's capabilities (setns denied: every pod
# netns is read through /proc/<pid>/net instead).
# Per run: 60 s; keyframe wall time from /api/status every 2 s, agent CPU
# from /proc/<pid>/stat over the same 60 s.
set -u
cd "$(dirname "$0")/.."
OUT=${OUT:-results/p2_netns_cost}; mkdir -p "$OUT"; : > "$OUT/runs.jsonl"; : > "$OUT/run.log"
BDIR=/var/lib/rewind-p2; PORT=9496; SCR=/var/tmp/rewind-p2; mkdir -p "$SCR"
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
ln -sf "$(command -v sleep)" "$SCR/pause"
PIDS=""
mkpods() { # n
  for i in $(seq 1 "$1"); do
    ip netns add rwp2-$i; ip -n rwp2-$i link set lo up
    ip netns exec rwp2-$i "$SCR/pause" infinity & PIDS="$PIDS $!"
    ip netns exec rwp2-$i python3 -c '
import socket, time
l = socket.socket(); l.bind(("127.0.0.1", 8080)); l.listen(64)
c = [socket.create_connection(("127.0.0.1", 8080)) for _ in range(8)]
a = [l.accept()[0] for _ in range(8)]
time.sleep(100000)' & PIDS="$PIDS $!"
  done
  sleep 2
}
rmpods() {
  for p in $PIDS; do kill -KILL "$p" 2>/dev/null; done; for p in $PIDS; do wait "$p" 2>/dev/null; done; PIDS=""
  for ns in $(ip netns list | awk '/^rwp2-/{print $1}'); do ip netns del "$ns"; done
}
AGENT=""
trap 'rmpods; [ -n "$AGENT" ] && kill $AGENT 2>/dev/null; rm -rf "$SCR" "$BDIR"' EXIT
ticks() { awk '{print $14+$15}' /proc/$1/stat; }
HZ=$(getconf CLK_TCK)
C=",+bpf,+perfmon,+sys_resource"
CHART_CAPS="setpriv --inh-caps=-all$C --ambient-caps=-all$C --bounding-set=-all$C"
for n in 0 30 110; do
  mkpods "$n"
  for mode in setns chart-caps host-only; do
    args=""; pre=""
    [ "$mode" = host-only ] && args=--keyframe-host-netns-only
    [ "$mode" = chart-caps ] && pre="$CHART_CAPS"
    rm -rf "$BDIR"
    $pre ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:$PORT --no-auto-trigger $args >"$OUT/agent-$n-$mode.log" 2>&1 &
    AGENT=$!
    for _ in $(seq 60); do curl -sf 127.0.0.1:$PORT/api/status >/dev/null && break; sleep 0.5; done
    sleep 10   # warm-up: first keyframes, baselines
    t0=$(ticks $AGENT); w0=$(date +%s%N)
    : > "$SCR/kf"
    for _ in $(seq 30); do
      curl -s 127.0.0.1:$PORT/api/status | python3 -c 'import json,sys; k=json.load(sys.stdin)["status"]["keyframes"]; print(json.dumps({"last":k.get("last"),"netns":k.get("netns")}))' >> "$SCR/kf"
      sleep 2
    done
    t1=$(ticks $AGENT); w1=$(date +%s%N)
    kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""
    python3 - "$SCR/kf" "$n" "$mode" "$((t1 - t0))" "$HZ" "$((w1 - w0))" >> "$OUT/runs.jsonl" <<'PY'
import json, sys, statistics as st
f, n, mode, ticks, hz, wall = sys.argv[1:]
rows = [json.loads(l) for l in open(f) if l.strip()]
walls = [r["last"]["wall_us"] for r in rows if r.get("last")]
socks = [r["last"]["sockets"] for r in rows if r.get("last")]
ns = rows[-1].get("netns") or {}
print(json.dumps({"pods": int(n), "mode": mode, "keyframe_wall_us_median": st.median(walls), "keyframe_wall_us_max": max(walls),
                  "sockets_median": st.median(socks), "netns": ns,
                  "agent_cpu_cores": round(int(ticks) / int(hz) / (int(wall) / 1e9), 4)}))
PY
    log "$(tail -1 "$OUT/runs.jsonl")"
  done
  rmpods
done
python3 - "$OUT/runs.jsonl" > "$OUT/summary.txt" <<'PY'
import json, sys
rows = [json.loads(l) for l in open(sys.argv[1])]
print(f"{'pods':>5} {'mode':10} {'sockets':>8} {'keyframe wall p50':>18} {'max':>8} {'agent cpu (cores)':>18}  netns walk")
for r in rows:
    print(f"{r['pods']:>5} {r['mode']:10} {r['sockets_median']:>8} {r['keyframe_wall_us_median']:>15} us {r['keyframe_wall_us_max']:>8} {r['agent_cpu_cores']:>18}  {r['netns']}")
PY
cat "$OUT/summary.txt"
