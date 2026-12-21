# 커널 이력 링: 장애 이전 이력을 커널 안에 두고 트리거 때만 꺼내기 (실험 S, 2026-12-21)

## 문제

- 기존 경로: 커널 정책(임계값·1-in-N 샘플)을 통과한 이벤트를 BPF ring buffer로 **상시 전송** → 에이전트 `readLoop`가 32 MiB rolling buffer에 보관 → 트리거 때 chunk 소유권 이전으로 freeze
- 상시 전송 비용 자체는 작음(실험 E: 정상 시 약 1,070 ev/s, 에이전트 0.05–0.07 core). 비용은 대부분 hook 실행
- 남는 한계
  - 장애 이전 이벤트는 임계값을 넘은 이상치 위주(`design.md` 2.2). "샘플링 전 원본" 보관 불가 — 전부 올리면 0.775 core(실험 E 연속 덤프)
  - 이력 크기·정밀도를 운영 중에 바꿀 수단 없음
- 질문: 이력을 커널 안 덮어쓰기 버퍼에 두고 트리거 때만 꺼내면 (1) 상시 전송 비용이 사라지는지, (2) 같은 메모리로 샘플링 전 원본을 몇 초나 보관할 수 있는지, (3) freeze가 정확한지

## 변경

| 항목 | 내용 |
|---|---|
| 저장소 선택 | `history.store`: `user`(기존, 기본) / `kernel` |
| 기록 방식 | `history.record`: `sampled`(정책 그대로) / `full`(임계값·샘플링 무시, focus 필터는 유지) / `auto`. `full`·`auto`는 `kernel` 저장소에서만 허용 |
| 크기 | `history.kernel_mb`: 뱅크당 MiB. 뱅크 2개 할당, CPU 수로 나눠 CPU당 2의 거듭제곱 슬롯 |
| 조작 | `PATCH /api/control {"history":{...}}`, 대시보드 Controls의 *Pre-incident history*, 플래그 `--history`, `--history-record`, `--kernel-ring-mb`, `--kernel-ring-max-mb`(기본 512, 두 뱅크 합), `--history-auto-target`(기본 60 s), `--kernel-ring auto|on|off` |
| 감사 | 기존 컨트롤 감사 로그(`control-audit.jsonl`)에 버전·actor·reason과 함께 기록. 번들 `capture-stats.json`의 `kernel_ring`, `manifest.loss.notes` |

### 커널 쪽 (`bpf/rewind.bpf.c`, `-DRW_KRING`)

- 맵
  - `kr_rings`: `ARRAY_OF_MAPS`(1칸). 내부 맵 = `ARRAY`(`BPF_F_MMAPABLE|BPF_F_INNER_MAP`, 값 104 B = `struct rw_event`). 에이전트가 원하는 크기로 만들어 끼움 → **프로그램 재로드 없이 크기 변경**
  - `kr_heads`: `{head, done}` × (뱅크 2 × CPU)
- 쓰기: `idx = (bank·ncpu + cpu)·slots + (head mod slots)`
  - `__sync_fetch_and_add(&head, 1)`로 슬롯 예약, 기록 후 `done += 1`
  - 같은 CPU에서 중첩 실행(tp_btf 안 다른 tracepoint 등)도 예약이 겹치지 않음
- 덮어쓰기: 오래된 것부터 자연히 사라짐(ring buffer는 가득 차면 **최신**이 유실 — `design.md` 2.1이 ringbuf를 이력 저장소로 쓰지 않은 이유)
- `kr_on`이면 이벤트가 ring buffer 대신 커널 링으로 감 → 상시 사용자 공간 전송 없음. `kr_full`이면 `should_emit`·TCP 샘플링 우회
- fetch-and-add 원자 연산 → 커널 5.12+. 별도 오브젝트 `rewindkr`로 빌드, 로드 실패·구버전 커널이면 기존 오브젝트로 대체(`history_store.kernel.note`에 이유)
- 오브젝트 선택 `--kernel-ring`: `auto`(기본, `--history kernel`일 때만 링 오브젝트) / `on`(user로 시작해도 링 오브젝트 → 콘솔에서 런타임 전환 가능) / `off`
  - 기본이 링 오브젝트를 싣지 않는 이유: user 모드에서 링 오브젝트가 기존 오브젝트보다 느리게 측정됨(S5, 원인 미규명). 기본 동작은 이 브랜치 이전과 같은 오브젝트
  - 링 오브젝트 없이 `kernel`로 전환하면 422 + 사유, 컨트롤은 롤백·감사 기록
