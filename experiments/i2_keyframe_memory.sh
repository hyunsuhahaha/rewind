#!/usr/bin/env bash
# Experiment I2: keyframe history in memory - every keyframe in full (before)
# vs only the oldest in full + row-level deltas (after). Same node shape as I:
# +2500 sleeping processes, +5000 idle loopback connections, plus churn
# (~200 short-lived connections/s, 4 busy CPU workers) so deltas are not empty.
set -u
cd "$(dirname "$0")/.."
OUT=results/i2_keyframe_memory; mkdir -p "$OUT"; : > "$OUT/agent.jsonl"; : > "$OUT/run.log"
REPS=${REPS:-3}; DUR=${DUR:-60}; WARM=${WARM:-10}; PROCS=${PROCS:-2500}; CONNS=${CONNS:-5000}
BDIR=/var/lib/rewind-i2
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
GEN=""; AGENT=""
cleanup() {
  [ -n "$AGENT" ] && kill -TERM "$AGENT" 2>/dev/null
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
c=socket.socket(); c.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1); c.bind(("127.0.0.1",0)); c.listen(1024); cp=c.getsockname()[1]
def acc2():
    while True:
        x,_=c.accept(); x.close()
threading.Thread(target=acc2,daemon=True).start()
print("ready",flush=True)
while True:
    t0=time.time()
    for _ in range(20):
        try: socket.create_connection(("127.0.0.1",cp)).close()
        except OSError: pass
    time.sleep(max(0,0.1-(time.time()-t0)))
PY
GEN="$GEN $!"
stress-ng --cpu 4 --timeout 3600s >/dev/null 2>&1 & GEN="$GEN $!"
for _ in $(seq 120); do grep -q ready "$OUT/conn.ready" && break; sleep 0.5; done
log "node: $(ls -d /proc/[0-9]* | wc -l) processes, $(ss -tan | tail -n +2 | wc -l) tcp sockets"
cpu_of() { awk '{print $14+$15}' /proc/$1/stat 2>/dev/null; }
run_agent() { # every memdelta rep
  rm -rf "$BDIR"
  ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:9495 --no-auto-trigger --keyframe-every "$1" --keyframe-mem-delta="$2" >"$OUT/agent.log" 2>&1 &
  AGENT=$!
  sleep "$WARM"
  local c0 c1 rss_max=0 r
  c0=$(cpu_of $AGENT)
  for _ in $(seq "$DUR"); do r=$(awk '/VmRSS/{print $2}' /proc/$AGENT/status); [ "$r" -gt "$rss_max" ] && rss_max=$r; sleep 1; done
  c1=$(cpu_of $AGENT)
  local st; st=$(curl -s 127.0.0.1:9495/api/status | python3 -c 'import json,sys; k=json.load(sys.stdin)["status"]["keyframes"]; print(json.dumps(k))')
  kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""
  python3 -c "import json; print(json.dumps({'every':$1,'mem_delta':'$2'=='true','rep':$3,'cores':round(($c1-$c0)/100/$DUR,4),'rss_max_kb':$rss_max,'kf':json.loads('''$st''')}))" >> "$OUT/agent.jsonl"
  log "  every$1 mem_delta=$2 rep $3: cores=$(python3 -c "print(round(($c1-$c0)/100/$DUR,4))") rss_max=${rss_max}kB"
}
for rep in $(seq "$REPS"); do
  for cfg in "1 false" "1 true" "2 false" "2 true"; do run_agent $cfg "$rep"; done
done
python3 - "$OUT" <<'PY' | tee "$OUT/summary.txt"
import json,sys,statistics as st
rows=[json.loads(l) for l in open(sys.argv[1]+"/agent.jsonl")]
print("== keyframe history in memory: full vs delta (median [min-max] over reps)")
for every in (1,2):
    for md in (False,True):
        v=[r for r in rows if r["every"]==every and r["mem_delta"]==md]
        if not v: continue
        c=[r["cores"] for r in v]; m=[r["rss_max_kb"]/1024 for r in v]
        s=v[-1]["kf"]["store"]; hist=s["oldest_age_ns"]/1e9
        print(f"every {every}s {'delta' if md else 'full '}: cores {st.median(c):.4f} [{min(c):.4f}-{max(c):.4f}]  rss max {st.median(m):.0f} MB [{min(m):.0f}-{max(m):.0f}]  store {s['bytes']/2**20:.1f} MB (+{s.get('current_bytes',0)/2**20:.1f} current)  keyframes {s['keyframes']} = {hist:.0f} s of history  evicted {s['evicted']}")
PY
