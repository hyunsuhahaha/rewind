# Shared fault scenarios (sourced by experiments L and M).
# Requires: CG (cgroup subtree), SCR (scratch dir), NS (netns name), NCPU,
# FAULT_PIDS (accumulates background pids). Every fault stays inside those.
#
# Each scenario defines fault_<name> (inject, in the background),
# EXPECT_<name> (indicators that name the cause, experiment L) and
# CAUSE_<name> (the investigation candidate that should rank first, experiment M).
newcg() { mkdir -p "$CG/$1"; echo "$CG/$1"; }
# run a command inside cgroup $1 in the background, remember its pid
# stdin is passed on explicitly: without job control, bash gives a background
# command /dev/null as stdin, which silently dropped heredoc scripts
# (`incg cg python3 - <<'PY'`) in the first N/N2 run
incg() { local cg=$1; shift; ( echo $BASHPID > "$cg/cgroup.procs"; exec "$@" ) <&0 & FAULT_PIDS="$FAULT_PIDS $!"; }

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
import os, sys, uuid
d = sys.argv[1]
run = uuid.uuid4().hex[:8]   # unique per run: negative dentries of a previous run stay cached
i = 0
while True:   # negative dentries: stat() of names that do not exist
    try: os.stat(f"{d}/missing-{run}-{i}")
    except FileNotFoundError: pass
    i += 1
PY
}

# control: nothing injected; every indicator that fires here is a false positive
EXPECT_no_fault=""
fault_no_fault() { :; }

ALL="no_fault cpu_saturation cgroup_throttle memory_oom memory_pressure disk_saturation tcp_loss close_wait_leak listen_overflow fork_storm dentry_bloat"

CAUSE_no_fault=""
CAUSE_cpu_saturation=cpu_contention
CAUSE_cgroup_throttle=cgroup_cpu_throttling
CAUSE_memory_oom=memory_oom
CAUSE_memory_pressure=memory_pressure
CAUSE_disk_saturation=disk_saturation
CAUSE_tcp_loss=tcp_loss
CAUSE_close_wait_leak=socket_leak
CAUSE_listen_overflow=listen_overflow
CAUSE_fork_storm=pid_exhaustion
CAUSE_dentry_bloat=kernel_memory_growth

# ---------------------------------------------------------------- operational faults (experiment N)
# Common production incidents. CULPRIT_<name>: a substring the top candidate's
# entities must contain for the culprit (not only the cause class) to count as named.

# a service leaks file descriptors (e.g. opens a file per request, forgets close on an error path)
CAUSE_fd_leak=fd_exhaustion; CULPRIT_fd_leak=fdleak
fault_fd_leak() {
  incg "$(newcg app)" python3 - <<'PY'
import resource, time, os, ctypes
resource.setrlimit(resource.RLIMIT_NOFILE, (1024, 1024))
libc = ctypes.CDLL(None); libc.prctl(15, b"fdleak", 0, 0, 0)   # PR_SET_NAME: a recognisable comm
held = []
while True:
    try: held.append(open("/dev/null"))       # leak ~150 fds/s
    except OSError: pass                      # EMFILE: the service keeps failing requests
    time.sleep(1 / 150)
PY
}

# logs/temp files fill a filesystem (loopback ext4 image, 256 MiB, ours only)
CAUSE_disk_full=disk_full; CULPRIT_disk_full=rewind-full
fault_disk_full() {
  mkdir -p "$SCR/rewind-full"
  truncate -s 256M "$SCR/full.img" && mkfs.ext4 -q -F "$SCR/full.img" && mount -o loop "$SCR/full.img" "$SCR/rewind-full"
  incg "$(newcg writer)" bash -c "dd if=/dev/zero of=$SCR/rewind-full/app.log bs=1M count=400 oflag=direct status=none 2>/dev/null; while true; do sleep 1; echo x >> $SCR/rewind-full/app.log 2>/dev/null; done"
}
undo_disk_full() { umount -l "$SCR/rewind-full" 2>/dev/null; }