- `struct rw_kr_head`는 64 B로 패딩(CPU별 캐시 라인 분리). 효과는 측정 오차 안(S4)

### Freeze 프로토콜 (`internal/kbpf/kring.go`)

1. 설정 맵의 `kr_bank` 전환 → 이후 기록은 다른 뱅크로
2. 이전 뱅크의 CPU별 `done == head` 대기(최대 20 ms). 남은 예약은 `incomplete`로 세고 해당 슬롯 제외
3. mmap으로 CPU별 `[max(소비 위치, head − slots), head)` 복사
4. head 재확인: 전환 전에 옛 뱅크를 읽은 writer가 복사 중 예약했다면 가장 오래된 슬롯이 덮였을 수 있음 → `h2 − slots` 이전 레코드는 `late_dropped`로 버림
5. CPU별 소비 위치 기록(head를 0으로 돌리지 않음: 늦은 writer와 경쟁 없음)
- 캡처 끝: 다시 전환해 post 뱅크를 같은 방식으로 복사. 두 스냅샷은 시간순 정렬 후 기존 번들 경로(`rolling.Snapshot`, seal/materialize 그대로)
- pre/post 경계 = 뱅크 전환 시각
- post 뱅크 보호
  - full 기록에서 측정 속도로 post 뱅크가 캡처 시간 안에 한 바퀴 돌 것으로 보이면 캡처 동안만 sampled로 기록(`post_record`, 사유는 loss notes)
  - CPU 하나라도 90% 차면 캡처 조기 종료(`kernel_ring_post_bank_full`)
- 커널 저장소에서는 governor 끔(전송 예산 대상 없음)

### auto

- 샘플(1초)마다, 캡처 중 제외, 전환 후 30 s 유지
- sampled → full: (CPU당 슬롯) ÷ (측정된 전체 이벤트 속도 / CPU 수 × 2) ≥ 목표 × 1.5
- full → sampled: 한 바퀴 돈 CPU의 실제 보관 시간 < 목표
- 전환은 감사 대상 아님(설정이 아니라 동작) → `recent_adaptations`와 번들 `adaptations_during_incident`에 기록

### 메모리

- 두 뱅크 = 2 × CPU × 슬롯 × 104 B. BPF 맵 메모리는 에이전트 memory cgroup에 과금(Helm 기본 limit 256Mi 주의)
- 상한: `--kernel-ring-max-mb`(두 뱅크 합) 그리고 노드 MemTotal의 1/4. 넘으면 적용 거부
- 크기·저장소 변경 시 현재 이력은 버려짐(새 링은 빈 상태) — UI가 적용 전 경고

## 측정

### 조건

- 호스트: Windows 11, Docker Desktop WSL2 VM, 커널 `6.18.33.2-microsoft-standard-WSL2`, 8 vCPU, 7.8 GB, clocksource `hyperv_clocksource_tsc_page`
- 에이전트: 브랜치 `feat/kernel-ring`(main `dc1ba9a` 기반, 미커밋 작업본), `rewind-dev` 이미지(golang 1.22, clang 14)에서 빌드, `--privileged --pid=host` 컨테이너
- 공통 플래그: `--no-auto-trigger --keyframes=false --seal=false --capture 5s --cooldown 1s`. 조건별: `--history user`(링 오브젝트, kr_on=0), `--history kernel --history-record sampled|full --kernel-ring-mb 32`
- 부하: `stress-ng --switch 8`(컨텍스트 스위치 집중, 스케줄러 hook 최악 조건) 20 s(S1·S2) / 15 s(S3–S5)
- 반복·순서
  - S1: 조건 4개(none, user-sampled, kernel-sampled, kernel-full) × 3회, 회차마다 순서 회전. 각 에이전트 실행은 부하 후 수동 트리거(부하 8 s 중 2 s 시점)
  - S2: kernel-full, 뱅크당 8/32/128 MiB × 3회
  - S3: user-sampled / user-plain-object(`--kernel-ring=off`) / kernel-sampled, 4쌍, 쌍마다 순서 반전
  - S4: `kr_heads` 패딩 후 kernel-sampled / kernel-full, 4쌍
  - S5: user-sampled(링 오브젝트) / user-plain-object, 6쌍
