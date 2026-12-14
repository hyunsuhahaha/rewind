#!/usr/bin/env bash
# Experiment J: does keyframe + tcp_state events reconstruct the socket table
# at an arbitrary instant? Ground truth comes from an independent iterator
# reader sampling at random times; the agent's bundle is scored against it.
# Workload (loopback only): 1000 long-lived connections, ~200 short-lived
# connections/s, and a CLOSE_WAIT leak (~10/s, server closes, client never does).
set -u
cd "$(dirname "$0")/.."
OUT=results/j_recon_accuracy; mkdir -p "$OUT"; : > "$OUT/eval.jsonl"; : > "$OUT/run.log"
REPS=${REPS:-2}; INTERVALS=${INTERVALS:-"2 5"}; RUN=${RUN:-70}
BDIR=/var/lib/rewind-j
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
PIDS=""; AGENT=""; TRUTH=""
cleanup() {
  [ -n "$TRUTH" ] && kill -TERM "$TRUTH" 2>/dev/null
  [ -n "$AGENT" ] && kill -TERM "$AGENT" 2>/dev/null
  [ -n "$PIDS" ] && kill $PIDS 2>/dev/null
  wait 2>/dev/null
}
trap 'cleanup; rm -rf "$BDIR"' EXIT
ulimit -n 65536
workload() {
python3 - <<'PY' &
import socket,threading,time
def server(close_after):
    s=socket.socket(); s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1); s.bind(("127.0.0.1",0)); s.listen(4096)
    def loop():
        held=[]
        while True:
            c,_=s.accept()
            if close_after: c.close()
            else: held.append(c)
    threading.Thread(target=loop,daemon=True).start()
    return s.getsockname()[1]
hold=server(False); churn=server(True); leak=server(True)
longc=[socket.create_connection(("127.0.0.1",hold)) for _ in range(1000)]
leaked=[]
def leaker():
    while len(leaked)<2000:
        leaked.append(socket.create_connection(("127.0.0.1",leak))); time.sleep(0.1)
threading.Thread(target=leaker,daemon=True).start()
while True:
    t=time.time()
    for _ in range(20):
        try: socket.create_connection(("127.0.0.1",churn)).close()
        except OSError: pass
    time.sleep(max(0,0.1-(time.time()-t)))
PY
PIDS="$PIDS $!"
}
for iv in $INTERVALS; do
  for rep in $(seq "$REPS"); do
    rm -rf "$BDIR"
    ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:9496 --no-auto-trigger --keyframe-every "$iv" --capture 10s --cooldown 5s >"$OUT/agent.log" 2>&1 &
    AGENT=$!; sleep 3
    workload
    ./bin/snapbench -truth "$OUT/truth-$iv-$rep.jsonl" & TRUTH=$!
    sleep "$RUN"
    curl -s -XPOST 127.0.0.1:9496/api/trigger -H "Content-Type: application/json" -d '{"note":"exp J"}' >/dev/null
    sleep 13
    kill -TERM "$TRUTH"; wait "$TRUTH" 2>/dev/null; TRUTH=""
    for _ in $(seq 30); do ls "$BDIR"/incident-*/state-summary.json >/dev/null 2>&1 && break; sleep 1; done
    d=$(ls -d "$BDIR"/incident-* | head -1)
    cp "$d/state-summary.json" "$OUT/state-summary-$iv-$rep.json"
    python3 -c "import json;m=json.load(open('$d/manifest.json'));print(json.dumps({'loss':m['loss'],'pre':m['observation']['pre']}))" > "$OUT/manifest-$iv-$rep.json"
    ./bin/snapbench -eval "$d" -truth-file "$OUT/truth-$iv-$rep.jsonl" -label "every${iv}s,rep$rep" >> "$OUT/eval.jsonl"
    gzip -f "$OUT/truth-$iv-$rep.jsonl"   # ~25 MB each; gunzip -k to re-score
    log "interval ${iv}s rep $rep: $(tail -1 "$OUT/eval.jsonl" | python3 -c 'import json,sys; e=json.load(sys.stdin); print({k:e[k] for k in ["points","tcp_state_events","keyframe_only_median","keyframe_only_min","with_events_median","with_events_min"]})')"
    cleanup; PIDS=""; AGENT=""
    sleep 65   # let TIME_WAIT sockets of the previous run expire
  done
done
python3 experiments/j_summarize.py "$OUT" | tee "$OUT/summary.txt"
