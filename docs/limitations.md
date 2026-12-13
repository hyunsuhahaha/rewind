# 관측 한계와 해석 주의사항

REWIND가 기록하는 증거가 **무엇을 의미하고 무엇을 의미하지 않는지**를 정리한다. 분석 엔진과 대시보드는 같은 내용을 incident마다 고지한다.

## 이벤트 의미

| 이벤트 | 측정하는 것 | 측정하지 않는 것 | pid/comm의 의미 |
|---|---|---|---|
| `sched_latency` | runnable(wakeup·wakeup_new·선점 후 재대기)이 된 순간부터 CPU에서 실행되기까지 | lock·I/O로 인한 sleep 시간, CFS throttling 시간(별도 지표) | 지연된 태스크 자신 |
| `block_latency` | block request의 issue→complete | 애플리케이션 관점의 I/O 대기(페이지 캐시, fs 락, writeback 대기 포함) | `rq_insert` 시점의 태스크(대개 제출자), 없으면 `rq_issue` 시점(kworker/flusher일 수 있음) |
| `tcp_retransmit` | 커널이 세그먼트를 재전송한 사실 | 손실 위치(로컬 qdisc/NIC, 경로, 원격), 방화벽 문제 여부 | 타이머/softirq가 **끼어든** 태스크. 소켓 소유자가 아님 |
| `tcp_state` | TCP 상태 전이 | 전이 사유 | 위와 같음 |

## 데이터 커버리지
- **Normal Mode의 선별 기록**: 장애 이전 개별 이벤트는 임계값(sched 5 ms, block 10 ms) 이상인 것과 1-in-N 샘플만 있다. 임계값 미만 이벤트가 없다고 해서 그런 일이 없었던 게 아니다. 초당 히스토그램(`metrics.json`)이 전체 측정을 낮은 해상도로 대신 보여준다.
- **장애 이후 관측으로 이전 상황을 추정하지 않는다**: 분석 엔진의 기준선은 trigger 10초 이전 sample로만 계산한다.
- **보존 범위는 이벤트 발생률에 따라 달라진다**: 32 MiB / 104 B ≈ 32만 이벤트, 최대 120초다. 실제 범위는 manifest `observation.pre`의 `seconds`와 `events`에 기록한다.
- **히스토그램 백분위는 log2 버킷 상한값**이다(`p99_le_us`). 정확한 값이 아니라 "p99 ≤ X"라는 의미다.
- **유실 구분**: 커널 ringbuf 유실(`kernel_ringbuf_lost`), 정책 필터(`kernel_policy_filtered`), 의도적 샘플링(`kernel_sampled_out`), 사용자 공간 drop(`userspace_dropped`, `post_budget_dropped`), 정상 ageing(`history_evicted`)을 따로 센다. 앞의 것만 "실패"다.
- 커널 카운터는 per-second sample 단위로 집계하므로 윈도 경계에서 ±1초 오차가 있다.

## 시간·식별자
- 단일 노드 timeline만 보장한다. 노드 간 전역 순서는 보장하지 않는다.
- wall clock은 1초 주기 (mono, wall) 쌍으로 변환하므로, wall clock이 step되면 그 이후 이벤트만 영향을 받는다.
- pid만으로는 프로세스를 식별하지 않는다. `(boot_id, pid, task_start_ns)`를 사용한다.

## 인과
- 분석 결과는 **상관관계에 근거한 가설의 순위**이고, 원인 확정이 아니다. "top CPU consumer"가 지연의 원인이라는 증거는 없다.
- 지지하는 측정 증거가 없으면 `Unknown`이다.

