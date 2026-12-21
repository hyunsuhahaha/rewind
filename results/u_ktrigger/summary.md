## U: in-kernel trigger vs agent trigger, CPU overload + agent stopped (reps=3)

T0 = overload start and agent SIGSTOP. trigger/freeze = seconds after T0. before/onset = events kept in [T0-1s, T0) / [T0, T0+1s) in the pre window (onset also in post). false fires = incidents in the 6 s of switch load before the fault.

| condition | stall s | n | trigger after T0 s | freeze after T0 s | pre: before 1 s | pre: onset 1 s | post: onset 1 s | pre history s | false fires | verify |
|---|---|---|---|---|---|---|---|---|---|---|
| user-sampled | 5 | 3 | 5.05 [5.04–5.09] | 5.07 [5.06–5.19] | 805 [730–817] | 1,656 [1,440–1,703] | 0 [0–0] | 12.50 [12.28–12.75] | 0 | 3/3 |
| kernel-full | 5 | 3 | 5.06 [5.04–5.26] | 5.49 [5.33–5.58] | 0 [0–7,332] | 19,069 [0–47,451] | 0 [0–0] | 5.30 [3.95–5.74] | 0 | 3/3 |
| kernel-full-kt | 5 | 3 | 0.19 [0.15–0.20] | 0.19 [0.15–0.20] | 124,526 [116,750–133,724] | 137,618 [128,420–145,394] | 0 [0–18,389] | 0.30 [0.25–0.32] | 0 | 3/3 |
| kernel-sampled-kt | 5 | 3 | 0.15 [0.12–0.20] | 0.15 [0.12–0.20] | 801 [652–836] | 165 [135–208] | 1,293 [1,293–1,681] | 7.23 [7.21–7.36] | 0 | 3/3 |
| user-sampled | 30 | 3 | 30.03 [30.03–30.04] | 30.06 [30.03–30.12] | 780 [726–1,042] | 1,507 [1,486–1,886] | 0 [0–0] | 37.41 [37.15–38.07] | 0 | 3/3 |
| kernel-full | 30 | 3 | 30.05 [30.02–30.07] | 30.31 [30.29–30.32] | 0 [0–0] | 0 [0–0] | 0 [0–0] | 12.86 [7.46–12.96] | 0 | 3/3 |
| kernel-full-kt | 30 | 3 | 0.26 [0.11–0.27] | 0.26 [0.11–0.27] | 140,940 [70,176–164,982] | 121,204 [97,162–191,968] | 0 [0–0] | 0.47 [0.19–0.58] | 0 | 3/3 |
| kernel-sampled-kt | 30 | 3 | 0.13 [0.13–0.37] | 0.13 [0.13–0.37] | 745 [701–986] | 177 [163–343] | 1,627 [930–1,679] | 7.21 [7.16–7.45] | 0 | 3/3 |

### trigger records (rep 0)

- user-sampled stall 5: manual signal=operator observed=0 µs — u user-sampled 5 0
- kernel-full stall 5: manual signal=operator observed=0 µs — u kernel-full 5 0
- kernel-full-kt stall 5: sched_latency signal=kernel observed=32364 µs — in-kernel trigger (20 × run-queue wait ≥ 20000 µs within 100 ms) froze the kernel ring at the onset; picked up 4.828 s later. Last measurement: sched 32363 µs, pid 27435 tid 27435 (stress-ng-cpu) on CPU 3
- kernel-sampled-kt stall 5: sched_latency signal=kernel observed=25056 µs — in-kernel trigger (20 × run-queue wait ≥ 20000 µs within 100 ms) froze the kernel ring at the onset; picked up 4.905 s later. Last measurement: sched 25056 µs, pid 27506 tid 27506 (stress-ng) on CPU 0
- user-sampled stall 30: manual signal=operator observed=0 µs — u user-sampled 30 0
- kernel-full stall 30: manual signal=operator observed=0 µs — u kernel-full 30 0
- kernel-full-kt stall 30: sched_latency signal=kernel observed=21737 µs — in-kernel trigger (20 × run-queue wait ≥ 20000 µs within 100 ms) froze the kernel ring at the onset; picked up 29.782 s later. Last measurement: sched 21737 µs, pid 27746 tid 27746 (stress-ng-cpu) on CPU 7
- kernel-sampled-kt stall 30: sched_latency signal=kernel observed=20007 µs — in-kernel trigger (20 × run-queue wait ≥ 20000 µs within 100 ms) froze the kernel ring at the onset; picked up 29.716 s later. Last measurement: sched 20007 µs, pid 27816 tid 27816 (stress-ng-cpu) on CPU 7
