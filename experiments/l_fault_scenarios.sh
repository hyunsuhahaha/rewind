#!/usr/bin/env bash
# Experiment L: does each state component help name the cause of a fault?
#
# For every scenario: start the agent with every component collected at every
# keyframe (set through the control API, which this also exercises), record a
# 30 s baseline, inject the fault, trigger manually after FAULT_S, and score
# the bundle's trigger keyframe against the baseline (snapbench -indicators).
#
# Safety (spec): every fault is confined to resources created here and removed
# afterwards - a dedicated cgroup subtree (/sys/fs/cgroup/rewind-l), a scratch
# directory, a dedicated veth pair + netns for packet loss, loopback ports.
# No real interface, service or existing data is touched.
set -u
cd "$(dirname "$0")/.."
OUT=results/l_fault_scenarios; mkdir -p "$OUT"
[ -z "${KEEP:-}" ] && { : > "$OUT/indicators.jsonl"; : > "$OUT/run.log"; }
BASE_S=${BASE_S:-30}; FAULT_S=${FAULT_S:-20}; REPS=${REPS:-2}
CG=/sys/fs/cgroup/rewind-l; SCR=/var/tmp/rewind-l; BDIR=/var/lib/rewind-l; PORT=9497
NS=rwl; NCPU=$(nproc)
ONLY=${ONLY:-}
log() { echo "[$(date +%T)] $*" | tee -a "$OUT/run.log"; }
mono() { python3 -c 'import time;print(time.clock_gettime_ns(time.CLOCK_MONOTONIC))'; }
AGENT=""; FAULT_PIDS=""
kill_faults() {
  local pids=$FAULT_PIDS
  for p in $FAULT_PIDS; do pkill -TERM -P "$p" 2>/dev/null; kill -TERM "$p" 2>/dev/null; done
  sleep 1
  for p in $FAULT_PIDS; do pkill -KILL -P "$p" 2>/dev/null; kill -KILL "$p" 2>/dev/null; done
  FAULT_PIDS=""
  # anything left in our cgroups
  for f in $(find "$CG" -name cgroup.procs 2>/dev/null); do for p in $(cat "$f"); do kill -KILL "$p" 2>/dev/null; done; done
  # wait only for the fault processes: a bare `wait` would also wait for the agent
  for p in $pids; do wait "$p" 2>/dev/null; done
}
cleanup() {
  kill_faults
  [ -n "$AGENT" ] && kill -TERM "$AGENT" 2>/dev/null; wait 2>/dev/null
  ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null
  if [ -d "$CG" ]; then find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir "$CG" 2>/dev/null; fi
  rm -rf "$SCR" "$BDIR"
}
trap cleanup EXIT
mkdir -p "$SCR" "$CG"
echo "+cpu +memory +pids +io" > "$CG/cgroup.subtree_control"
newcg() { mkdir -p "$CG/$1"; echo "$CG/$1"; }
# run a command inside cgroup $1 in the background, remember its pid
incg() { local cg=$1; shift; ( echo $BASHPID > "$cg/cgroup.procs"; exec "$@" ) & FAULT_PIDS="$FAULT_PIDS $!"; }

# ---------------------------------------------------------------- scenarios
# Each defines fault_<name> (inject, background) and EXPECT_<name> (indicators that name the cause).

EXPECT_cpu_saturation="sched.cpu_busy_pct sched.runqueue_wait_ms_per_s_per_cpu sched.procs_running_per_cpu"
fault_cpu_saturation() { incg "$(newcg cpu)" stress-ng --cpu $((NCPU * 2)) --timeout 300s; }

EXPECT_cgroup_throttle="cgroup.max_throttled_pct"
fault_cgroup_throttle() { local c; c=$(newcg thr); echo "20000 100000" > "$c/cpu.max"; incg "$c" stress-ng --cpu 4 --timeout 300s; }

EXPECT_memory_oom="cgroup.oom_kill memory.oom_kill kmsg.kernel_warnings"
fault_memory_oom() {
  local c; c=$(newcg mem); echo $((200 << 20)) > "$c/memory.max"; echo 0 > "$c/memory.swap.max"
  incg "$c" stress-ng --vm 2 --vm-bytes 300M --vm-keep --timeout 300s
}

