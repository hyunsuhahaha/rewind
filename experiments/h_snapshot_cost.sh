#!/usr/bin/env bash
# Experiment H: cost of one state keyframe per collection method.
#   tasks:   procfs (/proc/<pid>/stat per process)  vs  BPF iter/task
#   sockets: procfs (/proc/net/tcp{,6})  vs  netlink sock_diag  vs  BPF iter/tcp
# Scale: number of processes / TCP connections. Load: idle vs CPU saturated
# (stress-ng --cpu = 2x vCPUs), i.e. the condition an incident trigger fires in.
# All load is synthetic and local (sleep processes, loopback connections).
set -u
cd "$(dirname "$0")/.."
OUT=results/h_snapshot_cost; mkdir -p "$OUT"; : > "$OUT/runs.jsonl"
REPS=${REPS:-3}; N=${N:-30}
PROCS=${PROCS:-"0 1000 4000 8000"}; CONNS=${CONNS:-"0 1000 5000 10000"}
NCPU=$(nproc)
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
GEN_PIDS=""; STRESS=""
cleanup() {
  [ -n "$STRESS" ] && kill "$STRESS" 2>/dev/null; pkill -x stress-ng-cpu 2>/dev/null
  [ -n "$GEN_PIDS" ] && kill $GEN_PIDS 2>/dev/null; GEN_PIDS=""
  wait 2>/dev/null
}
trap cleanup EXIT

spawn_procs() { # $1 = count; sleep processes in one session, killed by pid
  local n=$1; [ "$n" -eq 0 ] && return
  for i in $(seq "$n"); do sleep 3600 & GEN_PIDS="$GEN_PIDS $!"; done
}
spawn_conns() { # $1 = connections (2 sockets each)
  local n=$1; [ "$n" -eq 0 ] && return
  ulimit -n 65536
  python3 - "$n" > "$OUT/conn.ready" <<'PY' &
import socket,sys,threading,time
n=int(sys.argv[1]); srv=socket.socket(); srv.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
srv.bind(("127.0.0.1",0)); srv.listen(4096); port=srv.getsockname()[1]; acc=[]
t=threading.Thread(target=lambda:[acc.append(srv.accept()[0]) for _ in range(n)]); t.start()
cl=[socket.create_connection(("127.0.0.1",port)) for _ in range(n)]; t.join()
print("ready",len(cl),len(acc),flush=True); time.sleep(3600)
PY
  GEN_PIDS="$GEN_PIDS $!"
  for _ in $(seq 120); do grep -q ready "$OUT/conn.ready" 2>/dev/null && break; sleep 0.5; done
}
bench() { # target scale load method rep
  local r; r=$(./bin/snapbench -method "$4" -n "$N" -label "$1,$2,$3,$5") || return
  echo "$r" >> "$OUT/runs.jsonl"
}
with_load() { # $1 = idle|cpu ; then command
  local load=$1; shift
  if [ "$load" = cpu ]; then stress-ng --cpu $((NCPU*2)) --timeout 3600s >/dev/null 2>&1 & STRESS=$!; sleep 2; fi
  "$@"
  if [ "$load" = cpu ]; then kill "$STRESS" 2>/dev/null; wait "$STRESS" 2>/dev/null; STRESS=""; sleep 1; fi
}

log "host: $(uname -r), ${NCPU} vCPU, tcp_ehash=$(dmesg 2>/dev/null | grep -o 'TCP established hash table entries: [0-9]*' | tail -1)"
for p in $PROCS; do
  spawn_procs "$p"; sleep 1
  log "tasks: +$p processes (total $(ls -d /proc/[0-9]* | wc -l))"
  for load in idle cpu; do
    run() { for rep in $(seq "$REPS"); do
      if [ $((rep % 2)) -eq 1 ]; then bench tasks "$p" "$load" tasks-proc "$rep"; bench tasks "$p" "$load" tasks-iter "$rep"
      else bench tasks "$p" "$load" tasks-iter "$rep"; bench tasks "$p" "$load" tasks-proc "$rep"; fi; done; }
    with_load "$load" run
  done
  cleanup
done
for c in $CONNS; do
  spawn_conns "$c"
  log "sockets: +$c connections (tcp sockets $(ss -tan | tail -n +2 | wc -l))"
  for load in idle cpu; do
    run() { for rep in $(seq "$REPS"); do
      for m in $( [ $((rep % 2)) -eq 1 ] && echo "tcp-proc tcp-diag tcp-iter" || echo "tcp-iter tcp-diag tcp-proc"); do
        bench sockets "$c" "$load" "$m" "$rep"; done; done; }
    with_load "$load" run
  done
  cleanup
done
python3 experiments/h_summarize.py "$OUT" | tee "$OUT/summary.txt"