# a dependency stops answering: the client's connect() calls pile up (dedicated veth/netns, 100% loss)
CAUSE_upstream_timeout=upstream_unreachable; CULPRIT_upstream_timeout=10.204.0.2
fault_upstream_timeout() {
  ip netns add $NS; ip link add rwlveth0 type veth peer name rwlveth1; ip link set rwlveth1 netns $NS
  ip addr add 10.204.0.1/24 dev rwlveth0; ip link set rwlveth0 up
  ip netns exec $NS ip addr add 10.204.0.2/24 dev rwlveth1; ip netns exec $NS ip link set rwlveth1 up
  ip netns exec $NS tc qdisc add dev rwlveth1 root netem loss 100%
  incg "$(newcg client)" python3 - <<'PY'
import socket, threading, time
def worker():
    while True:                                     # connection pool retrying a dead database
        s = socket.socket(); s.settimeout(20)
        try: s.connect(("10.204.0.2", 5432))
        except OSError: pass
        finally: s.close()
for _ in range(60):
    threading.Thread(target=worker, daemon=True).start(); time.sleep(0.05)
time.sleep(600)
PY
}
undo_upstream_timeout() { ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null; }

# one process's heap grows quickly (cache without eviction); capped by memory.max for safety
CAUSE_memory_leak=memory_leak; CULPRIT_memory_leak=memleak
fault_memory_leak() {
  local c; c=$(newcg leak); echo $((1200 << 20)) > "$c/memory.max"
  incg "$c" python3 - <<'PY'
import time, ctypes
ctypes.CDLL(None).prctl(15, b"memleak", 0, 0, 0)
cache = []
while len(cache) < 1000:
    cache.append(bytearray(b"x" * (6 << 20)))   # ~60 MB/s, touched
    time.sleep(0.1)
time.sleep(600)
PY
}

# noisy neighbour: a batch job saturates the CPUs next to a latency-sensitive service
CAUSE_noisy_neighbor=cpu_contention; CULPRIT_noisy_neighbor=batch
fault_noisy_neighbor() {
  incg "$(newcg batch)" stress-ng --cpu $((NCPU * 2)) --timeout 300s
}
pre_noisy_neighbor() { incg "$(newcg api)" stress-ng --cpu 2 --cpu-load 30 --timeout 600s; }

# a database-like writer doing small synchronous writes (fsync per write) saturates the device
CAUSE_fsync_storm=disk_saturation; CULPRIT_fsync_storm=
fault_fsync_storm() {
  incg "$(newcg db)" fio --name=wal --directory="$SCR" --rw=write --bs=4k --size=128M --numjobs=8 --fsync=1 \
    --ioengine=sync --time_based --runtime=300 --group_reporting
}

OPS="fd_leak disk_full upstream_timeout memory_leak noisy_neighbor fsync_storm"

# ---------------------------------------------------------------- failure catalog (N2)
# Chosen from docs/failure-catalog.md: node-level failures that public
# postmortems report and that can be reproduced inside our own cgroup, netns,
# loop device or dm device without changing a host-global setting.
# pre_<name>: the healthy system that exists before the fault (runs through the baseline)
# stop_<name>: called before the fault processes are killed (e.g. resume a suspended device)
# undo_<name>: called after they are killed

# catalog #14: inode exhaustion, ENOSPC while df still shows free space
# (a spool or session store writing one small file per item)
CAUSE_inode_exhaustion=disk_full; CULPRIT_inode_exhaustion=rewind-ino
pre_inode_exhaustion() {
  mkdir -p "$SCR/rewind-ino"
  truncate -s 64M "$SCR/ino.img" && mkfs.ext4 -q -F -N 4096 "$SCR/ino.img" && mount -o loop "$SCR/ino.img" "$SCR/rewind-ino"
}
fault_inode_exhaustion() {
  incg "$(newcg spool)" python3 - "$SCR/rewind-ino" <<'PY'
import sys, time
d = sys.argv[1]; i = 0
while True:
    try: open(f"{d}/s{i}", "w").close(); i += 1
    except OSError: time.sleep(0.5)        # ENOSPC: the service keeps failing
    time.sleep(1 / 800)
PY
}
undo_inode_exhaustion() { umount -l "$SCR/rewind-ino" 2>/dev/null; }