- 스크립트: `experiments/s_kring.py`(S1·S2), `experiments/s_ab.py`(S3–S5), `experiments/kring-e2e.sh`(기능 점검), 집계 `experiments/s_summarize.py`
- 원자료 라벨: 작업명 "M"으로 기록됨(`runs.jsonl` exp `M1`·`M2` = S1·S2, `ab.jsonl` exp `M3`·`M4-padded`·`M5-object` = S3–S5). 실험 M(탐지·식별, `m_detect_identify.sh`)과 무관
- 원자료: `results/s_kring/runs.jsonl`, `results/s_kring/ab.jsonl`, 집계 `results/s_kring/summary.md`, 테스트 출력 `results/s_kring/go-test.txt`, 기능 점검 `results/kring-e2e/run.txt`

### 측정 방법

- 처리량: stress-ng `switch` bogo ops/s(real time)
- 에이전트 CPU: `/proc/<pid>/stat` utime+stime 차이 ÷ 경과 시간
- BPF 시간: `kernel.bpf_stats_enabled=1`, 에이전트의 프로그램 fd `fdinfo`의 `run_time_ns`·`run_cnt` 차이 (hook을 부른 태스크에 잡히는 비용 — 에이전트 CPU에는 없음)
- seen/kept: 커널 카운터 `seen_total`·`emitted_total` 차이 (kept = 링 또는 ring buffer에 기록된 이벤트)
- freeze: 번들 `capture-stats.json`의 `kernel_ring`(swap 대기, 복사 시간, `late_dropped`, `incomplete`), `rewind verify` 결과
- 보관 시간(S2): status `history_store.kernel`의 CPU별 (지금 − 가장 오래된 레코드 시각), 부하 중 2초마다, 마지막 표본

### 결과

값은 중앙값 [최소–최대].

**S1 비용 (각 n=3)**

| 조건 | switch ops/s | 에이전트 CPU core | BPF CPU core | BPF ns/호출 | kept/s | 사용자 공간 수신 |
|---|---|---|---|---|---|---|
| 에이전트 없음 | 870,622 [765,350–876,570] | – | – | – | – | – |
| user-sampled | 818,003 [777,589–821,752] | 0.084 [0.064–0.086] | 0.675 [0.645–0.689] | 256 [255–261] | 887 [883–891] | 17,902 |
| kernel-sampled | 551,763 [434,538–671,892] | 0.006 [0.006–0.013] | 0.654 [0.544–0.667] | 374 [312–389] | 774 [691–778] | 6 |
| kernel-full | 560,127 [511,760–667,466] | 0.005 [0.003–0.014] | 1.238 [1.148–1.249] | 707 [539–771] | 1,119,556 [1,022,887–1,332,750] | 4 |

- 주의: kernel-sampled 1회차(434,538)는 같은 VM에서 단위 테스트 컴파일과 겹침. S1의 처리량 차이는 아래 S3(교차 A/B)에서 재현되지 않음

**S3 교차 A/B (각 n=4, 쌍마다 순서 반전)**

