# Experiment Q: trace join results

## Q1: kernel waits joined to spans (median, range over reps)

| features | fault | precision | runs | triggered | verify | trigger after fault (s) | CPU wait found | CPU wait misattributed | I/O wait found | I/O wait misattributed | slow spans | cause named | named & correct | baseline spans blamed |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| base | cpu | thread | 3 | 2/3 | 2/2 | 6.5 (3.0~10.0) | 0.80 (0.76~0.83) | 0.00 (0.00~0.00) | 0.04 (0.03~0.04) | 0.00 (0.00~0.00) | 936 (604~1269) | 0.59 (0.47~0.70) | 0.66 (0.62~0.70) | 0.0043 (0.0043~0.0043) |
| base | disk | thread | 3 | 3/3 | 3/3 | 2.0 (1.0~3.0) | 0.24 (0.00~0.45) | 0.03 (0.01~1.00) | 0.07 (0.07~0.10) | 0.00 (0.00~0.00) | 730 (619~861) | 0.53 (0.49~0.53) | 0.99 (0.99~1.00) | 0.0045 (0.0035~0.0063) |
| waits | cpu | thread | 3 | 0/3 | 0/0 | - | - | - | - | - | - | - | - | - |
| waits | disk | thread | 3 | 3/3 | 3/3 | 2.0 (1.0~3.0) | 1.00 (1.00~1.00) | 0.25 (0.24~0.43) | 1.00 (1.00~1.00) | 0.00 (0.00~0.00) | 770 (754~880) | 1.00 (1.00~1.00) | 1.00 (1.00~1.00) | 0.4753 (0.4753~0.4753) |
| ring | cpu | thread | 3 | 2/3 | 2/2 | 11.5 (11.0~12.0) | 0.91 (0.91~0.92) | 0.01 (0.01~0.01) | 0.97 (0.97~0.97) | 0.00 (0.00~0.00) | 1032 (935~1129) | 1.00 (1.00~1.00) | 0.99 (0.99~0.99) | 0.4504 (0.4502~0.4506) |
| ring | disk | thread | 3 | 3/3 | 3/3 | 1.0 (1.0~2.0) | 1.00 (1.00~1.00) | 0.26 (0.21~0.30) | 1.00 (1.00~1.00) | 0.00 (0.00~0.00) | 699 (649~853) | 1.00 (1.00~1.00) | 1.00 (1.00~1.00) | 0.4505 (0.4502~0.4510) |

Confusion (truth -> REWIND) of slow spans in the fault phase, summed over reps:

- base / cpu / thread: block_io->none 769, cpu_wait->cpu_wait 583, block_io->cpu_wait 340, block_io->block_io 104, cpu_wait->none 77
- base / disk / thread: block_io->block_io 1139, block_io->none 1067, block_io->cpu_wait 4
- waits / disk / thread: block_io->block_io 2403, cpu_wait->cpu_wait 1
- ring / cpu / thread: block_io->block_io 1315, cpu_wait->cpu_wait 724, block_io->cpu_wait 21, cpu_wait->block_io 2, cpu_wait->none 2
- ring / disk / thread: block_io->block_io 2201

## Q2: flag cost and runtime toggle (median, range over reps)

| condition | runs | spans/s offered | agent CPU % | BPF kernel CPU % | agent RSS MB | spans held | events received by agent | receiver |
|---|---|---|---|---|---|---|---|---|
| off | 3 | 975 (966~976) | 1.98 (1.73~2.30) | 1.86 (1.81~2.02) | 128.4 (126.9~129.3) | - | 1162 (1143~1180) | {'404': 123} |
| ingest | 3 | 976 (969~983) | 2.27 (1.75~2.35) | 1.94 (1.84~1.97) | 134.2 (121.7~134.5) | 39049 (38758~39304) | 1184 (1133~1192) | {'200': 123} |
| trigger | 3 | 974 (973~980) | 1.88 (1.73~1.95) | 1.83 (1.77~1.89) | 134.4 (130.5~136.2) | 38965 (38907~39199) | 1149 (1138~1156) | {'200': 123} |
| waits | 3 | 981 (977~983) | 7.75 (7.72~12.57) | 3.60 (3.57~6.19) | 135.7 (133.5~136.1) | 39233 (39069~39318) | 44766 (44307~63004) | {'200': 123} |
| ring | 3 | 980 (976~982) | 2.02 (1.98~2.27) | 2.27 (2.26~2.38) | 134.6 (133.7~137.3) | 39185 (39029~39281) | 1131 (1099~1158) | {'200': 123} |

Runtime toggle (PATCH /api/control while running):

- rep 1: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
- rep 2: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
- rep 3: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