# catalog #1: CFS quota throttling at a low average (Buffer, Omio, Twitter):
# 8 workers burst together for 20 ms every 200 ms. Average demand 0.8 CPU,
# below the 1-CPU limit, yet every burst exhausts the quota of its period.
CAUSE_bursty_throttle=cgroup_cpu_throttling; CULPRIT_bursty_throttle=burst
fault_bursty_throttle() {
  local c; c=$(newcg burst); echo "100000 100000" > "$c/cpu.max"
  incg "$c" python3 - <<'PY'
import os, time
for _ in range(7):
    if os.fork() == 0: break
while True:                       # aligned to 200 ms wall-clock boundaries: a GC or request burst
    t = time.time(); nxt = (int(t * 5) + 1) / 5
    time.sleep(nxt - t)
    end = time.thread_time() + 0.020
    while time.thread_time() < end: pass
PY
}

# catalog #30: thread limit (AWS Kinesis 2020): threads that never finish
# accumulate until pthread_create fails (pids.max stands in for the limit)
CAUSE_thread_leak=pid_exhaustion; CULPRIT_thread_leak=threadleak
fault_thread_leak() {
  local c; c=$(newcg threads); echo 512 > "$c/pids.max"
  incg "$c" python3 - <<'PY'
import threading, time, ctypes
ctypes.CDLL(None).prctl(15, b"threadleak", 0, 0, 0)
block = threading.Event()
while True:                       # a thread per request, stuck on a lock that is never released
    try: threading.Thread(target=block.wait, daemon=True).start()
    except RuntimeError: pass     # EAGAIN: can't start new thread
    time.sleep(1 / 100)
PY
}

# catalog #31: zombie accumulation: a parent that never reaps its children
CAUSE_zombie_leak=pid_exhaustion; CULPRIT_zombie_leak=zombier
fault_zombie_leak() {
  local c; c=$(newcg zombies); echo 512 > "$c/pids.max"
  incg "$c" python3 - <<'PY'
import os, time, ctypes
ctypes.CDLL(None).prctl(15, b"zombier", 0, 0, 0)
while True:
    try:
        if os.fork() == 0: os._exit(0)  # the child exits at once; nobody calls wait()
    except OSError: pass
    time.sleep(1 / 100)
PY
}

# catalog #34: I/O stall: the device stops completing requests (hung disk,
# suspended volume). dm-linear over a loop file, suspended without freezing
# the filesystem, so requests queue in the device; new requests keep arriving.
CAUSE_stuck_io=io_stall; CULPRIT_stuck_io=stuckw
STUCK_WRITER='import os, sys, time, ctypes
ctypes.CDLL(None).prctl(15, b"stuckw", 0, 0, 0)
fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT, 0o644)
while True:
    os.pwrite(fd, b"x" * 4096, 0); os.fsync(fd); time.sleep(0.1)'
pre_stuck_io() {
  truncate -s 128M "$SCR/stuck.img"; losetup -f --show "$SCR/stuck.img" > "$SCR/stuck.loop"
  local l; l=$(cat "$SCR/stuck.loop")
  dmsetup create rewind-stuck --table "0 $(blockdev --getsz "$l") linear $l 0"
  mkfs.ext4 -q -F /dev/mapper/rewind-stuck; mkdir -p "$SCR/rewind-stuck"; mount /dev/mapper/rewind-stuck "$SCR/rewind-stuck"
  incg "$(newcg db)" python3 -c "$STUCK_WRITER" "$SCR/rewind-stuck/wal"
}
fault_stuck_io() {
  dmsetup suspend --nolockfs rewind-stuck
  local c; c=$(newcg db)
  ( for i in $(seq 200); do                 # requests keep arriving, each one blocks
      incg "$c" python3 -c "$STUCK_WRITER" "$SCR/rewind-stuck/req$i"; sleep 0.3
    done; wait ) & FAULT_PIDS="$FAULT_PIDS $!"
}
stop_stuck_io() { dmsetup resume rewind-stuck 2>/dev/null; }
undo_stuck_io() {
  umount -l "$SCR/rewind-stuck" 2>/dev/null; dmsetup remove --retry rewind-stuck 2>/dev/null
  [ -f "$SCR/stuck.loop" ] && losetup -d "$(cat "$SCR/stuck.loop")" 2>/dev/null
}

