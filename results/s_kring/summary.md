## S1 overhead (n per condition: {'none': 3, 'user-sampled': 3, 'kernel-sampled': 3, 'kernel-full': 3} )

| condition | switch ops/s | vs no agent | agent CPU cores | BPF CPU cores | BPF ns/run | seen/s | kept/s | user-space received |
|---|---|---|---|---|---|---|---|---|
| none | 870,622 [765,350–876,570] | | | | | | | |
| user-sampled | 818,003 [777,589–821,752] | -6.0% [-10.7%–-5.6%] | 0.084 [0.064–0.086] | 0.675 [0.645–0.689] | 256 [255–261] | 1,637,866 [1,560,976–1,644,493] | 887 [883–891] | 17,902 [17,808–19,404] |
| kernel-sampled | 551,763 [434,538–671,892] | -36.6% [-50.1%–-22.8%] | 0.006 [0.006–0.013] | 0.654 [0.544–0.667] | 374 [312–389] | 1,102,484 [873,417–1,342,680] | 774 [691–778] | 6 [4–869] |
| kernel-full | 560,127 [511,760–667,466] | -35.7% [-41.2%–-23.3%] | 0.005 [0.003–0.014] | 1.238 [1.148–1.249] | 707 [539–771] | 1,119,556 [1,022,887–1,332,750] | 1,119,556 [1,022,887–1,332,750] | 4 [4–646] |

## S1 freeze (manual trigger under load)

| condition | pre s | post s | events | end | pre records | swap wait µs | pre copy ms | post copy ms | late dropped | incomplete | post record | verify |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| user-sampled | 27.36 [27.36–27.52] | 5.73 [5.66–5.74] | 38,277 [37,864–40,120] | capture_duration_elapsed | – | – | – | – | – | – | – | 3/3 |
| kernel-sampled | 27.36 [27.32–27.42] | 5.73 [5.66–5.99] | 33,395 [27,553–34,380] | capture_duration_elapsed | 17,508 [15,400–20,666] | 25 [23–26] | 1.9 [1.3–14.5] | 11.5 [1.4–93.4] | 0 [0–0] | 0 [0–0] | sampled | 3/3 |
| kernel-full | 0.67 [0.51–1.29] | 5.53 [5.37–5.68] | 270,970 [270,338–280,120] | capture_duration_elapsed | 262,144 [262,144–262,144] | 24 [23–26] | 150.1 [148.7–643.8] | 0.7 [0.7–1.3] | 0 [0–0] | 0 [0–0] | sampled | 3/3 |

## S2 retention, kernel-full under the same load

| kernel_mb / bank | kernel memory MiB (both banks) | records/CPU | seen/s | held s (shortest CPU) | held s (longest CPU) | capacity ÷ seen/s (all CPUs) |
|---|---|---|---|---|---|---|
| 8 | 13 [13–13] | 8,192 [8,192–8,192] | 1,189,005 [802,733–1,593,938] | 0.158 [0.067–0.286] | 0.172 [0.075–0.297] | 0.055 [0.041–0.082] |
| 32 | 52 [52–52] | 32,768 [32,768–32,768] | 719,130 [468,020–821,568] | 0.443 [0.419–0.778] | 0.652 [0.588–1.152] | 0.365 [0.319–0.560] |
| 128 | 208 [208–208] | 131,072 [131,072–131,072] | 1,213,398 [1,155,303–1,509,815] | 0.883 [0.827–0.986] | 1.007 [0.916–1.120] | 0.864 [0.695–0.908] |

## S3 alternating A/B (load only, 15 s, order alternated per pair)

| condition | n | switch ops/s | BPF CPU cores | BPF ns/run | agent CPU cores |
|---|---|---|---|---|---|
| user-sampled | 4 | 540,133 [485,468–597,345] | 0.651 [0.637–0.654] | 385 [343–414] | 0.127 [0.111–0.143] |
| user-plain-object | 4 | 711,340 [512,650–757,884] | 0.694 [0.650–0.707] | 307 [286–402] | 0.088 [0.085–0.159] |
| kernel-sampled | 4 | 854,145 [465,696–919,368] | 0.691 [0.625–0.700] | 252 [236–430] | 0.005 [0.003–0.024] |

per pair switch ops/s: {0: {'user-sampled': 532574, 'user-plain-object': 678713, 'kernel-sampled': 828329}, 1: {'kernel-sampled': 919368, 'user-plain-object': 757884, 'user-sampled': 597345}, 2: {'user-sampled': 547692, 'user-plain-object': 743966, 'kernel-sampled': 879960}, 3: {'kernel-sampled': 465696, 'user-plain-object': 512650, 'user-sampled': 485468}}

## S4 alternating A/B after padding kr_heads to a cache line

| condition | n | switch ops/s | BPF CPU cores | BPF ns/run | agent CPU cores |
|---|---|---|---|---|---|
| kernel-sampled | 4 | 732,201 [400,716–793,116] | 0.683 [0.626–0.685] | 292 [269–498] | 0.004 [0.002–0.007] |
| kernel-full | 4 | 581,604 [556,683–656,367] | 1.223 [1.112–1.246] | 675 [577–686] | 0.005 [0.003–0.007] |

per pair switch ops/s: {0: {'kernel-sampled': 760301, 'kernel-full': 590967}, 1: {'kernel-full': 572241, 'kernel-sampled': 704101}, 2: {'kernel-sampled': 793116, 'kernel-full': 656367}, 3: {'kernel-full': 556683, 'kernel-sampled': 400716}}

## S5 ring object vs plain object, both user store

| condition | n | switch ops/s | BPF CPU cores | BPF ns/run | agent CPU cores |
|---|---|---|---|---|---|
| user-sampled | 6 | 615,891 [411,490–792,760] | 0.659 [0.584–0.687] | 335 [269–450] | 0.119 [0.069–0.159] |
| user-plain-object | 6 | 759,628 [528,254–963,784] | 0.699 [0.674–0.719] | 287 [230–400] | 0.091 [0.061–0.122] |

per pair switch ops/s: {0: {'user-sampled': 792760, 'user-plain-object': 840086}, 1: {'user-plain-object': 804306, 'user-sampled': 411490}, 2: {'user-sampled': 636155, 'user-plain-object': 714950}, 3: {'user-plain-object': 963784, 'user-sampled': 595626}, 4: {'user-sampled': 452626, 'user-plain-object': 528254}, 5: {'user-plain-object': 629536, 'user-sampled': 715682}}