EXPECT_memory_pressure="cgroup.max_memory_pressure_pct"
fault_memory_pressure() {
  local c; c=$(newcg memhigh); echo $((200 << 20)) > "$c/memory.high"; echo 0 > "$c/memory.swap.max"
  incg "$c" stress-ng --vm 1 --vm-bytes 260M --vm-keep --timeout 300s
}

EXPECT_disk_saturation="disk.busiest_util_pct disk.busiest_avg_queue"
fault_disk_saturation() {
  incg "$(newcg io)" fio --name=rwl --directory="$SCR" --rw=randwrite --bs=4k --size=256M --numjobs=4 --iodepth=32 \
    --ioengine=libaio --direct=1 --time_based --runtime=300 --group_reporting
}

EXPECT_tcp_loss="netstat.tcp_retrans_segs_per_s socket.retransmitting_sockets"
fault_tcp_loss() {
  ip netns add $NS; ip link add rwlveth0 type veth peer name rwlveth1; ip link set rwlveth1 netns $NS
  ip addr add 10.204.0.1/24 dev rwlveth0; ip link set rwlveth0 up
  ip netns exec $NS ip addr add 10.204.0.2/24 dev rwlveth1; ip netns exec $NS ip link set rwlveth1 up
  ip netns exec $NS ./bin/rwbench tcpsink --listen 10.204.0.2:9500 --duration 300s >/dev/null 2>&1 & FAULT_PIDS="$FAULT_PIDS $!"
  sleep 0.5
  ./bin/rwbench tcpsend --connect 10.204.0.2:9500 --duration 300s >/dev/null 2>&1 & FAULT_PIDS="$FAULT_PIDS $!"
  tc qdisc add dev rwlveth0 root netem loss 15% delay 5ms
}
# the traffic must exist in the baseline too, only the loss is the fault: set up in pre_
pre_tcp_loss() { :; }

EXPECT_close_wait_leak="socket.close_wait"
fault_close_wait_leak() {
  python3 - <<'PY' & FAULT_PIDS="$FAULT_PIDS $!"
import socket, threading, time
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0)); srv.listen(1024); port = srv.getsockname()[1]
leak = []
def acc():
    while True:
        c, _ = srv.accept(); leak.append(c)   # bug under test: never closed
threading.Thread(target=acc, daemon=True).start()
for i in range(300):
    s = socket.create_connection(("127.0.0.1", port)); s.close()   # peer closes -> server side CLOSE_WAIT
    time.sleep(0.03)
time.sleep(300)
PY
}

EXPECT_listen_overflow="netstat.listen_overflows socket.listen_queue_full"
fault_listen_overflow() {
  python3 - <<'PY' & FAULT_PIDS="$FAULT_PIDS $!"
import socket, time, errno
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0)); srv.listen(8); port = srv.getsockname()[1]   # app stalled: never accepts
cl = []
for i in range(400):
    s = socket.socket(); s.setblocking(False)
    try: s.connect(("127.0.0.1", port))
    except OSError: pass
    cl.append(s); time.sleep(0.02)
time.sleep(300)
PY
}

EXPECT_fork_storm="cgroup.max_pids_pct sched.forks_per_s process.process_count"
fault_fork_storm() {
  local c; c=$(newcg pids); echo 400 > "$c/pids.max"
  incg "$c" bash -c 'while true; do sleep 60 & done 2>/dev/null'
}

EXPECT_dentry_bloat="slab.top_cache_growth_mb memory.slab_growth_mb"
fault_dentry_bloat() {
  python3 - "$SCR" <<'PY' & FAULT_PIDS="$FAULT_PIDS $!"
import os, sys
d = sys.argv[1]
i = 0
while True:   # negative dentries: stat() of names that do not exist
    try: os.stat(f"{d}/missing-{i}")
    except FileNotFoundError: pass
    i += 1
PY
}

# control: nothing injected; every indicator that fires here is a false positive
EXPECT_no_fault=""
fault_no_fault() { :; }

