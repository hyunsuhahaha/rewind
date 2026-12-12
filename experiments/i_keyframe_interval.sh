#!/usr/bin/env bash
# Experiment I: how often to take keyframes, and how to store them.
#  A. agent CPU/RSS: keyframes off (sampler walks /proc every 2 s, the old
#     behaviour) vs iterator keyframes every 1 / 2 / 5 s.
#  B. storage: in-memory structs vs full JSON vs row-level delta JSON (gzip),
#     on a static node and with churn (short-lived connections + busy CPUs).
# Node shape: +2500 sleeping processes, +5000 idle loopback connections.
set -u
cd "$(dirname "$0")/.."
OUT=results/i_keyframe_interval; mkdir -p "$OUT"; : > "$OUT/agent.jsonl"; : > "$OUT/encode.jsonl"; : > "$OUT/run.log"
REPS=${REPS:-3}; DUR=${DUR:-40}; WARM=${WARM:-10}; PROCS=${PROCS:-2500}; CONNS=${CONNS:-5000}
BDIR=/var/lib/rewind-i
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
GEN=""; AGENT=""; CHURN=""; STRESS=""
cleanup() {
  for p in $AGENT; do kill -TERM "$p" 2>/dev/null; done
  [ -n "$CHURN" ] && kill "$CHURN" 2>/dev/null; [ -n "$STRESS" ] && kill "$STRESS" 2>/dev/null
  [ -n "$GEN" ] && kill $GEN 2>/dev/null
  wait 2>/dev/null; rm -rf "$BDIR"
}
trap cleanup EXIT
ulimit -n 65536
for i in $(seq "$PROCS"); do sleep 3600 & GEN="$GEN $!"; done
python3 - "$CONNS" > "$OUT/conn.ready" <<'PY' &
import socket,sys,threading,time
n=int(sys.argv[1]); srv=socket.socket(); srv.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
srv.bind(("127.0.0.1",0)); srv.listen(4096); port=srv.getsockname()[1]; acc=[]
t=threading.Thread(target=lambda:[acc.append(srv.accept()[0]) for _ in range(n)]); t.start()
cl=[socket.create_connection(("127.0.0.1",port)) for _ in range(n)]; t.join()
print("ready",flush=True); time.sleep(3600)
PY
GEN="$GEN $!"
for _ in $(seq 120); do grep -q ready "$OUT/conn.ready" && break; sleep 0.5; done
log "node: $(ls -d /proc/[0-9]* | wc -l) processes, $(ss -tan | tail -n +2 | wc -l) tcp sockets"

cpu_of() { awk '{print $14+$15}' /proc/$1/stat 2>/dev/null; }
rss_of() { awk '/VmRSS/{print $2}' /proc/$1/status 2>/dev/null; }
run_agent() { # cond rep
  local cond=$1 rep=$2 args
  case $cond in
    off) args="--keyframes=false";;
    every1) args="--keyframe-every 1";;
    every2) args="--keyframe-every 2";;
    every5) args="--keyframe-every 5";;
  esac
  rm -rf "$BDIR"
  ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:9497 --no-auto-trigger $args >"$OUT/agent.log" 2>&1 &
  AGENT=$!
  sleep "$WARM"
  local c0 c1; c0=$(cpu_of $AGENT); sleep "$DUR"; c1=$(cpu_of $AGENT)
  local rss; rss=$(rss_of $AGENT)
  local kf; kf=$(curl -s 127.0.0.1:9497/api/status | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; k=s.get("keyframes") or {}; print(json.dumps({"taken":k.get("taken"),"store":k.get("store"),"last":k.get("last")}))')
  kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""
  python3 -c "import json; print(json.dumps({'cond':'$cond','rep':$rep,'cores':round(($c1-$c0)/100/$DUR,4),'rss_kb':$rss,'kf':json.loads('''$kf''')}))" >> "$OUT/agent.jsonl"
  log "  $cond rep $rep: cores=$(python3 -c "print(round(($c1-$c0)/100/$DUR,4))") rss=${rss}kB"
}
log "A. agent cost per keyframe interval ($REPS reps x ${DUR}s)"
for rep in $(seq "$REPS"); do
  conds="off every1 every2 every5"; [ $((rep % 2)) -eq 0 ] && conds="every5 every2 every1 off"
  for c in $conds; do run_agent "$c" "$rep"; done
done

log "B. storage encoding (30 keyframes at 1 s)"
./bin/snapbench -encode 30 -interval 1s -label static >> "$OUT/encode.jsonl"
PORT_FILE=$OUT/churn.port
python3 - <<'PY' &
import socket,threading,time
srv=socket.socket(); srv.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1); srv.bind(("127.0.0.1",0)); srv.listen(1024)
port=srv.getsockname()[1]
def acc():
    while True:
        c,_=srv.accept(); c.close()
threading.Thread(target=acc,daemon=True).start()
while True:  # ~200 short-lived connections per second
    t=time.time()
    for _ in range(20):
        try: socket.create_connection(("127.0.0.1",port)).close()
        except OSError: pass
    time.sleep(max(0,0.1-(time.time()-t)))
PY
CHURN=$!
stress-ng --cpu 4 --timeout 3600s >/dev/null 2>&1 & STRESS=$!
sleep 3
./bin/snapbench -encode 30 -interval 1s -label churn >> "$OUT/encode.jsonl"
python3 experiments/i_summarize.py "$OUT" | tee "$OUT/summary.txt"