| 조건 | switch ops/s | BPF CPU core | BPF ns/호출 | 에이전트 CPU core |
|---|---|---|---|---|
| user-sampled (링 오브젝트) | 540,133 [485,468–597,345] | 0.651 [0.637–0.654] | 385 [343–414] | 0.127 [0.111–0.143] |
| user-plain-object | 711,340 [512,650–757,884] | 0.694 [0.650–0.707] | 307 [286–402] | 0.088 [0.085–0.159] |
| kernel-sampled | 854,145 [465,696–919,368] | 0.691 [0.625–0.700] | 252 [236–430] | 0.005 [0.003–0.024] |

- 쌍별: kernel-sampled가 4쌍 중 3쌍에서 가장 빠름, 1쌍에서 가장 느림

**S4 패딩 후 sampled vs full (각 n=4)**

| 조건 | switch ops/s | BPF CPU core | BPF ns/호출 | 에이전트 CPU core |
|---|---|---|---|---|
| kernel-sampled | 732,201 [400,716–793,116] | 0.683 [0.626–0.685] | 292 [269–498] | 0.004 [0.002–0.007] |
| kernel-full | 581,604 [556,683–656,367] | 1.223 [1.112–1.246] | 675 [577–686] | 0.005 [0.003–0.007] |

- 쌍별: full이 4쌍 중 3쌍에서 느림(−19 %, −19 %, −17 %), 1쌍은 sampled 쪽 이상치(400,716)

**S5 링 오브젝트 vs 기존 오브젝트, 둘 다 user 저장소 (각 n=6)** — 원자료 `ab.jsonl`의 `S5-object`

| 조건 | switch ops/s | BPF CPU core | BPF ns/호출 | 에이전트 CPU core |
|---|---|---|---|---|
| user-sampled (링 오브젝트) | 615,891 [411,490–792,760] | 0.659 [0.584–0.687] | 335 [269–450] | 0.119 [0.069–0.159] |
| user-plain-object | 759,628 [528,254–963,784] | 0.699 [0.674–0.719] | 287 [230–400] | 0.091 [0.061–0.122] |

- 기존 오브젝트가 6쌍 중 5쌍에서 빠름. 쌍별 ops/s(링/기존): 793k/840k, 411k/804k, 636k/715k, 596k/964k, 453k/528k, 716k/630k

**S1 freeze (부하 중 수동 트리거, 각 n=3)**

| 조건 | pre s | post s | 이벤트 | pre 레코드 | swap 대기 µs | pre 복사 ms | post 복사 ms | late_dropped | incomplete | post 기록 | verify |
|---|---|---|---|---|---|---|---|---|---|---|---|
| user-sampled | 27.36 | 5.73 | 38,277 | – | – | – | – | – | – | – | 3/3 |
| kernel-sampled | 27.36 | 5.73 | 33,395 | 17,508 | 25 [23–26] | 1.9 [1.3–14.5] | 11.5 [1.4–93.4] | 0 | 0 | sampled | 3/3 |
| kernel-full | 0.67 [0.51–1.29] | 5.53 | 270,970 | 262,144 | 24 [23–26] | 150.1 [148.7–643.8] | 0.7 [0.7–1.3] | 0 | 0 | sampled(자동 강등) | 3/3 |

- kernel-full의 post는 3회 모두 sampled로 강등(측정 속도에서 post 뱅크 보관 0.1 s < 캡처 5 s)
- 기능 점검(`kring-e2e.sh`, 저부하): user → kernel sampled(8 MiB) → full → 2 MiB 크기 변경 → auto(32 MiB) → user. 번들 3개 모두 verify 통과, `late_dropped`·`incomplete`·`post_before_swap` 0, full 번들 이벤트 6,182(sampled 388)

**S2 full 기록 보관 시간 (각 n=3, 부하 중 마지막 표본)**

| 뱅크당 MiB | 커널 메모리 MiB(두 뱅크) | CPU당 레코드 | seen/s | 보관 s (가장 짧은 CPU) | 보관 s (가장 긴 CPU) |
|---|---|---|---|---|---|
| 8 | 13 | 8,192 | 1,189,005 [802,733–1,593,938] | 0.158 [0.067–0.286] | 0.172 [0.075–0.297] |
| 32 | 52 | 32,768 | 719,130 [468,020–821,568] | 0.443 [0.419–0.778] | 0.652 [0.588–1.152] |
| 128 | 208 | 131,072 | 1,213,398 [1,155,303–1,509,815] | 0.883 [0.827–0.986] | 1.007 [0.916–1.120] |

