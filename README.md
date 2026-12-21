<h1 align="center">REWIND</h1>
<p align="center"><b>장애 당시의 노드 상황을 사후에 재현하기 위한 eBPF 기반 기록기</b><br>
평상시 커널 안 집계 위주로 상시 실행 · 장애 감지 시 전후의 커널 이벤트와 프로세스·소켓·cgroup 상태 보존<br>
장애 중엔 증거를 얼려 두고, 끝난 뒤에 풀어서 분석. 기록하느라 장애를 키우지 않음 (<a href="#장애-중엔-얼려-두고-끝난-뒤에-푼다-raw-seal">raw seal</a>)<br>
<sub>상시 비용은 환경에 크게 좌우됨: WSL2 p95 +6.4%, VirtualBox k3s VM 처리량 −58% (아래 관측 오버헤드). 그 VM은 시계 장치가 느린 acpi_pm이었고, 시계 장치가 느리면 스케줄러 hook이 run queue 시계를 쓰도록 고쳤음(WSL 재현에서 커널 비용 −67%, VM 재측정 전: <a href="docs/clocksource.md">clocksource.md</a>)</sub></p>

<p align="center">
  <img src="docs/img/rewind.gif" alt="장애 구간을 되감으며 소켓·프로세스 테이블을 재구성하는 화면" width="900"><br>
  <sub>장애 구간 되감기: 트리거 56초 전 → 이후 20초, 각 시점의 프로세스·소켓 테이블 (키프레임 + tcp_state 이벤트로 재구성)</sub>
</p>

---

## 문제

사후 분석에 필요한 건 장애 당시의 개별 증거(대기한 태스크, 스로틀링된 cgroup, 쌓인 소켓). 기존 방식의 한계:

| 방법 | 한계 |
|---|---|
| 메트릭 수집 | 분 단위 평균·집계만 남음. PID, 소켓, 지연 분포 등 개별 증거 없음 |
| 장애 후 `/proc` 수집 | 이미 지난 상황. CPU 포화 상태에서는 프로세스 5,000개 스냅샷 1회에 301 ms(p95), 수집 자체가 부하 |
| 모든 이벤트 상시 기록 | 같은 hook 기준 CPU 0.775코어, 워크로드 p95 +57% |

REWIND의 접근:

- 평상시: 커널 안에서 집계, 임계값을 넘는 이벤트만 전송. 최근 2분은 고정 크기 메모리 버퍼에 보관
- 장애 감지 시: 버퍼를 복사 없이 분리, 해당 유형만 정밀 기록
- 장애 중: 증거를 메모리에 있는 그대로 얼려 둠. 정리·분석은 장애가 끝난 뒤에 풀어서 함

## 동작

<p align="center"><img src="docs/img/how-it-works.svg" alt="동작 타임라인" width="900"></p>

