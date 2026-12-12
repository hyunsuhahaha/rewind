#!/usr/bin/env bash
# Demo incident for screenshots: two agents (node-a, node-b) + fleet console,
# then on node-a a noisy neighbour (CPU saturation in one cgroup, a CPU-capped
# cgroup being throttled) and a CLOSE_WAIT leak, detected by the automatic
# cpu_saturation trigger. Faults run in /sys/fs/cgroup/rewind-demo and on
# loopback only. Leaves agents and console running; `demo_incident.sh stop`
# tears everything down.
set -u
cd "$(dirname "$0")/.."
CG=/sys/fs/cgroup/rewind-demo; A=/var/lib/rewind-demo/a; B=/var/lib/rewind-demo/b; RUN=/var/lib/rewind-demo/run
stop() {
  for f in $RUN/*.pid; do [ -f "$f" ] && kill -TERM "$(cat "$f")" 2>/dev/null; done
  sleep 1
  if [ -d "$CG" ]; then for f in $(find $CG -name cgroup.procs); do for p in $(cat $f); do kill -9 $p 2>/dev/null; done; done; find $CG -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir $CG 2>/dev/null; fi
  rm -f $RUN/*.pid
}
[ "${1:-}" = stop ] && { stop; echo stopped; exit 0; }
stop
mkdir -p $A $B $RUN
bg() { local name=$1; shift; setsid "$@" >"$RUN/$name.log" 2>&1 < /dev/null & echo $! > "$RUN/$name.pid"; }
bg agent-a ./bin/rewind agent --bundle-dir $A --listen 127.0.0.1:9090 --capture 20s --cooldown 30s
bg agent-b ./bin/rewind agent --bundle-dir $B --listen 127.0.0.1:9091 --capture 20s --cooldown 30s
bg console ./bin/rewind console --agent node-a=http://127.0.0.1:9090 --agent node-b=http://127.0.0.1:9091 --audit-dir /var/lib/rewind-demo/console --listen 127.0.0.1:9092
echo "agents up; learning baseline (45 s)"
sleep 45
mkdir -p $CG; echo "+cpu +memory +pids" > $CG/cgroup.subtree_control; mkdir -p $CG/batch $CG/api
echo "30000 100000" > $CG/api/cpu.max   # api capped at 0.3 CPU -> throttled
cat > $RUN/leak.py <<'PY'
import socket, threading, time
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 18080)); srv.listen(512)
held = []
def acc():
    while True:
        c, _ = srv.accept(); held.append(c)
threading.Thread(target=acc, daemon=True).start()
while True:
    try:
        s = socket.create_connection(("127.0.0.1", 18080)); s.close()
    except OSError:
        pass
    time.sleep(0.05)
PY
bg leak bash -c "echo \$\$ > $CG/api/cgroup.procs; exec python3 $RUN/leak.py"
bg api bash -c "echo \$\$ > $CG/api/cgroup.procs; exec stress-ng --cpu 2 --timeout 600s"
sleep 8
bg batch bash -c "echo \$\$ > $CG/batch/cgroup.procs; exec stress-ng --cpu $(( $(nproc) * 2 )) --timeout 600s"
echo "faults injected; waiting for the automatic trigger"
for _ in $(seq 90); do ls -d $A/incident-* >/dev/null 2>&1 && break; sleep 1; done
sleep 25
kill -TERM "$(cat $RUN/batch.pid)" 2>/dev/null; rm -f $RUN/batch.pid
ls -d $A/incident-* 2>/dev/null && echo "bundle ready; dashboard http://127.0.0.1:9090 console http://127.0.0.1:9092"
