#!/usr/bin/env bash
# Demo workloads for the console's node view: pod-like sandboxes on real
# kernel objects (own netns + "pause" holder + workload, as containerd/CRI-O
# lay out a pod), wired through a bridge that lives in its own netns, so the
# host's network, routes and iptables are untouched.
#
#   experiments/demo_pods.sh up     # start (runs until `down`)
#   experiments/demo_pods.sh down
#
# The workloads are synthetic stand-ins named like services; the numbers the
# console shows for them are read from the kernel like any other process.
set -u
cd "$(dirname "$0")/.."
SCR=/var/tmp/rewind-demo; CG=/sys/fs/cgroup/rewind-demo; NET=rwdemo-net
PODS="web-frontend api-gateway orders-svc postgres redis-cache batch-worker leaky-svc"
ip_of() { local i=1; for p in $PODS; do [ "$p" = "$1" ] && { echo "10.207.0.$((10 + i))"; return; }; i=$((i + 1)); done; }

down() {
  for f in $(find "$CG" -name cgroup.procs 2>/dev/null); do for p in $(cat "$f"); do kill -KILL "$p" 2>/dev/null; done; done
  sleep 0.5
  for p in $PODS; do ip netns del "demo-$p" 2>/dev/null; done
  ip netns del $NET 2>/dev/null
  [ -d "$CG" ] && find "$CG" -mindepth 1 -depth -type d -exec rmdir {} \; 2>/dev/null; rmdir "$CG" 2>/dev/null
  rm -rf "$SCR"
}

run() { # pod cmd...: inside the pod's netns and cgroup, in the background
  local pod=$1; shift
  ( echo $BASHPID > "$CG/$pod/cgroup.procs"; exec ip netns exec "demo-$pod" "$@" ) <&0 >/dev/null 2>&1 &
}

up() {
  down
  mkdir -p "$SCR" "$CG"
  ln -sf "$(command -v sleep)" "$SCR/pause"
  ip netns add $NET; ip -n $NET link add br0 type bridge; ip -n $NET link set br0 up
  for p in $PODS; do
    ip netns add "demo-$p"; ip -n "demo-$p" link set lo up
    ip link add "dm-${p:0:8}" type veth peer name eth0 netns "demo-$p"
    ip link set "dm-${p:0:8}" netns $NET; ip -n $NET link set "dm-${p:0:8}" master br0 up
    ip -n "demo-$p" addr add "$(ip_of "$p")/24" dev eth0; ip -n "demo-$p" link set eth0 up
    mkdir -p "$CG/$p"
    ln -sf "$(command -v python3)" "$SCR/$p"   # comm = the link name
    run "$p" "$SCR/pause" infinity
  done
  sleep 0.5
  local PG RD OR GW
  PG=$(ip_of postgres); RD=$(ip_of redis-cache); OR=$(ip_of orders-svc); GW=$(ip_of api-gateway)

  # a server: accept, echo, keep connections; optional resident memory
  srv() { # pod port mb
    run "$1" "$SCR/$1" - "$2" "$3" <<'PY'
import socket, sys, threading
port, mb = int(sys.argv[1]), int(sys.argv[2])
hold = bytearray(mb << 20)
for i in range(0, len(hold), 4096): hold[i] = 1
l = socket.socket(); l.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); l.bind(("0.0.0.0", port)); l.listen(512)
def h(c):
    while True:
        d = c.recv(4096)
        if not d: break
        c.sendall(d)
    c.close()
while True:
    c, _ = l.accept(); threading.Thread(target=h, args=(c,), daemon=True).start()
PY
  }
  # a client pool: n long-lived connections, a request every ~200 ms each
  pool() { # pod "ip:port ip:port" n [listen-port mb]
    run "$1" "$SCR/$1" - "$2" "$3" "${4:-0}" "${5:-0}" <<'PY'
import socket, sys, threading, time, random
targets, n, port, mb = sys.argv[1].split(), int(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4])
hold = bytearray(mb << 20)
for i in range(0, len(hold), 4096): hold[i] = 1
def conn(t):
    h, p = t.split(":")
    while True:
        try:
            s = socket.create_connection((h, int(p)), timeout=3)
            while True:
                s.sendall(b"x" * random.randint(64, 1024)); s.recv(4096); time.sleep(0.2)
        except OSError:
            time.sleep(1)
for t in targets:
    for _ in range(n): threading.Thread(target=conn, args=(t,), daemon=True).start()
if port:
    l = socket.socket(); l.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); l.bind(("0.0.0.0", port)); l.listen(512)
    def h(c):
        while c.recv(4096): c.sendall(b"ok")
        c.close()
    while True:
        c, _ = l.accept(); threading.Thread(target=h, args=(c,), daemon=True).start()
while True: time.sleep(60)
PY
  }
  srv postgres 5432 300
  srv redis-cache 6379 150
  sleep 0.5
  pool orders-svc "$PG:5432" 12 8080 80
  sleep 0.5
  pool api-gateway "$OR:8080 $RD:6379" 6 8080 60
  sleep 0.5
  pool web-frontend "$GW:8080" 8 8080 40
  # CPU-heavy batch job, no network
  run batch-worker "$SCR/batch-worker" -c 'import itertools
for _ in itertools.count(): pass'
  # a service that never closes accepted connections: CLOSE_WAIT grows
  run leaky-svc "$SCR/leaky-svc" - <<'PY'
import socket, threading, time
l = socket.socket(); l.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); l.bind(("127.0.0.1", 9000)); l.listen(1024)
leak = []
threading.Thread(target=lambda: [leak.append(l.accept()[0]) for _ in iter(int, 1)], daemon=True).start()
while True:
    s = socket.create_connection(("127.0.0.1", 9000)); s.close(); time.sleep(0.4)
PY
  echo "demo pods up: $PODS"
}

case "${1:-}" in
  up) up ;;
  down) down; echo "demo pods removed" ;;
  *) echo "usage: $0 up|down" >&2; exit 2 ;;
esac
