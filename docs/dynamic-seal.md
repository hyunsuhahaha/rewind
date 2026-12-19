# Dynamic seal: 장애 중 부족한 자원은 관측자가 쓰지 않음 (2026-12-19)

[raw-seal.md](raw-seal.md)로 장애 직후 노드 비용은 CPU 1/42, 힙 1/11이 됐고 남은 비용은 디스크 쓰기(64 MiB, 압축 시 19.9 MB)뿐이다. 이 디스크 쓰기를 장애 유형에 따라 피한다. 근거는 [research/poc-prior-art.md](research/poc-prior-art.md)의 B(자원 직교 관측): 장애 중 관측자가 포화된 자원을 더 쓰지 않는다는 계약.

## 규칙

캡처가 끝나는 순간 sampler의 마지막 1초 샘플로 판단한다. 트리거 이름(`cpu_saturation` 등)이 아니라 실제로 측정한 압력을 본다. CPU 트리거가 걸렸어도 디스크가 함께 포화됐을 수 있기 때문이다.

| 측정된 상태 | 봉인 | 이유 |
|---|---|---|
| 메모리 압박 + 디스크 포화 | 압축 seal, 즉시 | 버퍼(최대 64 MiB)를 빨리 풀고, 디스크에는 적게 씀 |
| 메모리 압박 | raw seal, 즉시 | 버퍼를 가장 빨리 풂 |
| 디스크 포화 | **메모리에 보관, 디스크 쓰기 0**. 디스크가 조용해지면 raw seal, `--seal-hold-max`(기본 120 s)가 지나면 압축 seal | 포화된 디스크에 쓰지 않음 |
| CPU 포화 / 그 외 | raw seal, 즉시 | CPU를 가장 적게 씀(0.1 s) |

판정 기준(`SealThresholds`, 기본값):
- 디스크 포화: I/O PSI some ≥ 20% 또는 디스크 util ≥ 0.9 또는 평균 큐 ≥ 8. util·큐는 PSI에 안 잡히는 비동기 I/O(libaio, io_uring) 포화를 잡기 위함(design.md 2.7과 같은 이유)
- 메모리 압박: memory PSI some ≥ 10%
- 디스크가 조용해짐: I/O PSI, util, 큐가 모두 임계값의 절반 미만인 샘플이 3개 연속
- materialize(나중 번들 생성)도 노드가 바쁘면 미룸: 디스크 포화, 메모리 압박, CPU PSI some ≥ 50% 중 하나라도 있으면 대기 (실험 O 1차에서 찾은 결함의 수정)
- 읽기에 실패한 PSI 신호(`invalid_signals`)는 판단에 쓰지 않음. 샘플이 없으면 raw seal

## 기록

결정은 숨기지 않는다.
- manifest `seal`: `mode`(raw | compress), `reason`(측정값 포함), `held_seconds`
- `/api/status`의 incident 기록: `seal_mode`, `seal_reason`, `seal_held_seconds`
- 보관 시작은 로그 `seal held`

## 플래그

- `--seal-mode auto|raw|compress` (기본 auto). `--seal-compress`는 `--seal-mode=compress`와 같음
- `--seal-hold-max 120s`. 0이면 보관하지 않고, 디스크가 포화됐을 때 압축 seal로 씀

## 대가

- **보관 중 노드가 죽으면 증거도 사라진다.** 그래서 상한 시간을 두고, 에이전트가 종료될 때는 즉시 압축 seal로 쓴다
- 보관 중에는 recorder가 Persisting 상태라서 새 트리거는 별도 incident가 아니라 관련 신호(late signal)로 기록된다. 기존 persist 중 동작과 같고, 그 시간이 최대 `--seal-hold-max`만큼 길어진다
- 보관 중에는 frozen chunk를 계속 들고 있으므로 다음 장애의 pre 이력에 쓸 버퍼가 줄어든다(reserve 4 chunk)

## 실험 O: 장애 중 관측자가 쓰는 자원 (2026-12-19)

### 질문

- H1: 디스크 포화 장애 중 auto는 관측자 디스크 쓰기 0바이트 (raw seal은 63 MiB, 기존 번들은 16 MB)
- H2: CPU 포화 장애 중 auto는 raw seal을 고르고, 장애 중 관측자 CPU·write 호출이 기존 번들보다 적음
- H3: 증거 손실 없음 (모든 방식에서 번들이 만들어지고 검증 통과)

### 관측 조건

