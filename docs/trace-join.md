# 요청 단위 트레이스 × 커널 증거 결합 (방향 C, PoC)

## 왜 필요한가

OpenTelemetry 트레이스는 "이 요청이 2초 걸렸다"는 건 알려 줍니다. 하지만 그 2초 동안 스레드가 CPU를 기다렸는지, 디스크를 기다렸는지는 모릅니다. 그건 애플리케이션 밖, 커널이 아는 일이기 때문입니다.

REWIND는 반대입니다. 커널에서 "이 스레드가 run-queue에서 30 ms 기다렸다", "이 프로세스가 낸 블록 I/O가 400 ms 걸렸다"는 건 기록하지만, 그게 어느 요청이었는지는 모릅니다.

둘을 붙이면 "느린 요청 X는 CPU 대기 때문이었다(근거: 이 스레드의 run-queue 대기 이벤트들)"처럼 요청 하나하나에 커널 원인을 달 수 있습니다. 선행연구 조사([poc-prior-art.md](research/poc-prior-art.md)의 C)에서 확인한 빈자리가 여기입니다. Hindsight류의 사후 트레이스 보존은 요청 쪽만, 커널 트레이서는 커널 쪽만 봅니다.

## 무엇을 만들었나

1. **OTLP 수신기** (`POST /v1/traces`, OTLP/HTTP JSON). OTel SDK나 Collector의 exporter가 REWIND 에이전트로 스팬을 그대로 보냅니다. 새 의존성 없이 JSON만 직접 파싱합니다(protobuf는 415로 거절).
2. **스팬 링 버퍼**. 받은 스팬을 메모리에 최근 N개(`--trace-spans`, 기본 10만 개) 들고 있습니다. 커널 이벤트 링과 같은 발상입니다. 평소엔 그냥 흘려보내고, 장애가 나면 그 구간 것만 남깁니다.
3. **결합(join)**. 스팬 하나와 커널 이벤트를 `pid`(+ 스팬에 `thread.id`가 있으면 `tid`)와 시간 겹침으로 짝지어, 스팬마다 `cpu_wait_ns`, `block_io_ns`, 그리고 어느 쪽이 컸는지(`dominant`)를 붙입니다.
   - `thread` 정밀도: 그 요청을 처리한 스레드의 대기만 셉니다.
   - `process` 정밀도: 스팬에 스레드 정보가 없으면 같은 프로세스의 대기를 다 셉니다. 동시에 처리 중이던 다른 요청의 대기까지 섞입니다.
4. **번들에 함께 저장**. 장애로 증거를 얼릴 때 그 구간의 스팬도 같이 얼립니다(raw seal 섹션 6). 나중에 번들을 풀면 `traces.json`에 결합 결과가 들어 있고, 원래 방식(즉시 번들 작성)과 바이트 단위로 같습니다(테스트로 확인).
5. **느린 스팬이 트리거**. `trace_trigger`를 켜면 임계값(`--trace-trigger-ms`)보다 느린 스팬이 들어오는 순간 그 스팬의 시작 시점부터 커널 증거를 얼립니다. 꼬리 샘플링(tail sampling)처럼 "느린 요청이 생기면 그때 증거를 남긴다"를 노드 커널 증거에 적용한 것입니다.

### 기능 플래그로 켜고 끄기

두 기능 모두 플래그로 런타임에 켜고 끕니다. 기존 런타임 컨트롤과 같은 경로라서 바꿀 때마다 누가·왜 바꿨는지 감사 이력이 남고, 재시작해도 유지되며, 번들에 그 시점 설정이 찍힙니다.

| 플래그 | 기본 | 켜면 | 끄면 |
|---|---|---|---|
| `trace_ingest` | off | `/v1/traces`가 스팬을 받아 링에 보관, 장애 번들에 `traces.json` | 수신기가 404, 들고 있던 스팬 즉시 비움 |
| `trace_trigger` | off (`trace_ingest` 필요) | 느린 스팬이 증거 동결을 트리거 | 스팬은 받기만 함 |