ALL="no_fault cpu_saturation cgroup_throttle memory_oom memory_pressure disk_saturation tcp_loss close_wait_leak listen_overflow fork_storm dentry_bloat"

# ---------------------------------------------------------------- driver
start_agent() {
  rm -rf "$BDIR"
  ./bin/rewind agent --bundle-dir "$BDIR" --listen 127.0.0.1:$PORT --no-auto-trigger --capture 6s --cooldown 2s >"$OUT/agent-$1.log" 2>&1 &
  AGENT=$!
  for _ in $(seq 60); do curl -sf 127.0.0.1:$PORT/api/control >/dev/null && break; sleep 0.5; done
  # every component on every keyframe, through the control API (as an operator would)
  local v; v=$(curl -s 127.0.0.1:$PORT/api/control | python3 -c 'import json,sys;print(json.load(sys.stdin)["controls"]["version"])')
  curl -sf -XPATCH 127.0.0.1:$PORT/api/control -H 'Content-Type: application/json' -d "{\"base_version\":$v,\"actor\":\"experiment-l\",\"reason\":\"evaluate every component\",
    \"components\":{\"sched\":\"keyframe\",\"memory\":\"keyframe\",\"slab\":\"keyframe\",\"disk\":\"keyframe\",\"netstat\":\"keyframe\",\"cgroup\":\"keyframe\",\"kmsg\":\"keyframe\",\"interrupts\":\"keyframe\",\"limits\":\"keyframe\"}}" >/dev/null \
    || log "  WARN: control patch failed"
}
wait_bundle() {
  for _ in $(seq 120); do
    local d; d=$(ls -d "$BDIR"/incident-* 2>/dev/null | grep -v '\.partial' | head -1)
    [ -n "$d" ] && [ -f "$d/manifest.json" ] && { echo "$d"; return 0; }
    sleep 0.5
  done
  return 1
}
run() { # scenario rep
  local s=$1 rep=$2
  log "== $s rep $rep"
  start_agent "$s"
  if [ "$s" = tcp_loss ]; then fault_tcp_loss; tc qdisc change dev rwlveth0 root netem loss 0% delay 5ms; fi
  sleep "$BASE_S"
  local t0; t0=$(mono)
  if [ "$s" = tcp_loss ]; then tc qdisc change dev rwlveth0 root netem loss 15% delay 5ms; else "fault_$s"; fi
  sleep "$FAULT_S"
  curl -sf -XPOST 127.0.0.1:$PORT/api/trigger -H 'Content-Type: application/json' -d "{\"note\":\"experiment-l $s\"}" >/dev/null
  local b; b=$(wait_bundle) || { log "  no bundle"; kill_faults; kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""; return; }
  kill_faults
  ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null
  kill -TERM $AGENT; wait $AGENT 2>/dev/null; AGENT=""
  local exp_var="EXPECT_$s"
  ./bin/snapbench -indicators "$b" -fault-start "$t0" -label "$s" \
    | python3 -c "import json,sys; r=json.load(sys.stdin); r['rep']=$rep; r['expect']='${!exp_var}'.split(); print(json.dumps(r))" >> "$OUT/indicators.jsonl"
  python3 - "$OUT/indicators.jsonl" <<'PY' | tee -a "$OUT/run.log"
import json,sys
r=[json.loads(l) for l in open(sys.argv[1])][-1]
fired=[f"{i['component']}.{i['name']}" for i in r["indicators"] if i["fired"]]
hit=[e for e in r["expect"] if e in fired]
print(f"   expected hit {len(hit)}/{len(r['expect'])}: {hit}  | fired: {fired}")
PY
  find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null
  rm -rf "${SCR:?}"/*
  sleep 3
}
log "node: $NCPU cpus, kernel $(uname -r); baseline ${BASE_S}s, fault ${FAULT_S}s, reps $REPS"
for rep in $(seq "$REPS"); do
  for s in ${ONLY:-$ALL}; do run "$s" "$rep"; done
done
python3 experiments/l_summarize.py "$OUT" | tee "$OUT/summary.txt"