- 호스트: Windows 11 + WSL2, 커널 6.18.33.2-microsoft-standard-WSL2, 12 vCPU, RAM 11 GiB, 루트 ext4 (가상 디스크 `/dev/sdd`, 1 TB). 실제 서버 아님
- 에이전트: `rewind agent`, root, eBPF tp_btf 8개 attach (`rewind check` 통과). 1차는 커밋 `83b85a2`, 2차는 그 위에 materialize 압력 게이트 추가
- 공통 플래그: `--capture 10s --cooldown 10s --no-auto-trigger --materialize-quiet 10s --min-free-mb 100 --max-total-mb 4096`, pre/post 버퍼 32+32 MiB (기본)
- 비교 방식
  - `off`: 에이전트 없음 (앱 프로브 기준선)
  - `write`: `--seal=false`, 캡처 직후 노드에서 번들 생성 (기존)
  - `raw`: `--seal-mode raw`
  - `auto`: `--seal-mode auto --seal-hold-max 120s` (기본)
- 기록량 정책
  - `default`: 기본 정책 (임계값 넘는 이벤트만, 증거 0.7~3.6 MB)
  - `heavy`: `experiments/o_policy_heavy.json`, 모든 이벤트 기록 → 버퍼가 가득 참 (증거 63 MiB, 이벤트 약 80~100만)
- 장애 주입
  - `disk`: `dd if=/dev/zero bs=1M count=256 oflag=direct` 4개 무한 반복, 번들과 같은 파일시스템. 측정된 포화: io PSI some 약 25~29%, disk util 0.98~0.99
  - `cpu`: busy loop 24개 (vCPU × 2). 측정된 포화: cpu PSI some 99%
- 시간 순서 (1회): 에이전트 시작 → 30 s 워밍업 → 장애 시작 → 5 s 후 수동 트리거 (`POST /api/trigger`) → 10 s 캡처 → 장애 시작 45 s 후 장애 종료 → 번들 생성 대기 (최대 120 s) → 검증·종료
- 반복: 조건별 3회, 반복마다 방식 순서 회전 (순서 효과 분산)
- 실행 시간: 1차 17:30~18:28, 2차 18:28~18:59, 3차(verify 수정 확인, heavy 18회) 19:55~20:22 (KST)

### 지표와 측정 방법

- 관측자 디스크 쓰기·write 호출: 에이전트 `/proc/<pid>/io`의 `write_bytes`·`syscw`, 장애 시작 시점과 종료 시점의 차
- 관측자 CPU: `/proc/<pid>/stat` utime+stime, 같은 구간. 캡처(eBPF 이벤트 수신) 비용 포함
- 앱 프로브 (`experiments/lib/probe.py`): 디스크 장애는 50 ms마다 4 KiB pwrite+fsync 지연, CPU 장애는 10 ms sleep의 초과 지연. 구간은 캡처 종료(저장이 일어나는 때)부터 장애 종료까지 약 30 s, 약 570 샘플
- seal 결정·보관 시간: `/api/status`의 incident 기록
- 증거 무결성: `/api/incidents/{id}/verify`

### 결과 (heavy 정책, 2차 = 최종 코드, 중앙값 [최소–최대], n=3)

디스크 포화 장애:

| 방식 | 장애 중 관측자 디스크 쓰기 | write 호출 | 관측자 CPU | 앱 fsync p99 | 결정 |
|---|---|---|---|---|---|
| write (기존) | 16.20 MB [15.92–16.30] | 68,096 | 21.68 s | 9.42 ms [8.61–12.46] | — |
| raw | 63.35 MB [63.23–63.44] | 108 | 14.07 s | 7.88 ms [6.14–9.63] | raw |
| **auto** | **0.00 MB (3/3)** | **16** | **13.89 s** | 6.85 ms [6.64–8.38] | 보관 33 s → 조용해진 뒤 raw (3/3) |

CPU 포화 장애:

| 방식 | 장애 중 관측자 디스크 쓰기 | write 호출 | 관측자 CPU | 저장 시간 | 앱 sleep 초과 p99 | 결정 |
|---|---|---|---|---|---|---|
| write (기존) | 13.74 MB | 57,634 | 29.32 s [27.25–32.04] | 19.57 s | 13.44 ms | — |
| raw | 63.21 MB | 98 | 17.51 s [17.24–17.57] | 0.71 s | 12.93 ms | raw |
| **auto** | 63.30 MB | 90 | **17.52 s** [17.47–18.11] | 0.51 s | 11.38 ms | raw (3/3) |

전체 표(기본 정책, 1차 heavy 포함): [results/o_dynamic_seal/summary.md](../results/o_dynamic_seal/summary.md). 원자료: `results/o_dynamic_seal/*/results.jsonl`, 에이전트 로그·verify 결과: `*/logs/`.

### 해석

