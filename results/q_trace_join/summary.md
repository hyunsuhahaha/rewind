# Experiment Q: trace join results

## Q1: kernel waits joined to spans (median, range over reps)

| fault | precision | runs | triggered | verify | trigger after fault (s) | CPU wait found | CPU wait misattributed | I/O wait found | slow spans | cause named | named & correct | baseline spans blamed |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| cpu | thread | 3 | 2/3 | 2/2 | 8.5 (4.0~13.0) | 0.80 (0.77~0.82) | 0.00 (0.00~0.00) | 0.03 (0.02~0.03) | 1097 (795~1399) | 0.46 (0.41~0.51) | 0.76 (0.71~0.81) | 0.0048 (0.0043~0.0053) |
| cpu | process | 3 | 2/3 | 2/2 | 6.0 (5.0~7.0) | 1.00 (1.00~1.00) | 0.79 (0.76~0.81) | 0.07 (0.03~0.11) | 1025 (900~1150) | 0.81 (0.81~0.81) | 0.41 (0.40~0.42) | 0.0047 (0.0040~0.0055) |
| disk | thread | 3 | 3/3 | 3/3 | 5.0 (4.0~5.0) | 0.25 (0.21~0.26) | 0.00 (0.00~0.01) | 0.07 (0.04~0.08) | 1183 (1080~1264) | 0.40 (0.39~0.44) | 0.99 (0.99~0.99) | 0.0055 (0.0040~0.0060) |
| disk | process | 3 | 3/3 | 3/3 | 3.0 (1.0~4.0) | 1.00 (1.00~1.00) | 0.96 (0.90~0.98) | 0.28 (0.26~0.35) | 949 (892~1170) | 0.81 (0.66~0.89) | 1.00 (0.98~1.00) | 0.0053 (0.0047~0.0055) |

Confusion (truth -> REWIND) of slow spans in the fault phase, summed over reps:

- cpu / thread: block_io->none 1072, cpu_wait->cpu_wait 686, block_io->cpu_wait 230, cpu_wait->none 140, block_io->block_io 66
- cpu / process: block_io->cpu_wait 979, cpu_wait->cpu_wait 650, block_io->none 352, cpu_wait->none 41, block_io->block_io 28
- disk / thread: block_io->none 2089, block_io->block_io 1429, block_io->cpu_wait 9
- disk / process: block_io->block_io 2350, block_io->none 643, block_io->cpu_wait 18

## Q2: flag cost and runtime toggle (median, range over reps)

| condition | runs | spans/s offered | agent CPU % | agent RSS MB | spans held | receiver |
|---|---|---|---|---|---|---|
| off | 3 | 946 (941~961) | 1.38 (1.35~1.40) | 123.1 (120.7~123.7) | - | {'404': 123} |
| ingest | 3 | 950 (946~952) | 1.45 (1.45~1.45) | 128.4 (128.2~128.8) | 38011 (37824~38080) | {'200': 123} |
| trigger | 3 | 954 (949~956) | 1.48 (1.45~1.50) | 129.1 (126.7~130.4) | 38180 (37952~38232) | {'200': 123} |

Runtime toggle (PATCH /api/control while running):

- rep 1: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
- rep 2: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
- rep 3: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
