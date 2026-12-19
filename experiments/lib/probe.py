#!/usr/bin/env python3
"""Application-side latency probe for experiment O (SYNTHETIC workload).

  probe.py fsync PATH   every 50 ms: pwrite 4 KiB at a rotating offset + fsync,
                        prints "<wall_s>,<latency_ms>" (storage latency seen by an app)
  probe.py sched        every 10 ms: sleep(10 ms), prints the oversleep in ms
                        (scheduling delay seen by an app)
Runs until killed. Output is line-buffered CSV on stdout.
"""
import os
import sys
import time


def fsync_probe(path):
    fd = os.open(path, os.O_RDWR | os.O_CREAT, 0o600)
    buf = os.urandom(4096)
    i = 0
    while True:
        t0 = time.monotonic()
        os.pwrite(fd, buf, (i % 256) * 4096)
        os.fsync(fd)
        lat = (time.monotonic() - t0) * 1e3
        print(f"{time.time():.3f},{lat:.3f}", flush=True)
        i += 1
        time.sleep(0.05)


def sched_probe():
    while True:
        t0 = time.monotonic()
        time.sleep(0.01)
        over = (time.monotonic() - t0 - 0.01) * 1e3
        print(f"{time.time():.3f},{max(over, 0):.3f}", flush=True)


if __name__ == "__main__":
    if sys.argv[1] == "fsync":
        fsync_probe(sys.argv[2])
    else:
        sched_probe()