### 해석

사실
- 커널 저장소에서 사용자 공간 수신은 실행당 4–869건(트리거 후 포함) → 상시 전송 소멸. 에이전트 CPU 0.084 → 0.006 core(S1), 0.127 → 0.005(S3)
- BPF 시간은 sampled 두 저장소 모두 약 0.65–0.69 core. 커널 저장소가 hook 비용을 늘리거나 줄였다는 근거 없음(S1·S3 순위 뒤바뀜, 같은 조건 안 변동 ±30 %)
- full 기록: BPF CPU 약 1.8배(0.68 → 1.22 core, S4), 처리량 쌍별 −17 – −19 %
- full 기록 보관 시간: 초당 약 100만 이벤트에서 뱅크당 128 MiB로 약 1초. 측정된 보관 ≈ 용량 ÷ 속도(계산식과 같은 크기)
- freeze: swap 대기 약 25 µs, `late_dropped`·`incomplete` 0(모든 실행), verify 전부 통과. full pre 26만 건 복사 150 ms(최대 644 ms, 부하로 에이전트가 CPU를 못 받은 회차)
- 링 오브젝트(kr_on=0) vs 기존 오브젝트, user 저장소: 기존이 6쌍 중 5쌍에서 빠름

추론
- 이 머신·부하에서 sampled 기록의 지배 비용은 hook 실행, 전송 경로 아님 → 커널 저장소의 이득은 에이전트 CPU(약 0.08 core)와 상시 전송 제거에 한정
- full 기록의 추가 비용은 매 이벤트 레코드 구성·104 B 기록(sampled는 대부분 구성 전에 탈락). 캐시 라인 패딩으로 줄지 않음 → 공유 head가 원인 아님
- full 기록은 스위치 폭주 노드에서 "초 단위 미만" 원본 이력. 장시간 원본 보관용 아님. 이벤트율 수천/s 수준(저부하 e2e: 60–220 ev/s)이면 32 MiB로 수십 분 → `auto`가 의도한 영역
- S5 차이의 원인은 미규명(오브젝트 코드 배치, JIT 결과, VM 노이즈 후보). 그래서 기본값은 링 오브젝트를 싣지 않음

### 한계

- 단일 호스트, 가상화(WSL2) VM, 같은 조건 안 처리량 변동 최대 2배 → 처리량 비교는 쌍별 순위로만 해석, 크기 수치 주장 없음
- 부하는 합성(stress-ng switch) 하나. 실제 워크로드, block·TCP 위주 부하, 이벤트율 수천/s 구간의 `auto` 전환은 측정 안 함(전환 동작은 e2e에서 기능만 확인)
- CPU 수가 많은 노드(메모리 = CPU 수 비례), 커널 5.12–6.x 다른 버전의 verifier 통과는 이 VM(6.18)에서만 확인
- 메모리: BPF 맵 memlock은 status로 보이지만 cgroup 과금·OOM 상호작용은 측정 안 함
- 링 오브젝트가 user 모드에서 느린 원인(S5) 미규명
- full 기록의 post 구간은 고부하에서 sampled로 강등됨 → "트리거 후에도 원본"은 보장 아님
- freeze 복사는 Run 고루틴이 `r.mu`를 잡은 채 수행 → 복사 동안(최대 644 ms 관측) status·metrics 응답 지연

## 장애 주입 비교 (실험 T, 2026-12-21)

### 질문

- 장애로 에이전트가 멈추거나 CPU를 거의 못 받을 때, 트리거 직전 이벤트를 어느 저장소가 더 많이 남기는지
- 실험 S는 정상 부하의 비용·freeze 정확성만 측정 → 커널 저장소의 장애 시 이득은 미측정 상태였음

### 조건