# catalog #18: storage errors (Heroku filesystem corruption): the device
# starts failing every request; ext4 logs errors and remounts read-only
CAUSE_fs_io_error=storage_error; CULPRIT_fs_io_error=rewind-err
pre_fs_io_error() {
  truncate -s 128M "$SCR/err.img"; losetup -f --show "$SCR/err.img" > "$SCR/err.loop"
  local l; l=$(cat "$SCR/err.loop")
  dmsetup create rewind-err --table "0 $(blockdev --getsz "$l") linear $l 0"
  mkfs.ext4 -q -F /dev/mapper/rewind-err; mkdir -p "$SCR/rewind-err"; mount -o errors=remount-ro /dev/mapper/rewind-err "$SCR/rewind-err"
  incg "$(newcg app)" python3 - "$SCR/rewind-err" <<'PY'
import os, sys, time
d = sys.argv[1]; i = 0
while True:                       # an application writing records and syncing them
    try:
        with open(f"{d}/r{i % 100}", "w") as f: f.write("x" * 8192); f.flush(); os.fsync(f.fileno())
    except OSError: pass          # EIO / EROFS once the device fails
    i += 1; time.sleep(0.05)
PY
}
fault_fs_io_error() {
  local l; l=$(cat "$SCR/err.loop")
  dmsetup suspend rewind-err; dmsetup load rewind-err --table "0 $(blockdev --getsz "$l") error"; dmsetup resume rewind-err
}
undo_fs_io_error() {
  umount -l "$SCR/rewind-err" 2>/dev/null; dmsetup remove --retry rewind-err 2>/dev/null
  [ -f "$SCR/err.loop" ] && losetup -d "$(cat "$SCR/err.loop")" 2>/dev/null
}

# catalog #16: a volume's I/O budget runs out (Blue Matador: EBS burst
# balance drained). io.max on our loop device drops from a comfortable limit
# to 20 write IOPS while a database-like writer keeps its pace.
CAUSE_disk_throttled=disk_saturation; CULPRIT_disk_throttled=
pre_disk_throttled() {
  truncate -s 256M "$SCR/thr.img"; losetup -f --show "$SCR/thr.img" > "$SCR/thr.loop"
  local l; l=$(cat "$SCR/thr.loop")
  mkfs.ext4 -q -F "$l"; mkdir -p "$SCR/rewind-thr"; mount "$l" "$SCR/rewind-thr"
  local c; c=$(newcg vol); echo "$(lsblk -ndo MAJ:MIN "$l" | tr -d ' ') wiops=2000" > "$c/io.max"
  incg "$c" fio --name=db --directory="$SCR/rewind-thr" --rw=randwrite --bs=4k --size=64M --numjobs=4 --fsync=1 \
    --ioengine=sync --rate_iops=50 --time_based --runtime=600 --group_reporting --output=/dev/null
}
fault_disk_throttled() {
  local l; l=$(cat "$SCR/thr.loop")
  echo "$(lsblk -ndo MAJ:MIN "$l" | tr -d ' ') wiops=20" > "$CG/vol/io.max"
}
undo_disk_throttled() {
  umount -l "$SCR/rewind-thr" 2>/dev/null
  [ -f "$SCR/thr.loop" ] && losetup -d "$(cat "$SCR/thr.loop")" 2>/dev/null
}

# catalog #21 (the most common k8s.af tag): the DNS resolver stops answering.
# A gap control: REWIND records no UDP socket state and no payload, so the
# expected outcome is "no supported cause", not a wrong one.
CAUSE_dns_timeout=""
pre_dns_timeout() {
  ip netns add $NS; ip link add rwlveth0 type veth peer name rwlveth1; ip link set rwlveth1 netns $NS
  ip addr add 10.204.0.1/24 dev rwlveth0; ip link set rwlveth0 up
  ip netns exec $NS ip addr add 10.204.0.2/24 dev rwlveth1; ip netns exec $NS ip link set rwlveth1 up
}
fault_dns_timeout() {
  ip netns exec $NS tc qdisc add dev rwlveth1 root netem loss 100%
  incg "$(newcg resolver-client)" python3 - <<'PY'
import socket, struct, threading, random, time
def query():                      # a minimal A query for a made-up name, 5 s timeout, retried
    q = struct.pack(">HHHHHH", random.randrange(65536), 0x0100, 1, 0, 0, 0) + b"\x03svc\x07example\x00\x00\x01\x00\x01"
    while True:
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(5)
        try: s.sendto(q, ("10.204.0.2", 53)); s.recv(512)
        except OSError: pass
        finally: s.close()
for _ in range(40): threading.Thread(target=query, daemon=True).start()
time.sleep(600)
PY
}
undo_dns_timeout() { ip netns del $NS 2>/dev/null; ip link del rwlveth0 2>/dev/null; }

