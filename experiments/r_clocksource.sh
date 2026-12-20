#!/bin/bash
# Experiment R: does a slow clocksource explain the large always-on cost?
#
# The VirtualBox k3s VM where REWIND cost -58% HTTP throughput runs with
# clocksource acpi_pm (VirtualBox on Hyper-V: no stable TSC). Every
# bpf_ktime_get_ns() reads the clocksource; acpi_pm is an I/O port, so each
# read leaves the guest. REWIND's scheduler hooks read the clock on every
# context switch and wakeup. The kernel scheduler itself uses sched_clock
# (TSC), so the workload alone does not pay this.
#
# Same machine, two clocksources (tsc / acpi_pm), agent off / ktime / rq
# (--sched-clock: run-queue waits timed with bpf_ktime_get_ns or with the
# scheduler's rq clock), rwbench http (same as the VM test). Interleaved per
# rep. The clocksource is restored on exit.
#
# usage: r_clocksource.sh REWIND RWBENCH OUTDIR [REPS=3] ["tsc acpi_pm"] ["off ktime rq"]
# env:   DUR (s, default 15), CONNS (32), WORK_US (200), AGENT_ARGS
set -uo pipefail
REWIND=$1; RWBENCH=$2; OUT=$3; REPS=${4:-3}; CLOCKS=${5:-"tsc acpi_pm"}; CONDS=${6:-"off ktime rq"}
DUR=${DUR:-15}; CONNS=${CONNS:-32}; WORK_US=${WORK_US:-200}
CS=/sys/devices/system/clocksource/clocksource0/current_clocksource
PORT=9297; API="http://127.0.0.1:$PORT"; BDIR=/var/tmp/rewind-r
CS_ORIG=$(cat $CS); STATS_ORIG=$(cat /proc/sys/kernel/bpf_stats_enabled)
AGENT=""
mkdir -p "$OUT"
cleanup() {
  [ -n "$AGENT" ] && kill -INT "$AGENT" 2>/dev/null && wait "$AGENT" 2>/dev/null
  echo "$CS_ORIG" > $CS
  echo "$STATS_ORIG" > /proc/sys/kernel/bpf_stats_enabled
  rm -rf "$BDIR"
}
trap cleanup EXIT
echo 1 > /proc/sys/kernel/bpf_stats_enabled

# sum run_time_ns / run_cnt over the agent's BPF programs (bpf_stats)
bpfstat() { cat /proc/"$1"/fdinfo/* 2>/dev/null | awk '/^run_time_ns:/{t+=$2} /^run_cnt:/{c+=$2} END{printf "%d %d", t, c}'; }

# cost of one clock read from user space (vDSO falls back to a syscall
# when the clocksource cannot be read in user space, as with acpi_pm)
clockns() { python3 -c 'import time
n=200000; t=time.perf_counter_ns()
for _ in range(n): time.clock_gettime_ns(time.CLOCK_MONOTONIC)
print((time.perf_counter_ns()-t)/n)'; }

for cs in $CLOCKS; do
  echo "$cs" > $CS || { echo "cannot set $cs"; continue; }
  sleep 2
  cns=$(clockns)
  for rep in $(seq 1 "$REPS"); do
    for cond in $CONDS; do
      sync; sleep 2
      st0="0 0"
      if [ $cond != off ]; then
        rm -rf "$BDIR"; mkdir -p "$BDIR"
        "$REWIND" agent --bundle-dir "$BDIR" --listen "127.0.0.1:$PORT" --no-auto-trigger --sched-clock "$cond" ${AGENT_ARGS:-} >"$OUT/agent-$cs-$cond-$rep.log" 2>&1 &
        AGENT=$!
        for _ in $(seq 1 100); do curl -sf "$API/api/status" >/dev/null && break; sleep 0.2; done
        sleep 3
        curl -s "$API/api/status" | python3 -c 'import json,sys; s=json.load(sys.stdin)["status"]; print(s.get("sched_clock"), "|", s.get("sched_clock_note"))' > "$OUT/clock-$cs-$cond-$rep.txt"
        st0=$(bpfstat $AGENT)
      fi
      res=$("$RWBENCH" http -duration "${DUR}s" -conns "$CONNS" -work-us "$WORK_US")
      st1="0 0"
      if [ $cond != off ]; then
        st1=$(bpfstat $AGENT)
        kill -INT $AGENT; wait $AGENT 2>/dev/null; AGENT=""
      fi
      python3 - "$cs" "$rep" "$cond" "$cns" "$st0" "$st1" "$DUR" "$res" <<'EOF' | tee -a "$OUT/results.jsonl"
import json, sys
cs, rep, cond, cns, st0, st1, dur, res = sys.argv[1:]
r = json.loads(res)
t0, c0 = map(int, st0.split()); t1, c1 = map(int, st1.split())
calls = c1 - c0
print(json.dumps({"clocksource": cs, "rep": int(rep), "cond": cond, "clock_read_ns": round(float(cns), 1),
  "rps": round(r["throughput_per_s"], 1), "p50_us": r["p50_us"], "p95_us": r["p95_us"], "p99_us": r["p99_us"],
  "bpf_calls_per_s": round(calls / float(dur)), "bpf_ns_per_call": round((t1 - t0) / calls, 1) if calls else None,
  "bpf_cpu_pct": round((t1 - t0) / (float(dur) * 1e9) * 100, 2)}))
EOF
    done
  done
done
cleanup; trap - EXIT; echo "clocksource restored: $(cat $CS)"