- 호스트: 실험 S와 같음(WSL2 VM, 커널 6.18.33.2, 8 vCPU). 부하 `stress-ng --switch 8` 실행 내내
- 저장소 × 기록 4조건
  - `user-sampled`: `--history user --kernel-ring=off`(기본 배포)
  - `kernel-sampled`: `--history kernel --history-record sampled`, 뱅크당 32 MiB
  - `user-full`: `--history user --kernel-ring=off` + 정책 "sched·block 전부 기록"(임계값 0, 1-in-1). governor 활성(운영과 같음)
  - `kernel-full`: `--history kernel --history-record full`, 뱅크당 32 MiB
  - BPF ring buffer: 기본 8 MiB
- 장애 4종: `none`, `stall5`·`stall30`(에이전트 SIGSTOP 5·30 s 후 SIGCONT, 즉시 트리거), `throttle10`(100 ms마다 10 ms만 실행하도록 SIGSTOP/SIGCONT 반복, 10 s 뒤 throttle 상태에서 트리거)
- 실행마다 에이전트 새로 시작, 기준 구간 6 s 뒤 장애. 조건 순서 반복마다 뒤집음. n = 3

### 측정 방법

- 시각은 모두 CLOCK_MONOTONIC(이벤트 타임스탬프와 같은 시계). T0 장애 시작, F freeze(`manifest.observation.pre.to_mono_ns`)
- `pre-events.jsonl.gz`에서
  - onset: [T0, T0+1 s] 이벤트 수
  - last: [F−1 s, F] 이벤트 수
  - empty: T0–F 사이 이벤트 0건인 1초 구간 수
  - 보관 길이: F − 가장 오래된 이벤트
- 기준 속도(ref): 장애 직전 에이전트가 측정한 값. sampled는 남긴 ev/s(`emitted_per_s`), full은 측정된 전체 ev/s(`seen_per_s`)
- 손실: `manifest.loss.kernel_ringbuf_lost`. 번들마다 `rewind verify`
- 스크립트 `experiments/t_fault.py`, 요약 `experiments/t_summarize.py`. 원자료 `results/t_fault/`(runs.jsonl, summary.md, meta*.json, agent.log)

### 결과

중앙값 [최소–최대], n = 3. 전 번들 verify 통과(48/48)

| 조건 | 장애 | ref ev/s | onset 1 s | last 1 s | last ÷ ref | empty s | 보관 s | 커널 손실 |
|---|---|---|---|---|---|---|---|---|
| user-sampled | stall30 | 625 [590–948] | 704 [573–1,146] | 786 [727–933] | 1.16 [0.98–1.33] | 0 [0–0] | 37.5 [37.2–37.6] | 0 |
| kernel-sampled | stall30 | 735 [711–884] | 858 [672–951] | 853 [775–899] | 1.09 [0.97–1.22] | 0 [0–0] | 37.1 [37.1–37.2] | 0 |
| user-full | stall30 | 872,010 [719,813–1,250,762] | 3,442 [1,476–4,528] | 35 [12–1,771] | 0.000 | 13 [0–16] | 35.1 [34.8–35.1] | 72,145 [0–76,635] |
| kernel-full | stall30 | 1,319,843 [830,213–1,390,690] | 0 [0–0] | 262,144 [262,144–262,144] | 0.20 [0.19–0.32] | 29 [29–29] | 0.39 [0.31–0.74] | 0 |
| user-full | stall5 | 1,314,963 [1,265,632–1,325,689] | 1,601 [1,297–1,902] | 1,547 [1,022–1,834] | 0.001 | 0 [0–0] | 9.7 [9.5–10.1] | 52,471 [0–102,186] |
| kernel-full | stall5 | 1,361,700 [1,142,011–1,510,404] | 0 [0–0] | 262,144 [262,143–262,144] | 0.19 [0.17–0.23] | 4 [4–4] | 0.40 [0.23–0.49] | 0 |
| user-full | throttle10 | 1,308,159 [1,192,598–1,782,231] | 1,701 [901–1,974] | 1,589 [1,570–1,848] | 0.001 | 0 [0–0] | 14.7 [14.6–15.2] | 0 |
| kernel-full | throttle10 | 1,401,395 [785,500–1,622,023] | 0 [0–0] | 262,144 [254,898–262,144] | 0.19 [0.16–0.33] | 9 [9–9] | 0.81 [0.57–1.05] | 0 |