## 자원·운영
- 에이전트가 종료되거나 노드가 죽으면 메모리 안의 이력(아직 번들이 안 된 것)은 사라진다.
- 디스크 여유가 `min_free`(1 GiB 또는 10%) 미만이면 번들을 만들지 않는다(애플리케이션 우선). 이 경우 `incident_persist_failures_total`과 status의 `skipped_low_disk`로 드러난다.
- 같은 노드에서 동시에 진행되는 incident는 1개뿐이다. 진행 중이나 cooldown 중의 신호는 관련 신호로만 기록하고, 별도 번들을 만들지 않는다.
- 에이전트 CPU 지표(프로세스 CPU)에는 **커널 안 eBPF 실행 시간이 포함되지 않는다.** 이 시간은 hook을 부른 태스크에 잡힌다. 스케줄러가 바쁜 노드에서는 커널 안 비용이 유저스페이스 비용보다 클 수 있다(실험 E: switch 부하에서 0.34코어, tls backend로 0.12코어). `bpftool prog show`에서 `rw_` 접두사 프로그램의 `run_time_ns`로 확인한다.
- 스케줄러 hook은 컨텍스트 스위치가 극단적으로 많은 워크로드에서 처리량을 낮춘다(tls 기준 −13.9%).
- task local storage backend는 커널 6.2 이상에서만 쓴다. 그보다 낮은 커널에서는 lru backend로 돌아가고 비용이 더 크다.
- 번들에는 에이전트 자신(status 폴링 등)의 이벤트가 2–10% 섞인다.
- **governor는 노드 전체 예산 하나를 쓴다.** 이벤트율이 예산을 넘으면 sched·block 샘플링과 재전송부터 줄인다. 소켓 재구성에 쓰는 TCP 상태 전이는 레벨 4까지 건드리지 않고(`TCPProtectLevels`), 그 위에서만 1/4^(L−4)로 줄인다. 레벨 5 이상에서 만든 번들의 소켓 재구성은 전이 누락이 있을 수 있다(`capture-stats`의 governor 레벨로 확인). 소스별 예산 분리는 하지 않았다.
- **트리거 기준선 상승 제한.** 임계값의 clear 비율 아래 값은 그대로 학습한다. 그 위(임계값 바로 아래 구간)의 값은 현재 기준선보다 최대 2%까지만 높게 학습한다. 서서히 시작하는 장애가 기준선을 끌어올려 영영 발동하지 않는 문제를 막기 위함이다. 대신 실제 부하가 빠르게 늘면 기준선이 따라가는 데 시간이 걸린다(분당 약 4%).
- **focus 필터.** cgroup id는 그 cgroup과 모든 하위 cgroup에 맞는다(최대 16단계). 파드 cgroup id를 지정하면 파드의 컨테이너가 모두 포함된다. block 이벤트는 요청을 넣은 태스크 기준이다. writeback처럼 kworker가 내는 I/O는 원래 프로세스의 focus에 걸리지 않는다.
- **준비(readiness)의 의미.** 제어 루프가 10 s 안에 돌았고, 키프레임이 켜져 있으면 마지막 주기 수집이 성공했고 오래되지 않았다(키프레임 주기 × 5, 최소 15 s)는 뜻이다. 트리거 때만 읽는 컴포넌트(slab, interrupts, limits)의 실패는 다음 장애 전까지 다시 확인할 수 없으므로 degraded로만 표시하고 준비 상태는 막지 않는다.
- Agent RSS에는 BPF map 메모리(ringbuf 8 MiB 등, `rewind_bpf_map_memlock_bytes`)가 포함되지 않는다. 전체 관측 비용은 둘을 합쳐서 봐야 한다.

## 검증 환경
- WSL2(커널 6.6, Hyper-V 경량 VM)에서 검증했다. 가상 디스크라서 block latency 절대값은 물리 장비와 다르다. 다른 WSL 배포판과 커널을 공유하므로 배경 부하가 결과에 섞여 있다(design.md §4).
- 단일 노드 k3s(VirtualBox Ubuntu 24.04, 커널 7.0)에 Helm으로 배포해 장애 4종을 주입했다(docs/sre-validation.md). 이 VM에서 상시 수집 시 HTTP 처리량이 약 −58%였다.
- 다중 노드 클러스터, 물리 서버, 다른 커널 버전(5.x)에서는 아직 검증하지 않았다.

## 실험으로 확인한 신호 한계