```bash
rewind agent --features trace_ingest,trace_trigger --trace-trigger-ms 500

# 실행 중에 끄기 (base_version은 GET /api/control의 version)
curl -XPATCH localhost:9090/api/control -H 'Content-Type: application/json' \
  -d '{"base_version":3,"actor":"me","reason":"trace off","features":{"trace_ingest":false}}'
```

플래그 상태는 [OpenFeature Remote Evaluation Protocol(OFREP)](https://github.com/open-feature/protocol) 형식으로도 읽을 수 있습니다(`POST /ofrep/v1/evaluate/flags/{key}`, 일괄 `/ofrep/v1/evaluate/flags`). OpenFeature SDK의 OFREP provider를 REWIND에 붙이면 애플리케이션이 "지금 이 노드가 스팬을 받는지"를 표준 방식으로 물어볼 수 있습니다. 쓰기(켜고 끄기)는 감사가 필요하므로 OFREP가 아니라 `/api/control`로만 합니다.

### 실험하다 발견한 문제: 앱의 pid와 커널의 pid가 다르다

첫 실측에서 결합된 스팬이 0개였습니다. 원인은 pid 네임스페이스입니다. 앱은 자기 네임스페이스 안의 pid(`process.pid`)를 보고하는데, 커널 이벤트에는 호스트 기준 pid가 찍힙니다. WSL에서 데모 앱은 자기를 452번으로, 커널은 6834번으로 보고 있었습니다. 컨테이너도 똑같습니다(모든 컨테이너의 메인 프로세스는 1번).

그래서 스팬을 받을 때 최신 상태 키프레임의 프로세스 표(BPF task iterator가 두 pid를 다 기록)로 앱의 pid를 커널 pid로 바꿉니다. 같은 1번이 여러 개면 `process.executable.name`으로 가립니다. `thread.id`도 같은 방식으로 바꿉니다(iterator가 스레드마다 네임스페이스 tid를 이미 읽고 있었음). 못 바꾼 스팬은 엉뚱한 프로세스에 붙이지 않고 `precision: none`과 이유를 남깁니다.

## 실험 Q: 실제로 요청마다 원인을 맞게 붙이는가

### 관측 조건

| 항목 | 값 |
|---|---|
| 환경 | WSL2, 커널 6.18.33.2, 12 vCPU, 메모리 11 GB, 가상 디스크(ext4). root로 실행 |
| 기간 | 2026-12-19 23:02 ~ 23:23 (KST) |
| 에이전트 | 이 브랜치 빌드, `--features trace_ingest,trace_trigger --trace-trigger-ms 100 --no-auto-trigger --capture 10s`. 자동 트리거를 꺼서 **느린 스팬만** 증거를 얼릴 수 있게 함 |
| 앱 | [`cmd/tracedemo`](../cmd/tracedemo/main.go): 워커 스레드 8개, 초당 200 요청. 요청 종류 두 가지를 번갈아 처리: `compute`(CPU 3 ms 소모), `fsync`(16 KB 쓰고 fsync). 요청마다 스팬 1개를 OTLP JSON으로 1초마다 묶어 에이전트에 보냄(OTel SDK의 batch exporter와 같은 방식) |
| 정답 | 앱이 요청마다 커널의 스레드별 계정(`/proc/thread-self/schedstat`)에서 run-queue 대기 시간을 직접 읽어 기록. REWIND 이벤트와 무관한 독립 측정. I/O 대기 = fsync 시간 − fsync 안에서의 run-queue 대기 |
| 장애 | 20초 정상 → 25초 장애. **CPU**: busy loop 48개(코어 수 × 4). **디스크**: `dd oflag=direct bs=4M` 8개 |
| 조건 | 장애 2종 × 결합 정밀도 2종(스팬에 `thread.id` 있음 = thread / 없음 = process) × 3회 = 12회 |
| 오버헤드 | 같은 앱을 초당 약 950 스팬으로 40초, 플래그 off / ingest / ingest+trigger × 3회. 에이전트 CPU 시간은 `/proc/<pid>/stat`의 utime+stime |

### 지표

- **CPU 대기 발견율**: 장애 구간 스팬들에 REWIND가 붙인 CPU 대기 합 ÷ 정답 run-queue 대기 합. 요청마다 정답보다 많이 붙인 부분은 아래 오귀속으로 따로 셈
- **CPU 대기 오귀속률**: REWIND가 붙인 CPU 대기 중 그 요청이 실제로 겪지 않은 부분의 비율. 다른 요청의 대기를 잘못 붙인 정도
- **I/O 대기 발견율**: fsync 요청들의 결합된 블록 I/O 시간 ÷ 정답 I/O 대기
- **느린 요청 원인 판정**: 장애 구간에서 정상 구간 중앙값의 3배보다 느린 요청에 대해, REWIND의 `dominant`가 정답(두 대기 중 더 큰 쪽)과 같은가
  - *원인 제시율*: `none`이 아닌 원인을 내놓은 비율
  - *제시한 원인의 정확도*: 원인을 내놓았을 때 맞은 비율
- **정상 구간 오탐**: 장애 전 요청 중 REWIND가 원인을 붙인 비율
- **트리거**: 느린 스팬이 증거를 얼렸는가, 번들 검증(`verify`) 통과

### 결과

원자료 [`results/q_trace_join/`](../results/q_trace_join/), 요약 [`summary.md`](../results/q_trace_join/summary.md). 값은 3회 중앙값(범위).

| 장애 | 정밀도 | 트리거 | CPU 대기 발견 | CPU 대기 오귀속 | I/O 대기 발견 | 원인 제시율 | 제시한 원인 정확도 |
|---|---|---|---|---|---|---|---|
| CPU | thread | 2/3 | 80% (77~82) | **0%** | 3% | 46% | **76%** |
| CPU | process | 2/3 | 100% | **79%** (76~81) | 7% | 81% | 41% |
| 디스크 | thread | 3/3 | 25% | 0% | 7% (4~8) | 40% | **99%** |
| 디스크 | process | 3/3 | 100% | 96% | 28% (26~35) | 81% | 100% |

- 트리거된 10회 모두 번들 검증 통과. 장애 시작 후 1~13초 안에 첫 느린 스팬이 증거를 얼림
- 정상 구간 오탐: 모든 조건에서 0.4~0.6% (정상 요청 4,000개 중 약 20개에 원인을 붙임)
- 플래그 비용 (초당 약 950 스팬):

| 조건 | 에이전트 CPU | 메모리(RSS) | 수신기 |
|---|---|---|---|
| 플래그 off | 1.38% | 123 MB | 404 (버림) |
| `trace_ingest` | 1.45% (+0.07%p) | 128 MB (+5 MB, 스팬 약 3.8만 개 보관) | 200 |
| `trace_ingest` + `trace_trigger` | 1.48% (+0.10%p) | 129 MB | 200 |

- 실행 중 켜고 끄기 (3/3회 같음): 켠 상태 200 → `PATCH`로 끔 → 수신기 404, 들고 있던 스팬 0개(상태에서 사라짐) → 다시 켬 → 200. 감사 이력에 두 변경이 남음

### 해석

**스레드 단위로 붙이면, 붙인 원인은 믿을 만하다.** CPU 장애에서 스레드 단위 결합은 실제 run-queue 대기의 80%를 찾았고, 다른 요청의 대기를 잘못 붙인 건 사실상 0이었습니다. 원인을 내놓은 요청에서는 CPU 장애 76%, 디스크 장애 99%가 맞았습니다.

**프로세스 단위는 많이 붙이지만 많이 틀린다.** 스팬에 스레드 정보가 없으면 같은 프로세스의 모든 대기를 붙이게 되는데, CPU 장애에서 그렇게 붙인 대기의 79%가 다른 요청 것이었습니다. 원인 제시율은 81%로 높아 보이지만 정확도는 41%로 떨어집니다. 디스크 장애에서 프로세스 단위 정확도가 100%로 나온 건 그 장애에선 모든 느린 요청의 원인이 디스크였기 때문이고, 같은 조건에서 CPU 대기는 96%가 오귀속이었습니다. 그래서 OTel 스팬에 `thread.id`를 넣는 것(OTel 시맨틱 컨벤션에 이미 있는 속성)이 사실상 필수입니다.

**못 찾는 건 주로 "짧은 대기"와 "남이 대신 한 I/O"다.** 스레드 단위에서 원인 제시율이 40~46%에 그친 이유는 두 가지입니다.
1. REWIND는 평소 비용을 줄이려고 run-queue 대기 5 ms 이상, 블록 I/O 10 ms 이상만 기록합니다(그 아래는 표본만). 그래서 결합된 대기는 항상 **하한**이고, 짧은 대기가 쌓여 느려진 요청은 `none`이 됩니다.
2. fsync의 시간 대부분은 그 스레드가 낸 I/O가 아니라 ext4 저널 커밋(jbd2 스레드가 냄)과 다른 쓰기를 기다리는 시간입니다. REWIND의 블록 이벤트는 I/O를 낸 스레드에 귀속되므로, 요청 스레드에는 그 일부만 붙습니다. I/O 대기 발견율이 3~7%로 낮은 원인입니다.

즉 지금 PoC는 "원인을 말했다면 거의 맞다"까지는 왔고, "모든 느린 요청에 원인을 말한다"는 아직 아닙니다.

**비용은 작다.** 초당 약 950 스팬을 받아 보관하는 데 에이전트 CPU가 0.07~0.10%p, 메모리가 약 5 MB 늘었습니다. 플래그를 끄면 수신기가 바로 404를 돌려주고 보관하던 스팬을 비웁니다.

### 한계

- 단일 WSL2 호스트, 조건당 3회. CPU 장애 6회 중 2회는 100 ms를 넘는 스팬이 한 번도 없어(최대 77·84 ms) 트리거가 걸리지 않았고, 그 2회는 결합 지표에서 빠졌습니다. 트리거가 안 걸린 건 임계값대로 정상 동작한 것입니다
- 정답 라벨은 schedstat과 fsync 시간에서 나옵니다. fsync 안의 "I/O 대기"에는 잠금 대기 등도 섞여 있어 순수한 디스크 대기는 아닙니다
- 앱 하나, 언어 하나(Go, 워커를 OS 스레드에 고정). 고루틴·async처럼 요청이 스레드를 옮겨 다니는 런타임에선 `thread.id`가 요청을 대표하지 못해 프로세스 단위로 내려갑니다
- 스팬과 커널 이벤트의 시간 맞춤은 에이전트의 mono→wall 변환에 의존합니다. 앱이 다른 호스트에 있거나 시계가 어긋나면 결합하지 않습니다(`host.name`이 다르면 `none`)
- 다중 노드, 실제 OTel Collector 경유는 미검증. OTLP protobuf는 미지원(JSON만)
- 앱의 pid가 마지막 상태 키프레임 이후에 생긴 프로세스면 매핑에 실패해 `none`이 됩니다(키프레임 주기만큼 지연)

### 재현

```bash
# WSL/리눅스에서 root로
go build -o rewind ./cmd/rewind && go build -o tracedemo ./cmd/tracedemo
experiments/q_trace_join.sh ./rewind ./tracedemo out/join 3 "cpu disk" "1 0"
DUR=40 experiments/q_overhead.sh ./rewind ./tracedemo out/overhead 3
python3 experiments/q_summarize.py out
```

채점 기준은 [`experiments/lib/q_eval.py`](../experiments/lib/q_eval.py)에 있습니다.