- sampled 두 조건: `stall5`·`stall30`·`throttle10` 모두 empty 0, last ÷ ref 0.87–1.33, 손실 0. 장애 없는 경우와 구별 안 됨(전체 표 `results/t_fault/summary.md`)
- user-full: 기준 구간 6 s 안에 governor 4–5단계 도달 → 실제 기록 1,500–5,000 ev/s(측정 이벤트의 0.1–0.4 %)
- user-full `stall30`: 3회 중 2회 장애 약 14 s 뒤부터 기록 0(ring buffer 포화), 마지막 13–16 s 공백. 나머지 1회 공백·손실 0
- user-full `stall5`의 손실 0–102,186건: 1초 단위 공백 없음 → 손실 시점은 장애 구간 밖으로 보이나 이 측정으로는 위치 미특정
- kernel-full: last 1 s = 링 용량(8 CPU × 32,768) 그대로, 보관 0.3–1.0 s → 장애 시작 부분(onset)은 모든 실행에서 0
- 트리거 → freeze: sampled 0.003–0.20 s. kernel-full 장애 없음 0.11 s, `throttle10`에서 0.50–0.77 s
- 프로토콜 차이: full × `throttle10` 첫 실행 6회는 throttle을 번들 저장 끝까지 유지 → 저장이 90 s 안에 끝나지 않아 실패(`failed-throttle-v1.jsonl`). capture 종료(트리거 + 6 s)에 throttle을 푸는 스크립트로 다시 실행해 표에 반영. sampled × `throttle10`은 첫 방식(저장 끝까지 throttle)으로 성공한 결과

### 해석

사실
- 기본 기록(sampled)에서는 30 s 정지·10 % CPU 10 s에도 두 저장소 모두 손실 0, 이력 동일
- user 저장소가 잃은 경우는 기록량이 governor 상한(5,000 ev/s) 근처이고 정지가 길 때(30 s)뿐. 잃은 부분은 트리거에 가장 가까운 구간
- kernel-full은 트리거 직전 1초 미만을 원본 그대로 남기고, 그 이전은 전부 덮어씀

추론
- 8 MiB ring buffer(레코드 약 112 B, 약 75,000건)는 sampled 속도(600–1,000 ev/s)에서 약 75–125 s 분량 → 이보다 짧은 정지에서는 커널 저장소의 이득이 생길 수 없음(계산, 75 s 이상 정지는 미측정)
- 이득이 나는 영역: 기록량 × 정지 시간 > 8 MiB. 예) governor 상한 근처 기록 + 15 s 이상 정지. 이때 user는 트리거 직전을, kernel-full은 장애 시작부를 잃음 → 둘이 남기는 구간이 반대
- 트리거를 에이전트가 내리는 한, 커널 링은 "에이전트가 돌아온 시점 직전"만 보존. 장애 시작부를 원본으로 남기려면 BPF 안에서 조건을 보고 직접 뱅크를 바꾸는 트리거가 필요(미구현)
- 현재 근거로는 커널 저장소를 기본값으로 바꿀 이유 없음

### 한계

- SIGSTOP은 에이전트 장애의 단순 모형. 실제 기아(메모리 회수, I/O 대기, 부분적 스케줄링)와 다를 수 있음
- 메모리 압박, OOM kill, 에이전트 크래시 미측정. 크래시 시 맵은 fd와 함께 해제 → 커널 링도 사라짐(설계상 추론, 미측정)
- 정지 30 s까지만. sampled에서 ring buffer가 넘칠 75 s 이상 정지 미측정
- 커널 링 32 MiB 한 크기, 부하 1종, 단일 VM, n = 3
- kernel-full의 트리거 → freeze 0.11 s(장애 없음)의 원인 미분석