- **I/O PSI는 비동기 I/O 포화를 보지 못한다.** libaio/io_uring 제출자와 writeback은 io_schedule에서 잠들지 않는다. 실험 B에서 디스크가 100% 바쁘고 큐 깊이가 약 60이었는데도 I/O PSI는 1% 미만이었다. 그래서 `/proc/diskstats` 큐 깊이를 함께 쓴다.
- **CPU PSI는 소음이 많은 호스트에서 판별력을 잃는다.** WSL2 측정 환경의 유휴 PSI 중앙값은 40~80%였다. 상한(95)에 막히면 rule을 `insensitive`로 표시하고 `runnable_per_cpu`를 쓴다.
- **ringbuf 전달 지연.** freeze 직전에 커널이 타임스탬프를 찍은 이벤트가 freeze 뒤에 읽힐 수 있다. 저장할 때 커널 타임스탬프로 pre/post를 재분할하고, 옮긴 개수를 기록한다.

## 상태 스냅샷 (실험 H–L)

- **minisocket**: TIME_WAIT/NEW_SYN_RECV는 `inet_sock_set_state` 이벤트가 없다. 그래서 키프레임 사이에서는 재구성하지 않고 직전 키프레임 값만 보여 준다. 재구성 정확도(실험 J)도 이들을 제외하고 계산했다.
- **프로세스 신선도**: 프로세스 테이블에는 fork/exit 델타 이벤트를 붙이지 않았다. 키프레임 사이의 프로세스 상태는 최대 키프레임 주기(평상시 2 s, 캡처 중 1 s)만큼 오래된 값이다.
- **키프레임 비원자성**: 한 키프레임 안의 테이블들은 서로 다른 순간에 읽힌다. 읽기 skew(약 14 ms)를 키프레임마다 기록한다.
- **cgroup PSI**: iterator가 읽는 `psi_group.total`은 커널이 약 2 s 주기로 집계한다. 그래서 2 s보다 짧은 구간의 cgroup PSI 비율은 의미가 없다. 트리거 시점 비율은 최소 1.9 s 간격의 키프레임 쌍으로 계산한다(실험 L에서 찾은 버그).
- **누적 카운터의 역행**: `/proc/stat`의 iowait는 줄어들 수 있다(proc(5)). 모든 누적 카운터 델타는 역행하면 0으로 본다. CPU 바쁨 비율은 idle+iowait 합계로 계산한다. softnet은 CPU 수가 바뀐 구간을 건너뛴다. cgroup throttled 비율은 키프레임 사이에 CFS period가 5개 이상일 때만 계산한다(유휴 파드의 1/1 = 100% 잡음 방지).
- **프로세스 RSS 증가**: 기준 구간에서 처음 보인 시점의 RSS부터 잰다. 트리거 시점에만 보인 프로세스(직전 롤아웃 등)는 증가량에서 뺀다.
- **카운터형 지표의 오탐**: `listen_overflows`처럼 "1건이라도 있으면" 표시하는 지표는 평상시의 드문 drop에도 뜬다(무장애 대조군 3회 중 1회). 값과 기준선이 함께 표시된다.
- **시나리오 범위**: fd 고갈, conntrack 고갈, 하드웨어 I/O 오류, NUMA 불균형은 아직 시나리오로 검증하지 않았다. interrupts·limits를 트리거 시점에만 수집하는 결정은 이 범위 안에서 내린 것이다.
- **원인 분석과 상태 지표**: 조사 엔진은 상태 키프레임 지표를 증거로 쓴다(`internal/analysis/state.go`: cgroup 스로틀링, OOM, 메모리 압박, 소켓 누수 등). cgroup 간 교차검증은 같은 cgroup 또는 그 하위만 인정한다. 루트·slice 같은 조상의 PSI는 모든 자식을 포함하므로 증거가 되지 않는다(2026-12 리뷰 H1에서 수정).
- **K8s 기본 권한에서 파드 소켓**: Helm 기본값에는 SYS_ADMIN이 없어 파드 netns에 setns할 수 없다. 파드 소켓은 `/proc/<pid>/net/tcp`로 읽고, 커널 소켓 ID·LISTEN backlog·소켓별 누적 재전송이 없다. 그래서 파드 소켓은 tcp_state 이벤트로 재구성하지 않고(`keyframe_untracked`), `socket.listen_queue_full`과 `socket.retransmitting_sockets`는 파드에 대해 하한값이다(지표 detail에 표시). netns별 `ListenOverflows`·`RetransSegs` 카운터는 동작한다. `podNetnsIterator: true`가 이를 해소하지만 SYS_ADMIN·SYS_PTRACE와 AppArmor unconfined가 필요하다.