# catalog #22: ephemeral port exhaustion (Heroku, Cloudflare, Box): a client
# opens a new connection per request to one upstream and closes it first, so
# every local port sits in TIME_WAIT for 60 s until connect() fails with
# EADDRNOTAVAIL. Runs last: the TIME_WAIT sockets outlive the scenario by 60 s.
CAUSE_port_exhaustion=port_exhaustion; CULPRIT_port_exhaustion=10.204.0.2:8080
pre_port_exhaustion() {
  pre_dns_timeout
  ip netns exec $NS python3 - <<'PY' & FAULT_PIDS="$FAULT_PIDS $!"
import socket, threading
ls = socket.socket(); ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
ls.bind(("10.204.0.2", 8080)); ls.listen(4096)
def h(c):
    while c.recv(4096): pass      # read until the client closes, then close
    c.close()
while True:
    c, _ = ls.accept(); threading.Thread(target=h, args=(c,), daemon=True).start()
PY
}
fault_port_exhaustion() {
  incg "$(newcg http-client)" python3 - <<'PY'
import os, socket, time
for _ in range(7):
    if os.fork() == 0: break
while True:                       # one connection per request, no keep-alive
    s = socket.socket()
    try: s.connect(("10.204.0.2", 8080)); s.sendall(b"GET / HTTP/1.0\r\n\r\n")
    except OSError: time.sleep(0.01)   # EADDRNOTAVAIL once the ports are used up
    finally: s.close()
PY
}
undo_port_exhaustion() { undo_dns_timeout; }

CATALOG="inode_exhaustion bursty_throttle thread_leak zombie_leak stuck_io fs_io_error disk_throttled dns_timeout port_exhaustion"

# ---------------------------------------------------------------- pod network namespaces (experiment P)
# The socket scenarios above all run in the agent's own (host) netns. On a
# Kubernetes node every pod has its own netns, and sockets and /proc/net
# counters are per netns. These run the same faults inside a pod-like
# sandbox: own netns (lo + veth to the host, as CNI bridges/ptp plugins do),
# own cgroup, a "pause" process that holds the netns and has its lowest pid
# (as with containerd/CRI-O sandboxes), then the workload.
POD=rwpod
pod_up() {
  ip netns add $POD; ip -n $POD link set lo up
  ip link add rwpveth0 type veth peer name rwpveth1; ip link set rwpveth1 netns $POD
  ip addr add 10.205.0.1/24 dev rwpveth0; ip link set rwpveth0 up
  ip -n $POD addr add 10.205.0.2/24 dev rwpveth1; ip -n $POD link set rwpveth1 up
  ip -n $POD route add default via 10.205.0.1
  PODCG=$(newcg pod)
  # exec through a symlink: the task's comm is the link name
  ln -sf "$(command -v sleep)" "$SCR/pause"; ln -sf "$(command -v python3)" "$SCR/podapp"
  ln -sf "$PWD/bin/rwbench" "$SCR/podsend"
  incg "$PODCG" ip netns exec $POD "$SCR/pause" infinity
  sleep 0.3
}
pod_down() { ip netns del $POD 2>/dev/null; ip link del rwpveth0 2>/dev/null; }
inpod() { incg "$PODCG" ip netns exec $POD "$@"; }

CAUSE_pod_close_wait_leak=socket_leak; CULPRIT_pod_close_wait_leak="netns of podapp"
pre_pod_close_wait_leak() { pod_up; }
fault_pod_close_wait_leak() {
  inpod "$SCR/podapp" - <<'PY'
import socket, threading, time
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 8080)); srv.listen(1024)
leak = []
def acc():
    while True:
        c, _ = srv.accept(); leak.append(c)   # never closed
