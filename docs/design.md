# REWIND 설계 문서

> 장애 이전·이후의 커널 이벤트를 **제한된 리소스로** 기록하고, 장애 시 **증거를 자동 보존**하는 인프라 블랙박스.
> 이 문서는 구현된 MVP(단일 Linux 노드)의 구조와, 주요 결정마다 검토한 대안과 트레이드오프를 기록한다.

## 1. 전체 구조

```
 ┌───────────────────────────── kernel ─────────────────────────────┐
 │ tp_btf: sched_wakeup/_new/switch/process_exit                     │
 │         block_rq_insert/issue/complete                            │
 │         tcp_retransmit_skb, inet_sock_set_state                   │
 │   ├─ 측정마다: per-CPU log2 히스토그램 + 카운터 갱신 (항상)          │
 │   ├─ 정책(rw_cfg map)으로 필터: 임계값 / 1-in-N 샘플링 / focus      │
 │   └─ 통과한 것만 BPF_MAP_TYPE_RINGBUF(8 MiB, 전달 전용)로 submit     │
 │      reserve 실패 → stats[src][LOST]++  (유실은 숨기지 않음)        │
 └──────────────────────────────┬────────────────────────────────────┘
                                │ 104-byte 고정 레코드
 ┌──────────────────────────── agent (Go) ──────────────────────────┐
 │ readLoop ──Append──▶ Rolling Buffer (chunk pool, pre 32 + post 32 MiB)
 │                                                                   │
 │ 1s tick: Sampler(히스토그램 delta, PSI, /proc/stat, snmp, top CPU) │
 │          → Governor(예산 초과/유실 시 정책 coarsen)                 │
 │          → Trigger Engine(연속 윈도·히스테리시스·기준선 상대 임계값) │
 │          → State machine                                           │
 │   NORMAL → TRIGGERED → CAPTURING → PERSISTING → COOLDOWN → NORMAL   │
 │                                   └─ goroutine: bundle.Write + analysis
 │ HTTP: /api/* (Investigation API), /metrics, 대시보드(embed)         │
 └───────────────────────────────────────────────────────────────────┘
          incident-{uuid}/ manifest.json, pre/post-events.jsonl.gz,
                           metrics.json, capture-stats.json, analysis.json
```

| 패키지 | 역할 |
|---|---|
| `bpf/` | eBPF C (CO-RE, tp_btf). `rewind.h`가 커널/유저 공용 레코드 정의 |
| `internal/kbpf` | bpf2go 로더, attach, 카운터/히스토그램 읽기, map memlock 측정 |
| `internal/event` | 104B 레코드 디코더, JSON 스키마, monotonic↔wall 변환 |
| `internal/rolling` | 고정 예산 chunk 기반 Rolling Buffer |
| `internal/sampler` | 초당 Sample (항상 켜진 저비용 기준선 증거) |
| `internal/trigger` | 장애 **감지** (원인 판단 아님) |
| `internal/capture` | 상태 머신, governor, Prometheus collector |
| `internal/bundle` | 원자적 기록, 검증, 보존 정책, export |
| `internal/analysis` | 규칙 기반 조사 엔진 |
| `internal/api` | Investigation API + 대시보드 서빙 |
| `cmd/rewind` | `check / agent / serve / analyze / verify` |
| `cmd/rwbench` | 실험용 워크로드(정답 데이터 생성용, 분석기에 입력 금지) |

## 2. 핵심 결정과 트레이드오프

### 2.1 커널 전달 경로와 이력 저장소의 분리
- **결정**: BPF ringbuf는 **전달 통로**로만 쓰고, 장애 이전 이력은 사용자 공간 Rolling Buffer가 보관한다.
- **이유**: ringbuf가 가득 차면 `bpf_ringbuf_reserve`가 실패한다. 이걸 이력 저장소로 쓰면 "오래된 것을 덮어쓰기"가 불가능하고, 유실이 최신 이벤트에서 생긴다.
- **대안**: `BPF_MAP_TYPE_PERF_EVENT_ARRAY`(per-CPU 버퍼, CPU 간 순서 보장 없음, 메모리가 CPU 수에 비례) → ringbuf가 메모리 효율과 순서 면에서 우위라 채택하지 않음. BPF map 안에 원형 버퍼 직접 구현 → 처음엔 verifier 제약과 동시성 문제로 기각.
- **추가(선택 기능)**: 커널 5.12+의 fetch-and-add로 CPU별 슬롯 예약 + 완료 카운터, 뱅크 2개 전환으로 동시성 문제를 풀어 `history.store=kernel`로 제공([kernel-ring.md](kernel-ring.md)). 기본은 여전히 이 절의 구조. 측정상 sampled 기록에서 이득은 에이전트 CPU(약 0.08 core)뿐이고, full 기록은 hook 비용이 약 1.8배라 고부하 노드에서는 1초 안팎만 담음.