| 단계 | 내용 |
|---|---|
| Normal | sched·block·tcp hook의 커널 내 log2 히스토그램, 임계값 초과 이벤트만 ring buffer로 전송. 2초마다 BPF iterator로 프로세스·TCP 소켓·cgroup 테이블 수집, 행 단위 델타로 저장 |
| Trigger | PSI, run-queue 지연 p99, block 지연 p99, 재전송률을 1초마다 기준선 대비 판정 (연속 3–4윈도, 히스테리시스, cooldown). 수동 트리거 지원 |
| Incident | 해당 카테고리(cpu/disk/network)만 임계값 하향·샘플링 확대. 키프레임 1초 주기 |
| Seal | 증거를 정리하지 않고 그대로 얼려 파일 하나에 저장. 디스크가 포화면 풀릴 때까지 메모리에 들고 있음 ([raw seal](#장애-중엔-얼려-두고-끝난-뒤에-푼다-raw-seal)) |
| Bundle | 장애가 끝나 노드가 한가해지면 얼린 증거를 풀어 번들로 복원(조회하면 즉시). 이벤트(pre/post), 상태 키프레임, 1초 신호, 분석 결과, manifest + sha256 |
| 조사 | 원인 후보별 지지·반대 증거, fact/inference 구분, 근거 부족 시 Unknown. 장애 구간 임의 시점의 소켓·프로세스 테이블 재구성 |

## 구조

<p align="center"><img src="docs/img/architecture.svg" alt="구조" width="900"></p>

## 장애 중엔 얼려 두고, 끝난 뒤에 푼다 (raw seal)

관측 도구가 장애를 기록하느라 CPU와 디스크를 쓰면, 그 자체가 장애를 더 키웁니다(관찰자 효과).

예전의 REWIND가 그랬습니다. 장애를 감지하면 그 자리에서 증거를 정리했습니다. 메모리에 쌓인 이벤트 수십만 개를 JSON으로 바꾸고, 압축하고, 분석까지 했습니다. 이 모든 일이 장애가 한창인 노드에서 일어났습니다.

지금은 장애 중에 증거를 정리하지 않습니다. 메모리에 있는 그대로 얼려서 파일 하나에 담기만 합니다. 이 과정은 0.1초면 끝납니다. 얼린 증거를 풀어 번들로 복원하는 일은 장애가 끝나 노드가 한가해진 뒤에 합니다. 누가 그 장애를 열어 보면 그때 바로 복원하기도 합니다. 복원한 번들은 그 자리에서 정리했을 때와 바이트 단위로 같습니다. 증거는 그대로 두고 비용이 드는 시점만 장애 뒤로 옮긴 것입니다.

장애가 디스크 포화라면 얼린 증거를 디스크에 쓰는 것조차 부담입니다. 그때는 증거를 메모리에 얼린 채로 들고 있다가, 디스크가 풀리면 씁니다. 그래서 캡처가 끝나는 순간 무엇이 포화됐는지 보고 방식을 고릅니다(`--seal-mode auto`).

| 캡처가 끝날 때 노드 상태 | 얼린 증거를 어떻게 하나 |
|---|---|
| CPU 포화, 또는 포화 없음 | 바로 파일로 씀 (CPU를 가장 적게 씀) |
| 디스크 포화 | 메모리에 든 채로 기다렸다가 디스크가 풀리면 씀. 2분이 지나도 포화면 압축해서 씀 |
| 메모리 압박 | 바로 파일로 써서 메모리를 돌려줌 |

<p align="center"><img src="docs/img/dynamic-seal.svg" alt="장애 중 관측자의 자원 사용 실측" width="900"></p>

### 실측: 실제 에이전트에 장애 주입 (실험 O)

에이전트를 root로 띄워 eBPF로 기록하게 한 뒤 장애를 넣고, 장애가 이어지는 동안 에이전트 프로세스가 쓴 디스크와 CPU를 `/proc/<pid>/io`, `/proc/<pid>/stat`로 쟀습니다. 버퍼가 꽉 찬 상태(증거 63 MiB)에서 조건마다 3번 돌린 중앙값입니다.

| 장애 | 저장 방식 | 장애 중 디스크 쓰기 | write 호출 | 장애 중 CPU | 저장에 걸린 시간 |
|---|---|---|---|---|---|
| 디스크 포화 | 기존 (즉시 번들) | 16.2 MB | 68,096회 | 21.7 s | 7.2 s |
| | raw seal | 63.4 MB | 108회 | 14.1 s | 0.31 s |
| | **auto** | **0 B** | **16회** | **13.9 s** | 0.20 s |
| CPU 포화 | 기존 (즉시 번들) | 13.7 MB | 57,634회 | 29.3 s | 19.6 s |
| | **auto** (raw 선택) | 63.3 MB | **90회** | **17.5 s** | **0.51 s** |

디스크 장애에서 auto는 12번 모두 포화를 알아채고 증거를 메모리에 들고 있었습니다. 장애 중에 디스크에 쓴 양은 12번 모두 0이었고, 장애가 끝나고 3초 뒤에 저장했습니다. CPU 장애에서는 12번 모두 raw seal을 골랐습니다. 저장된 증거는 모든 방식에서 번들 검증(체크섬, 원본 이벤트와 집계의 일치)을 통과했습니다.

이 실험에서 버그도 하나 찾았습니다. 나중에 번들을 만드는 단계가 "새 장애 감지 없이 10초"만 확인하고 시작했기 때문에, 장애가 아직 끝나지 않았는데도 번들을 만들어 디스크에 16 MB를 썼습니다. 지금은 디스크·메모리·CPU 중 하나라도 포화면 기다립니다. 고친 뒤 다시 재서 write 호출이 68,331회에서 108회로 줄어든 것을 확인했습니다.

앱 지연이 줄었다고는 말하지 않습니다. 방식별 차이가 반복 간 편차 안에 있고, 측정이 가상 디스크(WSL2) 한 대에서 이뤄졌기 때문입니다.

자료: [보고서 (관측 조건·지표 정의·한계)](docs/dynamic-seal.md#실험-o-장애-중-관측자가-쓰는-자원-2026-12-19) · [전체 결과 표](results/o_dynamic_seal/summary.md) · [원자료](results/o_dynamic_seal/heavy_gate/results.jsonl) · [회차별 에이전트 로그](results/o_dynamic_seal/heavy_gate/logs/) · [수정 전 원자료](results/o_dynamic_seal/heavy_nogate/results.jsonl) · [재현 회차](results/o_dynamic_seal/heavy_verify/results.jsonl) · [실험 스크립트](experiments/o_dynamic_seal.sh)

### 저장 단계만 떼어 본 벤치마크 (실험 N)

같은 입력(이벤트 64 MiB, 키프레임 90장)을 저장하는 데 드는 비용만 10번씩 쟀습니다.

| | 즉시 번들 | raw seal | 압축 seal |
|---|---|---|---|
| CPU (평시) | 4.26 s | **0.10 s** (1/42) | 0.36 s |
| CPU (12코어가 모두 바쁠 때) | 13.2 s | **0.26 s** (1/51) | 1.00 s |
| 메모리(힙) 최대 | 104 MB | **9.7 MB** | 10.4 MB |
| 디스크 쓰기 | 32.8 MB | 64.0 MB | **19.9 MB** |

비용이 사라진 것은 아닙니다. 나중에 번들을 만들 때 CPU 4초가 그대로 듭니다. 장애 중에 쓰지 않고 장애가 끝난 뒤로 옮겼을 뿐입니다.

자료: [보고서](docs/raw-seal.md) · [결과 표](results/n_raw_seal/summary.md) · [원자료](results/n_raw_seal/) · [벤치마크 코드](cmd/sealbench/main.go)

### 감수한 것

- 디스크가 포화돼 증거를 메모리에 들고 있는 동안 노드가 죽으면, 그 증거도 함께 사라집니다. 그래서 들고 있는 시간에 상한(`--seal-hold-max`, 기본 120초)을 두었고, 에이전트가 종료될 때는 그 자리에서 바로 씁니다.
- 봉인 파일은 sha256으로 검증합니다. 손상된 파일은 번들로 만들지 않고 그대로 남겨 둡니다.

이 설계의 배경 조사(LTTng·Perfetto·JFR·kdump처럼 "기록은 지금, 해석은 나중에" 하는 도구들, 관측 시스템 때문에 장애가 커진 Cloudflare·OpenAI 사례)는 [선행연구 스터디](docs/research/poc-prior-art.md)에 있습니다.

## 이력 저장소 선택: 커널 링 (선택 기능, 실험 S·T·U)

- 기본(`user`): 정책을 통과한 이벤트를 ring buffer로 상시 전송, 에이전트 rolling buffer에 보관
- `kernel`: CPU별 덮어쓰기 링(뱅크 2개)에 보관, 트리거 때 뱅크 전환 후 복사. 상시 전송 없음
  - 기록 방식: `sampled`(정책 그대로) / `full`(임계값·샘플링 무시, 원본) / `auto`(링이 목표 시간을 담을 수 있으면 full)
  - 크기·방식은 Controls 화면 또는 `PATCH /api/control {"history":{...}}`, 재로드 없이 변경(감사 로그 기록)
  - 시작: `--history kernel` 또는 `--kernel-ring=on`(콘솔에서 전환하려면). 커널 5.12+
- 측정(8 vCPU WSL2 VM, `stress-ng --switch`): 에이전트 CPU 0.08 → 0.006 core, hook(BPF) 비용은 같은 수준. full은 BPF CPU 약 1.8배, 초당 약 100만 이벤트에서 뱅크당 128 MiB로 약 1초 보관 → 원본 장기 보관이 아니라 저부하 노드·짧은 직전 구간용
- freeze: 전환 대기 약 25 µs, 늦은 writer 손실·미완료 0, 번들 verify 전부 통과
- 커널 내부 트리거(선택, kernel 저장소): run-queue/block 지연이 창 안에 N회 임계값을 넘으면 BPF 프로그램이 직접 링을 고정 → 에이전트가 멈춰 있어도 장애 시작부 보존. CPU 과부하 + 에이전트 30 s 정지에서 0.1–0.4 s 안에 발동, kernel-full은 장애 시작 1 s 원본 약 12만 건(수동 트리거는 0건, 실험 U). `--kernel-trigger-sched-us` 등, 임계값은 노드별 보정
- 기본값은 기존 오브젝트: 링 오브젝트가 user 모드에서 느리게 측정됨(원인 미규명). 세부·한계는 [kernel-ring.md](docs/kernel-ring.md)

## 느린 요청 하나에 커널 원인 붙이기 (트레이스 결합, PoC)

OpenTelemetry 트레이스는 "이 요청이 2초 걸렸다"까지만 압니다. 그 2초 동안 CPU를 기다렸는지 디스크를 기다렸는지는 커널만 압니다. REWIND는 반대로 커널 대기는 기록하지만 그게 어느 요청이었는지는 모릅니다.

그래서 둘을 붙였습니다. 앱(OTel SDK·Collector)이 스팬을 REWIND 에이전트의 `/v1/traces`로 보내면, 에이전트가 스팬마다 그 요청을 처리한 스레드가 겪은 run-queue 대기와 블록 I/O 대기를 붙여 줍니다. 장애로 증거를 얼릴 때는 그 구간의 스팬도 같이 얼리고, 느린 스팬 자체가 증거를 얼리는 트리거가 될 수도 있습니다.

모두 기능 플래그로 켜고 끕니다(`--features trace_ingest,trace_trigger`, 실행 중엔 `PATCH /api/control`). 끄면 수신기가 404를 돌려주고 들고 있던 스팬을 비웁니다. 플래그 상태는 OpenFeature의 원격 평가 프로토콜(OFREP)로도 읽을 수 있습니다.

**실측 (실험 Q)**: 데모 앱에 CPU·디스크 장애를 넣고, 앱이 커널 계정(schedstat)에서 직접 잰 요청별 대기를 정답으로 놓고 비교했습니다.

| | 스레드 단위 결합 | 프로세스 단위 결합 |
|---|---|---|
| CPU 장애: 실제 CPU 대기 중 찾은 비율 | 80% | 100% |
| CPU 장애: 붙인 대기 중 다른 요청 것 | **0%** | 79% |
| 원인을 말했을 때 맞은 비율 (CPU / 디스크 장애) | **76% / 99%** | 41% / 100% |
| 느린 요청 중 원인을 말한 비율 | 40~46% | 81% |

원인을 말하면 거의 맞지만, 기본 설정에선 느린 요청의 절반 정도가 `none`입니다. 평소 비용을 줄이려고 짧은 대기(run-queue 5 ms, 블록 I/O 10 ms 미만)는 표본만 남기고, fsync 시간의 대부분은 요청 스레드가 아니라 저널 스레드(jbd2)가 낸 I/O를 기다리는 시간이기 때문입니다. 스팬에 `thread.id`가 없으면 같은 프로세스의 대기를 다 붙이게 되어 오귀속이 79%로 뜁니다. 비용은 초당 약 950 스팬에서 에이전트 CPU +0.07%p, 메모리 +5 MB였습니다.

**`none` 줄이기 (`trace_waits` 플래그)**: 스팬을 보내 온 프로세스에 한해서, 커널이 짧은 대기까지 전부 보내고 "I/O 때문에 잠들어 실행 못 한 시간"을 직접 재서 보내게 했습니다. 남이 낸 I/O를 기다린 시간도 요청에 붙습니다.

| 같은 장애, 스레드 단위 | 기본 | `trace_waits` |
|---|---|---|
| 느린 요청 중 원인을 말한 비율 (CPU / 디스크 장애) | 42% / 52% | **100% / 100%** |
| 말한 원인의 정확도 (CPU / 디스크 장애) | 74% / 99% | **99% / 100%** |
| 실제 I/O 대기 중 요청에 붙은 비율 (디스크 장애) | 5% | **100%** |

처음 구현은 이 대기를 하나하나 이벤트로 보내서 에이전트 CPU가 4.6%p 늘었습니다. 그래서 커널 안에 스레드별로 최근 대기를 쌓아 두고, 스팬이 도착하면 에이전트가 그 요청 구간의 합만 꺼내 가게 바꿨습니다. 정확도는 그대로이고 비용은 거의 사라졌습니다 (초당 약 980 요청, 에이전트 CPU + 커널 BPF 실행 시간).

| `trace_waits` 구현 | 에이전트 CPU | 커널 BPF | 추가 비용 (`trace_ingest` 대비) | 원인 제시 / 정확도 (디스크 장애) |
|---|---|---|---|---|
| 이벤트로 하나씩 보냄 | 7.75% | 3.60% | +7.1%p | 100% / 100% |
| **커널 안 스레드별 저장소** (기본값) | **2.02%** | **2.27%** | **+0.08%p** | **100% / 100%** |

CPU 장애에서도 저장소 방식은 원인 제시 100%, 정확도 99%였습니다. CPU 장애는 100 ms 넘는 요청이 있어야 트리거되기 때문에 트리거된 회차가 적어 표본이 작습니다. 원자료 [`results/q_trace_waits/`](results/q_trace_waits/), [`results/q_trace_ring/`](results/q_trace_ring/)

저장소는 스레드당 최근 대기 1,024개만 담습니다. 일부러 대기를 많이 만들어(요청당 fsync 10~40번) 저장소가 약 2초치만 담게 하고 앱의 전송 간격을 늘려 보니, 간격이 1초면 잘리지 않았지만 5초(OTel SDK 기본값)면 스팬의 56~61%, 15초면 84~87%가 잘렸고, 잘린 스팬에는 실제 대기의 1~8%만 붙었습니다. 잘린 스팬은 `truncated`로 표시되고, 저장소가 담는 기간은 `/api/status`에서 볼 수 있습니다. [실험 Q 4차](docs/trace-join.md#저장소가-잘리는-상황-실험-q-4차), 원자료 [`results/q_ring_trunc/`](results/q_ring_trunc/)

그래서 에이전트가 1초마다 저장소에서 새로 쌓인 대기만 복사해 와 보존 기간 동안 들고 있게 했습니다(`--trace-waits-drain`, 기본 1초). 같은 조건에서 잘림은 모두 0%가 됐고 실제 I/O 대기를 다 찾았습니다. 에이전트 CPU는 0.02~0.05%p만 늘었고, 대신 메모리를 0.6~6.4 MB 더 씁니다. 이때 일부 스팬이 실제의 최대 10배로 잡혔는데, 앱의 마지막 묶음이 작업자 스레드 종료 뒤에 도착해 스레드 번호를 못 찾고 프로세스 전체를 합산한 탓이었습니다. 스레드 번호 대응표를 누적해 두도록 고친 뒤 이런 스팬은 0개가 됐습니다. [실험 Q 5차](docs/trace-join.md#저장소를-1초마다-퍼-오기-실험-q-5차), 원자료 [`results/q_ring_drain/`](results/q_ring_drain/), [`results/q_ring_tidmemo/`](results/q_ring_tidmemo/)

만들다가 발견한 것: 앱이 보고하는 pid(컨테이너·WSL 안의 번호)와 커널 이벤트의 pid가 달라서 처음엔 하나도 결합되지 않았습니다. 상태 키프레임의 프로세스 표로 pid와 스레드 id를 커널 번호로 바꿔서 해결했습니다.

자세한 관측 조건, 지표 정의, 한계: [docs/trace-join.md](docs/trace-join.md) · 원자료 [`results/q_trace_join/`](results/q_trace_join/) · 스크립트 [`experiments/q_trace_join.sh`](experiments/q_trace_join.sh), [`q_overhead.sh`](experiments/q_overhead.sh)

## 측정 결과

측정 환경: WSL2(커널 6.6, 12 vCPU), 반복 측정 중앙값. 원본 데이터 `results/`, 재현 스크립트 `experiments/`.

**장애 실험** — 격리된 cgroup / 전용 netns+veth에서 주입, 정답은 채점에만 사용

| 주입 | 트리거 | 탐지 지연 | 1위 원인 후보 | 커널 유실 |
|---|---|---|---|---|
| CPU 경합 (stress-ng 24) | cpu_saturation | 3.9 s | cpu_contention ✅ | 0 |
| 디스크 포화 (fio randwrite) | disk_queue | 2.9 s | disk_saturation ✅ | 0 |
| TCP 손실 (netem 8%) | tcp_retransmit | 2.9 s | tcp_loss ✅ | 0 |

**상태 컴포넌트별 원인 식별** — 장애 10종 × 2회 + 무장애 대조군 3회, 원인 지표는 실험 전 확정 ([결정 7](docs/state-snapshot.md))

| 장애 | 원인을 짚은 컴포넌트 | 트리거 시점 값 (기준선) |
|---|---|---|
| CPU 포화 | sched | run-queue 대기 1,100–1,280 ms/s/cpu (0.5–0.9) |
| cgroup CPU 스로틀링 | cgroup | 스로틀 100% (0) — 노드 CPU는 여유 |
| OOM | cgroup · memory · kmsg | OOM kill 310–383건, 커널 로그의 프로세스 이름 |
| 메모리 압박 (memory.high) | cgroup | cgroup 메모리 PSI 81–92% (0) |
| 디스크 포화 | disk | util 100%, 큐 98–104 (0.01) |
| TCP 손실 | netstat | 재전송 62–81 /s (0) |
| CLOSE_WAIT 누수 | socket | 300 (0) |
| listen 큐 넘침 | netstat · socket | overflow 6,290건⁴, 가득 찬 listen 큐 1개 |
| fork 폭주 | cgroup · process | pids 한도 99.8%, 프로세스 32 → 431 |
| dentry 폭증 | slab · memory | dentry 캐시 +238–706 MB |

- 10종 모두 2회 검출
- ⁴ 이 값은 `ListenOverflows`와 `ListenDrops`를 더한 것이라 overflow 1건을 2번 센 값(실제 약 절반). 이후 `ListenDrops`만 세도록 수정, 재측정 전
- 대조군 오탐: 3회 중 1회 `listen_overflows` = 1 (실제 커널 drop 1건)
- interrupts·limits: 원인을 짚은 시나리오 없음 → 트리거 시점에만 수집

**관측 오버헤드**

| 항목 | 값 | 근거 |
|---|---|---|
| 상주 비용 (normal) | 에이전트 0.049코어, RSS 32 MB, p95 +6.4%¹ | [results.md](docs/results.md) |
| 항상 전부 기록(비교군) 대비 | CPU 1/16, p95 증가폭 약 1/9 | 〃 |
| 스케줄러 hook 최적화 (LRU → task storage) | 호출당 커널 시간 −41%, 커널 CPU −53% | [optimization.md](docs/optimization.md) |
| 상태 키프레임 추가 후 에이전트 CPU | −49% (기존 2초마다 `/proc` 순회를 대체) | [state-snapshot.md](docs/state-snapshot.md) |
| 장애 직후 저장 비용 (raw seal vs 즉시 번들 생성, 이벤트 64 MiB + 키프레임 90장) | CPU 4.26 → 0.10 s (1/42), CPU 포화 시 13.2 → 0.26 s (1/51), 힙 피크 1/11. 번들 생성은 조용해진 뒤로 미룸 | [raw-seal.md](docs/raw-seal.md) |
| 디스크 포화 장애 중 에이전트의 디스크 쓰기 (실제 에이전트, dynamic seal) | 16.2 MB → **0 B** (12번 모두) | [dynamic-seal.md](docs/dynamic-seal.md) |
| **k3s VM (VirtualBox, 4 vCPU, 커널 7.0)** HTTP 처리량 | 수집 OFF 585 → ON 245 req/s (**−58%**), p95 31 → 89 ms² | [sre-validation.md](docs/sre-validation.md) |

¹ 기준선 자체의 반복 간 변동(±17%)보다 작은 값이라 "예산 충족"으로는 주장하지 않음<br>
² 위 WSL2 수치와 같은 측정이 아님(다른 워크로드·하이퍼바이저, 타이머 우회 설정). scheduler 소스만 끄면 처리량이 크게 회복되어 sched hook 비용이 주원인으로 보이나 원인 확정 전. 상시 비용은 배포 환경에서 직접 재야 함

**상태 스냅샷**

| 결정 | 비교 | 결과 |
|---|---|---|
| 프로세스 테이블 수집 | `/proc` vs BPF iter/task (5,000개, CPU 포화) | CPU 126 → 15 ms, p95 301 → 81 ms |
| cgroup 수집 | cgroup 파일 vs BPF iter/cgroup (1,141개) | 141 ms → **2.1 ms** |
| 메모리 이력 | 전체 보관 vs 행 단위 델타 (32 MB 상한) | 22 s → 68 s+ 보관, RSS −20% |
| 번들 저장 | 전체 gz vs 델타 gz (120 s 캡처) | 12.35 MB → 0.42 MB |
| 소켓 테이블 재구성 | 키프레임만 vs 키프레임 + tcp_state 이벤트 | 최저 일치율 0.6% → 98.6% (호스트 netns, WSL2)³ |

³ BPF tcp iterator로 읽은 소켓에만 해당. K8s 기본 권한(Helm 기본값)에서는 파드 소켓을 `/proc/<pid>/net/tcp`로 읽어 커널 소켓 ID가 없으므로, 파드 소켓은 이벤트로 재구성하지 않고 키프레임 값만 보여 줌(`keyframe_untracked`). `podNetnsIterator: true`(SYS_ADMIN·SYS_PTRACE, AppArmor unconfined)면 파드 소켓도 재구성됨 — k3s 검증: untracked 564–659개 → 0

## 화면

- 메인: 노드 3D 뷰 (`#/`). 워크로드(= netns = 파드)별 타워, 가운데 DaemonSet 에이전트, 파드 간 TCP 연결, 에이전트 자신의 관측 비용. 데이터는 `GET /api/node` (마지막 키프레임 2개, 추가 수집 없음)
- 데모 워크로드: `experiments/demo_pods.sh up|down`

데모 장애(`experiments/demo_incident.sh`)의 실제 번들. 구성: CPU를 포화시키는 cgroup, CPU 상한으로 스로틀링되는 cgroup, 그 안에서 CLOSE_WAIT를 쌓는 서버. 자동 트리거 `cpu_saturation`으로 감지.

**장애 상세** — 트리거 조건, 보존 구간(직전 56 s / 이후 20 s), 유실 0, 근거가 붙은 원인 후보

<img src="docs/img/incident.png" alt="장애 상세" width="900">

**상태 되감기** — 기준선 대비 벗어난 지표(cgroup 스로틀링 100%, run-queue 대기 0.7 → 1,306 ms/s, CLOSE_WAIT 0 → 208), 슬라이더로 고른 시점의 프로세스·소켓 테이블, T0 재구성 자기 검증(223/223 일치)

<img src="docs/img/state.png" alt="상태 되감기" width="780">

**런타임 컨트롤** — 이벤트 소스, 트리거 규칙, 상태 컴포넌트의 무중단 변경. 변경마다 작성자·사유 감사 로그, 번들에 당시 설정 기록

<img src="docs/img/controls.png" alt="런타임 컨트롤" width="900">

**플릿 콘솔** — `rewind console`, 여러 에이전트 pull 방식 조회. 다중 노드 단계적 적용, 첫 실패 시 중단

<img src="docs/img/fleet.png" alt="플릿 콘솔" width="900">

## 빠른 시작

- 실행: Linux 5.8+ (BTF), cgroup v2, PSI, root 또는 `CAP_BPF`+`CAP_PERFMON`. cgroup iterator는 6.1+ (미지원 시 cgroup 파일로 대체). 프로세스·소켓 BPF iterator는 6.2+ (그 전 커널은 `/proc`·sock_diag로 대체되어 소켓 재구성 정확도가 떨어짐). 블록 지연은 5.11+ (그 전 커널은 tracepoint 인자가 달라 해당 hook을 실패로 보고하고 기록하지 않음). 실제로 검증한 커널은 6.6(WSL2)과 7.0(VirtualBox)뿐
- 빌드: Go 1.22+, clang 14+, bpftool, Node 18+

```bash
make vmlinux generate web build test

sudo ./bin/rewind check                                   # 커널 기능 점검
sudo ./bin/rewind agent --bundle-dir /var/lib/rewind/bundles
# http://127.0.0.1:9090  대시보드 · API · /metrics

curl -XPOST 127.0.0.1:9090/api/trigger -H 'Content-Type: application/json' -d '{"note":"manual"}'

./bin/rewind serve   --bundle-dir results/bundles         # root 없이 번들만 조회
./bin/rewind verify  results/bundles/incident-<id>        # checksum, 원본/집계 일치 검증
./bin/rewind console --agent node-a=http://10.0.0.11:9090,/etc/rewind/a.token
```

주요 플래그: `--retention 120s --capture 30s --pre-mb 32 --post-mb 32 --keyframe-every 2 --max-total-mb 1024 --control-token-file --seal --seal-mode auto --seal-hold-max 120s --materialize-quiet 60s --features trace_ingest,trace_trigger,trace_waits --trace-trigger-ms 1000`. 기본 정책 확인: `rewind agent --print-policy`

## 문서

| 문서 | 내용 |
|---|---|
| [design.md](docs/design.md) | 설계와 트레이드오프 |
| [state-snapshot.md](docs/state-snapshot.md) | 상태 키프레임·컴포넌트 설계, 결정마다 원본 벤치마크와 기각한 대안 |
| [raw-seal.md](docs/raw-seal.md) | 장애 시점엔 원시 봉인, 번들 생성·분석은 나중에: 형식, 동등성, 비용 측정 |
| [dynamic-seal.md](docs/dynamic-seal.md) | 측정된 압력으로 봉인 방식 선택: 디스크 포화 중엔 메모리 보관(디스크 쓰기 0), 메모리 압박엔 즉시 봉인 |
| [kernel-ring.md](docs/kernel-ring.md) | 장애 이전 이력을 커널 덮어쓰기 링에 두고 트리거 때만 복사(선택 기능): sampled/full/auto 기록, 런타임 크기 변경, 실험 S·T(장애 주입 비교)·U(커널 내부 트리거) |
| [trace-join.md](docs/trace-join.md) | OTel 스팬 × 커널 대기 결합 PoC, 기능 플래그, 실험 Q |
| [research/poc-prior-art.md](docs/research/poc-prior-art.md) | PoC 선행연구 스터디: 가치 기반 보존·예측 압축, 자원 직교 관측, 트레이스×커널 증거 결합 (원 노트: `docs/research/notes/`) |
| [console.md](docs/console.md) | 런타임 컨트롤, 플릿 콘솔, 보안 검토 |
| [optimization.md](docs/optimization.md) | 관찰자 효과 감사와 스케줄러 hook 최적화 (전/후) |
| [results.md](docs/results.md) | 장애 실험, 오버헤드 벤치마크 |
| [AGENTS.md](AGENTS.md) | 기여 규칙: 푸시마다 테스트 결과와 실험 보고서(관측 조건·원자료·재현 스크립트) 포함 |
| [limitations.md](docs/limitations.md) | 관측 한계 |

## API

| | |
|---|---|
| `GET /api/status` | 상태 머신, 버퍼, governor, 키프레임 저장소 |
| `GET /api/node` | 노드 뷰: netns(파드)별 CPU·메모리·소켓·신호, 파드 간 연결 |
| `POST /api/trigger` | 수동 트리거 (제어 토큰 또는 loopback) |
| `GET /api/incidents`, `/api/incidents/{id}` | 목록, manifest·분석·상태 요약 |
| `GET /api/incidents/{id}/timeline`, `/events` | 원본 이벤트 기반 버킷, 원본 이벤트 조회 |
| `GET /api/incidents/{id}/state?at=<mono ns>` | 해당 시점의 소켓·프로세스 테이블 재구성 |
| `GET /api/incidents/{id}/verify`, `/export` | 번들 검증, tar.gz |
| `GET·PATCH /api/control`, `GET /api/control/history` | 런타임 컨트롤, 변경 이력 |
| `POST /v1/traces` | OTLP/HTTP JSON 스팬 수신 (`trace_ingest` 켤 때만, 아니면 404) |
| `GET /api/traces`, `/api/traces/{trace}`, `/api/incidents/{id}/traces` | 최근 느린 스팬·트레이스별 커널 대기, 번들에 저장된 결합 결과 |
| `POST /ofrep/v1/evaluate/flags[/{key}]` | 기능 플래그 상태 (OpenFeature OFREP, 읽기 전용) |
| `GET /metrics` | Prometheus (`rewind_*`) |
| `GET /readyz`, `/livez` | 준비: 제어 루프와 키프레임 수집이 최근에 성공(키프레임 off면 ready + 사유). 생존: 제어 루프가 60 s 안에 돎 |

## 범위

- 포함: 단일 노드 에이전트, pull 방식 플릿 콘솔
- 미수집: 패킷 payload, HTTP body, 인증 정보, TLS 평문
- Helm: `deploy/helm/rewind` (DaemonSet, privileged 대신 CAP_BPF/CAP_PERFMON, system-node-critical, CPU limit 없음, API 기본 127.0.0.1). 단일 노드 k3s(VirtualBox VM, 커널 7.0)에서 배포·장애 주입 검증, 다중 노드 클러스터는 미검증 — [sre-validation.md](docs/sre-validation.md)
- 파드 netns: 소켓·TCP 카운터를 netns별로 수집, 파드 안 장애 자동 탐지 8/8 (수정 전 4/8, 시나리오 4종 × 2회라 정확도 주장이 아님) — [실험 P](docs/investigation.md). 기본 권한에서 파드 소켓의 한계는 위 ³
- 미구현: 번들의 노드 외부 업로드 (노드 소실 시 번들도 소실)
- 예정: Alertmanager 연동
- 측정 한계: WSL2 단일 호스트 + VirtualBox 단일 VM. 장애 실험은 시나리오당 2회 수준이라 정확도·오탐률을 주장하지 않음 (각 문서에 명시)