- **H1 지지.** auto는 디스크 장애 12회(기본 3, heavy 9) 모두 포화를 감지해 보관했고, 장애 중 관측자 디스크 쓰기는 12회 모두 0. 3차(최종 코드 재현)에서도 같음(0 B, write 19회, 보관 33 s). 장애가 끝나고 calm 샘플 3개 뒤 기록 (보관 32~33 s, 장애 잔여 시간 약 30 s + 3 s)
- **H2 지지.** auto는 CPU 장애 12회 모두 raw를 골랐고, 장애 중 관측자 CPU는 기존 대비 29.3 → 17.5 s (−40%), write 호출 57,634 → 90, 저장 시간 19.6 → 0.5 s. 남은 17.5 s는 대부분 캡처 자체(초당 수만 이벤트 수신) 비용으로 추정 (raw·auto 동일)
- **1차에서 찾은 결함과 수정.** 1차 heavy에서 raw는 디스크 장애 중 79.5 MB·68,331 write를 썼다. 원인: materialize 조건이 "트리거 없이 10 s"뿐이라 장애가 계속되는데도 장애 도중 번들을 만듦(`--no-auto-trigger`라 새 트리거가 없었음; 실제 노드에서도 트리거 조건에 걸리지 않는 포화가 계속되면 같은 일이 생김). 수정: 마지막 샘플에서 디스크·메모리·CPU 중 하나라도 포화면 materialize를 미룸(`SealThresholds.busy`). 2차에서 raw의 장애 중 write는 68,331 → 108, 쓰기는 봉인 파일 63 MB만 남음
- **앱 지연은 결론 없음.** 앱 p99 차이(예: 디스크 장애 9.42 / 7.88 / 6.85 ms)는 방향은 가설과 같지만 반복 간 범위가 겹치고 n=3. WSL 가상 디스크에서 관측자의 수십 MB 쓰기는 dd 4개가 이미 만든 포화에 비해 작음. 앱 영향은 실제 디스크·더 많은 반복으로 다시 재야 함
- **H3 지지: 증거 손실 없음.** 에이전트를 띄운 72회 모두 번들 생성. 1·2차의 verify 실패(write 포함 모든 방식)는 전부 `aggregate:emitted<=seen` 한 항목, 차이 1~18건/80~100만 건이었고 체크섬·레코드 교차검증은 모두 통과. 원인과 수정은 아래 "verify 오탐"
- **verify 오탐 (수정).** 커널 카운터 `seen`과 `emitted`를 맵 조회 두 번으로 따로 읽어 스냅샷이 원자적이지 않음. 실행 중 에이전트의 초당 `emitted − seen`은 sched에서 −7~+8로 흔들리고 합은 0. 번들 구간의 초당 차이를 더하면 구간 경계에서 어긋난 몇 건이 남아, 모든 이벤트를 기록해 여유가 없는 heavy 정책에서만 실패. 수정: (1) 결과 카운터를 먼저, `seen`을 마지막에 읽음 → 모든 이벤트는 `seen`을 먼저 올리므로 누적값에서 emitted ≤ seen이 매 샘플 정확히 성립 (2) 샘플마다 누적값(`seen_total`, `emitted_total`) 기록, 검사는 누적값으로 허용 오차 없이 (3) 누적값 없는 기존 번들은 경계 오차를 허용한 근사 검사로 표시. 3차 결과: verify 18/18 통과. 같은 번들에 예전 검사(구간 합)를 적용하면 5/18 실패(초과 최대 1건) → 오탐만 제거됨. 단위 테스트 `TestEmittedWithinSeen`(누적값 위반·이중 기록은 여전히 실패)

### 한계

- 단일 호스트, WSL2 가상 디스크, 합성 장애(dd, busy loop), 조건별 3회
- 디스크 장애는 쓰기 포화만. 메모리 압박·복합 장애 경로(즉시 seal, 압축 seal)와 보관 상한 도달 경로는 단위 테스트로만 확인
- 보관 중 노드가 죽는 경우(증거 손실)는 측정하지 않음
- 관측자 CPU에는 캡처 비용이 섞여 있어 저장 비용만 분리하지 않음(저장 비용만은 [raw-seal.md](raw-seal.md) 실험 N 참고)

### 재현

```
GOOS=linux go build -o rewind ./cmd/rewind
sudo experiments/o_run_all.sh ./rewind /root/rw/o/run 3      # 기본 + heavy, 약 60분
python3 experiments/o_summarize.py /root/rw/o/run
```

## 단위 테스트

- `TestPlanSeal` (12가지 압력 조합), `TestHoldUntilCalm` (조용해지면 raw, 깜빡이면 상한에서 압축, 종료 시 즉시 압축), `TestBusyGatesMaterialize`, `TestSealDecisionReachesManifest`, `TestEmittedWithinSeen`
- `go test ./...` WSL2 커널 6.18에서 전 패키지 PASS (capture의 `TestReadinessFreshnessAndKeyframesOff`는 부팅 직후 60 s 안에 돌리면 실패하는 기존 문제; 60 s 뒤 PASS)