### 2.2 커널 내 집계 + 선별 전송 (Normal Mode)
- 모든 측정은 per-CPU log2(µs) 히스토그램과 카운터에 **항상** 반영된다. 이벤트 전송은 임계값 이상 + 1-in-N 샘플만.
- `sched_switch`는 부하 시 초당 수십만 회다. 전부 올리면 CPU 예산(0.05 core)을 지킬 수 없다.
- 그 결과 생기는 **증거 공백**(임계값 미만의 정상 이벤트가 없음)을 메우기 위해 초당 Sample(히스토그램 delta 포함)을 metrics.json에 함께 저장한다. 그래서 장애 이전의 "정상 분포"를 사후에 비교할 수 있다.
- 트레이드오프: 장애 이전의 개별 이벤트는 이상치 위주로만 남는다. 분석 엔진과 UI가 이를 매번 고지한다.

### 2.3 Run-queue latency 정의
- wakeup/wakeup_new → 실제 실행, 그리고 **선점된 태스크**(`prev->__state == TASK_RUNNING`)의 재대기 → 실행까지 모두 포함한다(runqlat 방식).
- wakeup만 재면 선점 대기를 놓치므로 "전체 run-queue latency"라고 부를 수 없다. 이벤트에 `sched_kind`(wakeup/wakeup_new/preempt)를 남긴다.
- 맵은 `LRU_HASH`를 쓴다(C 선언은 16384, 로더가 적재 시 65536으로 키운다. LRU가 가득 차면 가장 오래 기다린 항목부터 버리므로 크기가 곧 긴 대기의 보존 한도다). 대기 중 종료한 태스크는 `sched_process_exit`에서 삭제하고 LRU로 자동 회수한다. 중복 wakeup은 최신 enqueue로 덮어쓴다. 10초를 넘는 지연은 stale/PID 재사용으로 보고 버리되 카운트(`sched_delay_over_10s_discarded`)한다.

### 2.4 Block I/O 식별자와 발행자
- `tp_btf`로 `struct request *`를 받아 키로 쓴다. 일반 tracepoint 인자로는 request 포인터를 받을 수 없다(커널에서 확인함).
- 발행자는 `block_rq_insert` 시점의 태스크(대개 제출자)로 기록하고, insert가 없으면 `block_rq_issue` 시점(kworker/flusher일 수 있음)으로 기록한다. 어느 쪽인지 `issuer_src`로 표시하고, 완료 시점의 PID는 쓰지 않는다.
- 진행 중 요청 맵 `rq_infos`도 `LRU_HASH`다. C 선언은 8192지만 로더가 적재 시 `MaxEntries`를 65536으로 키운다(프로그램은 같고 맵만 크다). 가득 차면 가장 오래된 요청, 즉 가장 느린 요청부터 밀려나 그 완료는 지연을 잴 수 없다. 커널 메모리는 맵별 `rewind_bpf_map_memlock_bytes`로 보인다.
- 측정값은 **issue→complete**이고, 애플리케이션 I/O 대기시간과 다르다고 명시한다. 부분 완료는 첫 완료에서 측정을 끝낸다(한계로 문서화).

### 2.5 TCP
- 재전송 tracepoint는 타이머/softirq 컨텍스트에서 실행되므로 `pid/comm`은 **끼어든 태스크**다. `pid_semantics: interrupted_context_not_socket_owner`로 표시한다.
- 소켓 cgroup(`sk_cgrp_data`)은 CO-RE로 존재할 때만 읽는다. IPv4/IPv6를 구분하고, payload는 읽지 않는다.
- 구현 중 실제 버그를 하나 고쳤다. `BPF_CORE_READ_INTO`가 `u8[16]` 대상에 1바이트만 복사해서 주소가 `10.0.0.0`처럼 나왔다. 그래서 `bpf_core_read(dst, 4|16, &field)`로 크기를 명시했다.