threading.Thread(target=acc, daemon=True).start()
for i in range(300):
    s = socket.create_connection(("127.0.0.1", 8080)); s.close()
    time.sleep(0.03)
time.sleep(300)
PY
}
undo_pod_close_wait_leak() { pod_down; }

CAUSE_pod_listen_overflow=listen_overflow; CULPRIT_pod_listen_overflow="netns of podapp"
pre_pod_listen_overflow() { pod_up; }
fault_pod_listen_overflow() {
  inpod "$SCR/podapp" - <<'PY'
import socket, time
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("0.0.0.0", 8080)); srv.listen(8)   # stalled: never accepts
cl = []
for i in range(400):
    s = socket.socket(); s.setblocking(False)
    try: s.connect(("127.0.0.1", 8080))
    except OSError: pass
    cl.append(s); time.sleep(0.02)
time.sleep(300)
PY
}
undo_pod_listen_overflow() { pod_down; }

# pod -> service on the host network: loss on the pod's own interface, so
# the retransmissions are counted in the pod's netns only
CAUSE_pod_tcp_loss=tcp_loss; CULPRIT_pod_tcp_loss=10.205.0.1
pre_pod_tcp_loss() {
  pod_up
  ./bin/rwbench tcpsink --listen 10.205.0.1:9501 --duration 300s >/dev/null 2>&1 & FAULT_PIDS="$FAULT_PIDS $!"
  sleep 0.5
  inpod "$SCR/podsend" tcpsend --connect 10.205.0.1:9501 --duration 300s
  ip netns exec $POD tc qdisc add dev rwpveth1 root netem delay 5ms
}
fault_pod_tcp_loss() { ip netns exec $POD tc qdisc change dev rwpveth1 root netem loss 15% delay 5ms; }
undo_pod_tcp_loss() { pod_down; }

# the pod is the HTTP client without keep-alive, the upstream another pod on
# the same node (direct veth, as on a node-local bridge): ephemeral ports of
# the client pod's netns. Smoke runs with the upstream in the agent's netns
# (thread-per-connection, then asyncio) never got there: the upstream fell
# behind accepting (4083 CLOSE_WAIT = its full accept queue, client ports in
# FIN_WAIT2, not TIME_WAIT). The same server as port_exhaustion, which kept
# up in N2 (19.4k client TIME_WAIT in 12 s), in its own netns.
CAUSE_pod_port_exhaustion=port_exhaustion; CULPRIT_pod_port_exhaustion=10.206.0.1:8080
pre_pod_port_exhaustion() {
  pod_up
  ip netns add $NS; ip link add rwpveth2 type veth peer name rwpveth3
  ip link set rwpveth2 netns $POD; ip link set rwpveth3 netns $NS
  ip -n $POD addr add 10.206.0.2/24 dev rwpveth2; ip -n $POD link set rwpveth2 up
  ip -n $NS addr add 10.206.0.1/24 dev rwpveth3; ip -n $NS link set rwpveth3 up; ip -n $NS link set lo up
  ip netns exec $NS python3 - <<'PY' & FAULT_PIDS="$FAULT_PIDS $!"
import socket, threading
ls = socket.socket(); ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
ls.bind(("10.206.0.1", 8080)); ls.listen(4096)
def h(c):
    while c.recv(4096): pass
    c.close()
while True:
    c, _ = ls.accept(); threading.Thread(target=h, args=(c,), daemon=True).start()
PY
}
fault_pod_port_exhaustion() {
  inpod "$SCR/podapp" - <<'PY'
import os, socket, time
for _ in range(7):
    if os.fork() == 0: break
while True:
    s = socket.socket()
    try: s.connect(("10.206.0.1", 8080)); s.sendall(b"GET / HTTP/1.0\r\n\r\n")
    except OSError: time.sleep(0.01)
    finally: s.close()
PY
}
undo_pod_port_exhaustion() { pod_down; ip netns del $NS 2>/dev/null; }

# control: the sandbox with an idle workload, nothing injected
CAUSE_pod_no_fault=""
pre_pod_no_fault() { pod_up; }
fault_pod_no_fault() { :; }
undo_pod_no_fault() { pod_down; }

PODS="pod_no_fault pod_close_wait_leak pod_listen_overflow pod_tcp_loss pod_port_exhaustion"
