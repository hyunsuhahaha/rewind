# Experiment Q: trace join results

## Q1: kernel waits joined to spans (median, range over reps)

| features | fault | precision | runs | triggered | verify | trigger after fault (s) | CPU wait found | CPU wait misattributed | I/O wait found | I/O wait misattributed | slow spans | cause named | named & correct | baseline spans blamed |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| base | cpu | thread | 3 | 1/3 | 1/1 | 12.0 (12.0~12.0) | 0.73 (0.73~0.73) | 0.00 (0.00~0.00) | 0.04 (0.04~0.04) | 0.00 (0.00~0.00) | 1539 (1539~1539) | 0.42 (0.42~0.42) | 0.74 (0.74~0.74) | 0.0053 (0.0053~0.0053) |
| base | disk | thread | 3 | 3/3 | 3/3 | 1.0 (1.0~1.0) | 0.24 (0.14~0.28) | 0.01 (0.01~0.01) | 0.05 (0.04~0.10) | 0.00 (0.00~0.00) | 711 (548~737) | 0.52 (0.46~0.53) | 0.99 (0.99~1.00) | 0.0055 (0.0053~0.0060) |
| waits | cpu | thread | 3 | 1/3 | 1/1 | 18.0 (18.0~18.0) | 0.97 (0.97~0.97) | 0.00 (0.00~0.00) | 0.97 (0.97~0.97) | 0.00 (0.00~0.00) | 1792 (1792~1792) | 1.00 (1.00~1.00) | 0.99 (0.99~0.99) | 0.4755 (0.4755~0.4755) |
| waits | cpu | process | 1 | 0/1 | 0/0 | - | - | - | - | - | - | - | - | - |
| waits | disk | thread | 3 | 3/3 | 3/3 | 3.0 (1.0~4.0) | 1.00 (1.00~1.00) | 0.32 (0.25~0.34) | 1.00 (1.00~1.00) | 0.00 (0.00~0.00) | 1027 (867~1163) | 1.00 (1.00~1.00) | 1.00 (1.00~1.00) | 0.4753 (0.4750~0.4753) |
| waits | disk | process | 1 | 1/1 | 1/1 | 1.0 (1.0~1.0) | 1.00 (1.00~1.00) | 0.97 (0.97~0.97) | 3.62 (3.62~3.62) | 0.72 (0.72~0.72) | 818 (818~818) | 1.00 (1.00~1.00) | 1.00 (1.00~1.00) | 0.4750 (0.4750~0.4750) |

Confusion (truth -> REWIND) of slow spans in the fault phase, summed over reps:

- base / cpu / thread: block_io->none 794, cpu_wait->cpu_wait 386, block_io->cpu_wait 165, cpu_wait->none 98, block_io->block_io 96
- base / disk / thread: block_io->block_io 1004, block_io->none 985, block_io->cpu_wait 6, cpu_wait->none 1
- waits / cpu / thread: block_io->block_io 1270, cpu_wait->cpu_wait 507, block_io->cpu_wait 12, cpu_wait->block_io 2, cpu_wait->none 1
- waits / disk / thread: block_io->block_io 3057
- waits / disk / process: block_io->block_io 818

## Q2: flag cost and runtime toggle (median, range over reps)

| condition | runs | spans/s offered | agent CPU % | agent RSS MB | spans held | events received by agent | receiver |
|---|---|---|---|---|---|---|---|
| off | 3 | 951 (941~959) | 1.45 (1.38~1.60) | 122.8 (122.3~123.6) | - | 1112 (1075~1164) | {'404': 123} |
| ingest | 3 | 953 (946~958) | 1.48 (1.48~1.52) | 131.8 (130.5~132.3) | 38120 (37856~38313) | 1139 (1118~1181) | {'200': 123} |
| trigger | 3 | 946 (942~954) | 1.42 (1.42~1.48) | 128.4 (128.3~128.7) | 37820 (37690~38164) | 1142 (1083~1217) | {'200': 123} |
| waits | 3 | 951 (940~955) | 6.08 (6.05~6.18) | 131.1 (130.4~131.9) | 38059 (37584~38184) | 41120 (40851~41769) | {'200': 123} |

Runtime toggle (PATCH /api/control while running):

- rep 1: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
- rep 2: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
- rep 3: {"post_on": 200, "patch_off": 200, "post_off": 404, "held_off": "null", "patch_on": 200, "post_on_again": 200, "audit_entries": 2}