### 2.6 Rolling Buffer: chunk 소유권 이전 vs 전체 복사
| | chunk 소유권 이전 (채택) | 전체 버퍼 복사 |
|---|---|---|
| Freeze 비용 | 포인터 이동 O(#chunk) | 최대 32 MiB memcpy + 할당 |
| reader 정지 | 없음 (mutex 수 µs) | 복사 동안 지연 또는 이중 버퍼 필요 |
| 최대 메모리 | 고정 64 MiB 풀 | 복사본만큼 추가 (최대 2배) |
| 단점 | 영속화 중에는 다음 장애용 이력이 줄어듦 (reserve 4 chunk) | 단순함 |
- 레코드 104B 고정, chunk 256 KiB. 워밍업 후 `Append`는 할당 0회, 약 24 ns다(`go test -bench`).
- 시간 상한(120초)과 용량 상한(32 MiB)을 동시에 적용한다. 실제 보존 범위는 **가장 오래된 이벤트 timestamp**로 기록하고 manifest의 `observation.pre`에 남긴다.

### 2.7 Trigger: 기준선 상대 임계값
- 처음에는 고정 임계값(CPU PSI ≥ 60%)을 썼다. 그런데 실험 환경(WSL2, 다른 배포판의 k3s/docker와 커널 공유)은 **유휴 상태에서도** CPU PSI 중앙값이 47%, p90이 72%였다. 에이전트 시작 4초 만에 오탐이 났고, 그 cooldown 동안 실제로 주입한 장애를 놓쳤다(실험 A 1차 시도).
- **결정**: 유효 임계값 = `max(절대 임계값, 기준선 p90 × 1.2)`. 기준선은 rule이 armed이고 임계 미만인 윈도에서만 학습하고(장애가 기준선을 오염시키지 않도록), 표본이 30개 미만이면 발동하지 않는다(기준선 없이는 탐지하지 않음).
- **기준선 상승 제한**: clear 수준(임계값 × `clear_ratio`) 아래 값은 그대로 학습한다. clear 수준과 임계값 사이 값은 **현재 기준선 분위수 값을 넘지 않게** 잘라서 학습한다. 이전에는 "현재 기준선 +2%"까지 허용했는데, 잘린 값이 다시 분위수를 올려 복리로 쌓였다(창의 10%가 찰 때마다 +2%, 분당 약 4%). 그보다 느리게 올라오는 장애는 임계값이 늘 앞서 달아나 영영 발동하지 않았다. 지금은 이 구간 값이 기준선을 유지할 수는 있어도 올리지는 못한다.
  - 대가: 워밍업(표본 30개) 이후 기준선은 이 구간 값으로는 올라가지 않는다. 평상시 부하가 실제로 커져 임계값을 넘으면 한 번 incident가 되고(그 뒤 rule은 clear 될 때까지 disarmed), 부하가 clear 수준 아래로 내려와야 다시 학습된다. 절대 임계값이 지배하는 구간(기준선 × factor < 절대 임계값)에서는 clear 수준 아래 성장분이 그대로 학습된다. 워밍업 표본은 상한 없이 학습하므로, 시작 시 호스트의 평상시 변동 범위를 보아야 한다.
- 연속 윈도(debounce)로 순간 스파이크를 거르고, 히스테리시스(`clear_ratio`)로 경계값에서 반복 발동을 막고, 노드 단위 cooldown을 둔다.
- **히스테리시스 재무장**: 발동한 rule은 **유효한** 윈도가 `consecutive`개 **연속으로** clear 수준 아래여야 다시 armed가 된다. clear 수준과 임계값 사이의 유효 윈도는 카운트를 0으로 되돌린다(산발적인 하락으로 재무장하지 않도록). 유효하지 않은 윈도(`min_count` 미만 표본 — 블록 정지로 완료가 끊긴 경우 —, sampler의 procfs 읽기 실패)는 정상화의 증거가 아니므로 카운트를 올리지도, 되돌리지도 않는다. 그래서 유휴 장치도 결국 재무장된다.
- **sampler 읽기 실패**: PSI·`/proc/stat`·`/proc/net/snmp` 읽기가 실패하면 직전 누적값을 유지하고, 그 tick의 신호를 `invalid_signals`에 표시한다(값 0, 트리거는 유효하지 않은 윈도로 취급). 이전에는 0을 누적값으로 써서 uint64 차분이 넘쳐 PSI가 그 tick과 다음 tick에 100%로 읽혔다. 다음 성공 시 PSI는 마지막 성공 이후 경과 시간으로 나눈다. 실패 수는 `rewind_sampler_read_errors_total{source}`와 status의 `sampler_read_errors`로 보인다. 진행 중이거나 cooldown 중에 들어온 trigger는 관련 신호(`related_signals` / `late-signals.jsonl`)로 남긴다.
- 대안: EWMA·z-score는 PSI처럼 하한(0)에 몰리고 꼬리가 긴 분포에서 불안정해서 분위수 방식을 택했다.

### 2.8 Adaptive Capture와 Governor
- 장애 유형(cpu/disk/network/manual)에 맞춰 해당 소스만 임계값을 낮추고 샘플링 비율을 높인다. 다른 소스는 Normal 정책을 유지한다.
- 종료 조건: 지정 시간(30초) 또는 post 예산 소진(이때는 자동으로 rolling 이력으로 복귀).
- **Governor**: 커널 전송률이 예산(Normal 5k/s, Incident 40k/s)을 넘거나 ringbuf 유실이 생기면 레벨을 올린다(임계값 ×2^L, 샘플링 1/(N·4^L)). 부하가 예산의 1/4 아래로 10초 유지되면 한 단계씩 완화한다. 조정 내역은 incident의 `capture-stats.json`에 남는다.
- 상태가 바뀐 직후 첫 tick은 governor가 판단하지 않는다. 그 구간은 이전 모드의 커널 정책으로 수집됐기 때문이다(예: Persisting 첫 tick의 Incident 정책 전송률을 Normal 예산과 비교하면 잘못 레벨을 올린다).
- `capture-stats.json`의 `kernel_policy_applied`는 실제로 설치된 정책이다. `normal`은 freeze 시점 레벨(pre 창), 캡처 모드(`incident:<category>` 또는 `capture:normal`)는 캡처 시작 레벨, 캡처 중 레벨이 올랐으면 `<mode>@max_level`에 최고 레벨 정책을 남긴다. focus 필터도 포함한다. 레벨 자체는 `governor_level_at_freeze` / `_capture_start` / `_capture_max`에 있다.
- **캡처 종료와 reader 지연**: 캡처를 끝낼 때 ringbuf reader가 종료 시각 이후 이벤트를 읽을 때까지(또는 10 ms 동안 새 이벤트가 없을 때까지) 최대 100 ms 기다린 뒤 post를 닫는다. 그래도 종료 시각 이전에 찍혔는데 닫은 뒤 읽힌 이벤트는 다음 이력으로 가고, manifest `loss.arrived_after_capture_end`에 센다(조용히 빠지지 않게). freeze 경계는 기존대로 writer가 timestamp로 pre/post를 다시 나눈다.

### 2.9 Incident Bundle
- **Raw seal (기본)**: 캡처 직후에는 메모리의 이벤트 chunk·키프레임 압축 엔트리·메타데이터를 변환 없이 파일 1개(`sealed-incident-<id>.rwseal`)로 봉인만 하고, 아래의 번들 생성(`bundle.Write`)은 노드가 조용해진 뒤·처음 열 때·다른 머신에서 한다(`bundle.Materialize`). 결과 번들은 같다. 근거와 비용은 [raw-seal.md](raw-seal.md). `--seal=false`면 아래 과정을 캡처 직후에 바로 한다.
- 임시 디렉터리(`.tmp-incident-*`)에 쓰고, 파일마다 fsync한 뒤 같은 파일시스템 안에서 rename으로 공개한다. 중간에 크래시하면 다음 시작 시 `.incomplete`로 표시한다.
- 이벤트는 monotonic timestamp로 정렬해서 저장한다. ringbuf 순서는 CPU 간에 근사적일 뿐이다.
- 디스크: 쓰기 전에 남은 공간을 점검한다(`min_free` 1 GiB 또는 10%). 부족하면 **증거 저장을 포기**한다(애플리케이션 우선). 전역 1 GiB / incident당 128 MiB / 최대 50개 제한을 두고, 오래된 것과 미완성부터 정리한다.
- per-incident 상한을 넘으면 pre는 가장 오래된 것부터, post는 가장 최신 것부터 잘라낸다(트리거에 가까운 증거 우선). 잘라낸 수는 manifest에 기록한다.
- per-incident 상한에는 이벤트 외 파일도 들어간다. metrics.json, capture-stats.json, state 키프레임, state-summary를 먼저 쓰고 크기를 잰 뒤, 상한에서 그 크기와 analysis.json·manifest용 예비분(4 MiB)을 뺀 나머지를 이벤트에 준다. 다만 이벤트는 예비분을 뺀 몫의 1/4을 최소로 보장한다. 키프레임만 남고 이벤트가 없는 번들은 쓸모가 없기 때문이다. 그래서 상한을 넘을 수 있고, 넘은 바이트는 `loss.size_cap_overshoot_bytes`에 기록한다(manifest 자체는 제외). 전역 상한 정리(prune)는 쓰기 전에 per-incident 상한만큼 자리를 비우고, 쓴 뒤 실제 크기로 다시 정리한다.
- 대안: SQLite/Parquet. 장애 단위 이식성(tar 하나로 전달)과 의존성 0을 위해 JSONL+gzip을 택했다. 크기 효율은 Parquet가 낫다.

### 2.10 시간과 식별자
- 커널은 `bpf_ktime_get_ns()`(CLOCK_MONOTONIC)를 쓴다. 에이전트가 1초마다 (mono, wall) 쌍을 기록하고, 변환할 때는 이벤트 직전 쌍을 사용한다. 그래서 NTP step이 일어나도 그 이후 이벤트에만 영향이 가고, 번들 안의 순서는 항상 mono 기준이다.
- 프로세스 식별자는 `(boot_id, pid, task_start_ns)`다. BPF에서 `group_leader->start_time`을 직접 읽으므로, 프로세스가 사라진 뒤에도 식별자가 남는다.

### 2.11 Investigation Engine
- 입력은 번들 파일뿐이다. 실험 정답(`results/*/ground_truth*.json`)은 코드 경로상 읽을 수 없다.
- 이벤트를 스트리밍으로 집계한다(엔티티 맵 상한 20,000, 지연 분포는 reservoir 4,096). 메모리가 이벤트 수에 비례해 늘지 않는다.
- 후보마다 지지 증거와 반대 증거를 내고, 각각을 `fact`/`inference`로 표시한다. 점수 4 이상이면 supported, 2 이상이면 weak, 그 외는 not_supported다. 전부 not_supported이면 **Unknown**이다.

## 3. 보안·안전
- API는 기본으로 `127.0.0.1`에만 바인딩한다(Helm 기본값도 같음, `kubectl port-forward`로 접속). 상태를 바꾸는 요청(controls, 수동 trigger)은 `--control-token-file`이 있으면 Bearer 토큰, 없으면 loopback만 허용한다. 조회는 `--read-token-file`이 있으면 loopback 밖에서 토큰이 필요하다(`/readyz` 제외). 자세한 위협 모델은 console.md의 보안 검토.
- 경로 입력은 UUID 정규식으로 검증한다(path traversal 방지). 패킷 payload, HTTP body, 인증 정보는 수집하지 않는다.
- 필요 권한: `CAP_BPF` + `CAP_PERFMON`(tp_btf attach, ringbuf), `CAP_SYS_RESOURCE`(memlock, 5.11+에서는 불필요). MVP는 root로 실행하고 검증했으며, capability 최소화는 K8s 단계 과제다.

## 4. 실행 환경에 관한 정직한 고지
- 검증 환경은 **WSL2 커널 6.6.87.2**(Hyper-V 경량 VM, Ubuntu 24.04)다. 스펙이 권장한 "독립 Linux VM"과는 다르다.
  - eBPF, BTF, PSI, cgroup v2, tracepoint는 **실제 Linux 커널 기능**으로 동작한다(`rewind check`로 확인).
  - 디스크는 가상 디스크(vhdx)라서 block latency 절대값은 물리 디스크와 다르다.
  - 같은 VM의 다른 WSL 배포판(docker-desktop/k3s)과 커널을 공유하므로 배경 부하가 크다. 이 점은 오히려 trigger 설계를 현실적으로 다듬는 계기가 됐다(2.7).
