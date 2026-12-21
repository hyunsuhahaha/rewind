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
- 지지하는 측정 증거가 없으면 `Unknown`이다. 1위 후보가 `weak`(독립 관측 하나뿐, 점수 2–3)여도 incident 판정은 `unknown`이다. 그 후보는 순위 목록과 요약에 "확인할 가설"로만 남는다.
- 상태 지표 점수에서 한 게이지 자신의 추세(`rising`)나 한 대상에 쏠린 정도는 독립 관측(+2)이 아니라 맥락(+1, 후보당 한 번)이다. 그래서 CLOSE_WAIT·TIME_WAIT·fd·파일시스템 사용률·D 상태 스레드 하나만 오른 경우는 계속 오르더라도 `weak`에 머문다.

## 자원·운영
- 에이전트가 종료되거나 노드가 죽으면 메모리 안의 이력(아직 번들이 안 된 것)은 사라진다.
- 디스크 여유가 `min_free`(1 GiB 또는 10%) 미만이면 번들을 만들지 않는다(애플리케이션 우선). 이 경우 `incident_persist_failures_total`과 status의 `skipped_low_disk`로 드러난다.
- 같은 노드에서 동시에 진행되는 incident는 1개뿐이다. 진행 중이나 cooldown 중의 신호는 관련 신호로만 기록하고, 별도 번들을 만들지 않는다.
- 에이전트 CPU 지표(프로세스 CPU)에는 **커널 안 eBPF 실행 시간이 포함되지 않는다.** 이 시간은 hook을 부른 태스크에 잡힌다. 스케줄러가 바쁜 노드에서는 커널 안 비용이 유저스페이스 비용보다 클 수 있다(실험 E: switch 부하에서 0.34코어, tls backend로 0.12코어). `bpftool prog show`에서 `rw_` 접두사 프로그램의 `run_time_ns`로 확인한다.
- 스케줄러 hook은 컨텍스트 스위치가 극단적으로 많은 워크로드에서 처리량을 낮춘다(tls 기준 −13.9%).
- task local storage backend는 커널 6.2 이상에서만 쓴다. 그보다 낮은 커널에서는 lru backend로 돌아가고 비용이 더 크다.
- 번들에는 에이전트 자신(status 폴링 등)의 이벤트가 2–10% 섞인다.
- **governor는 노드 전체 예산 하나를 쓴다.** 이벤트율이 예산을 넘으면 sched·block 샘플링과 재전송부터 줄인다. 소켓 재구성에 쓰는 TCP 상태 전이는 레벨 4까지 건드리지 않고(`TCPProtectLevels`), 그 위에서만 1/4^(L−4)로 줄인다. 레벨 5 이상에서 만든 번들의 소켓 재구성은 전이 누락이 있을 수 있다(`capture-stats`의 governor 레벨로 확인). 소스별 예산 분리는 하지 않았다.
- **트리거 기준선 상승 제한.** 임계값의 clear 비율 아래 값은 그대로 학습한다. 그 위(임계값 바로 아래 구간)의 값은 현재 기준선 값을 넘지 않게 잘라서 학습한다. 기준선을 유지할 수는 있어도 올릴 수는 없다. 서서히 시작하는 장애가 기준선을 끌어올려 영영 발동하지 않는 문제를 막기 위함이다. 대신 워밍업 이후 실제 부하가 그 구간을 지나 임계값을 넘도록 꾸준히 늘면 장애 1건으로 기록된다(design.md §2.7). 재arm은 유효한 윈도가 연속으로 clear 아래일 때만 되며, 표본이 부족하거나 읽기에 실패한 윈도는 세지 않는다.
- **focus 필터.** cgroup id는 그 cgroup과 모든 하위 cgroup에 맞는다(최대 16단계). 파드 cgroup id를 지정하면 파드의 컨테이너가 모두 포함된다. block 이벤트는 요청을 넣은 태스크 기준이다. writeback처럼 kworker가 내는 I/O는 원래 프로세스의 focus에 걸리지 않는다.
- **준비(readiness)의 의미.** 제어 루프가 10 s 안에 돌았고, 키프레임이 켜져 있으면 마지막 주기 수집이 성공했고 오래되지 않았다(키프레임 주기 × 5, 최소 15 s)는 뜻이다. 트리거 때만 읽는 컴포넌트(slab, interrupts, limits)의 실패는 다음 장애 전까지 다시 확인할 수 없으므로 degraded로만 표시하고 준비 상태는 막지 않는다.
- **키프레임 저장소 메모리**: `MaxBytes`는 링(첫 키프레임 전체 + 이후 행 단위 델타)과 델타 기준으로 쓰는 최신 키프레임 한 벌을 합해 제한한다. 번들 저장은 `FreezeWindow`로 당시의 압축 엔트리를 고정하고 전체 테이블을 한 프레임씩 복원한다. 인코더·요약기는 인접 프레임과 소수의 기준 프레임, 지표별 숫자 배열만 유지한다. 저장 중 고정한 압축 구간과 작업용 테이블은 `MaxBytes` 밖에 있으며, 최신 링에서 퇴거돼도 저장이 끝날 때까지 살아 있다. 따라서 `MaxBytes`는 프로세스 RSS의 상한이 아니다. API의 상태 조회는 여전히 전체 키프레임을 풀어 캐시하므로 큰 번들을 조회할 때의 메모리 사용량은 별도 제한이 필요하다.
- **커널 이력 링(`history.store=kernel`)** ([kernel-ring.md](kernel-ring.md))
  - 메모리 = 2 × CPU 수 × CPU당 슬롯 × 104 B, 에이전트 memory cgroup에 과금. Helm 기본 limit(256Mi)에서는 큰 링 불가
  - full 기록은 이벤트율에 따라 보관 시간이 정해짐(초당 100만 이벤트에서 뱅크당 128 MiB ≈ 1초). 고부하에서는 post 구간이 sampled로 자동 강등
  - CPU별로 보관 시간이 다름(바쁜 CPU가 먼저 덮임). status의 `min_retained_s`가 보장되는 길이
  - 크기·저장소 변경, 에이전트 재시작 시 링의 이력은 사라짐
  - freeze 복사 동안(full 26만 건에서 150–644 ms 관측) 제어 루프가 멈춰 status 응답이 늦어짐
  - 장애 주입(실험 T): sampled 기록에서는 30 s 정지·CPU 10 %에도 user 저장소와 차이 없음. kernel-full은 트리거 직전 1초 미만만 보존, 장애 시작부 소실
  - 커널 내부 트리거(실험 U): 에이전트가 멈춰도 장애 시작 0.4 s 안에 링 고정. 임계값은 노드별 보정 필요(이 VM에서 10 ms × 20은 정상 부하에 오발동), 기본 꺼짐. block 조건·실제 워크로드 오발동률·조건 검사 비용 미측정
  - 링 오브젝트를 user 모드에서 실으면 기존 오브젝트보다 느리게 측정됨(원인 미규명) → 기본은 기존 오브젝트, `--kernel-ring=on`일 때만 런타임 전환 가능
- Agent RSS에는 BPF map 메모리(ringbuf 8 MiB 등, `rewind_bpf_map_memlock_bytes`)가 포함되지 않는다. 전체 관측 비용은 둘을 합쳐서 봐야 한다.

## 검증 환경
- WSL2(커널 6.6, Hyper-V 경량 VM)에서 검증했다. 가상 디스크라서 block latency 절대값은 물리 장비와 다르다. 다른 WSL 배포판과 커널을 공유하므로 배경 부하가 결과에 섞여 있다(design.md §4).
- 단일 노드 k3s(VirtualBox Ubuntu 24.04, 커널 7.0)에 Helm으로 배포해 장애 4종을 주입했다(docs/sre-validation.md). 이 VM에서 상시 수집 시 HTTP 처리량이 약 −58%였다.
- 다중 노드 클러스터, 물리 서버, 다른 커널 버전(5.x)에서는 아직 검증하지 않았다.
- **상태 키프레임 iterator는 커널 6.2 이상에서만 로드된다.** `snapiter.bpf.c`가 `task->__state`(5.14+)와 6.2+ 레이아웃의 `mm->rss_stat[i].count`를 읽기 때문이다(`iter/tcp`만 보면 5.9+). 그보다 낮은 커널에서는 iterator 로드가 실패하고 procfs(프로세스) + sock_diag(소켓)로 돈다. 이 경로에는 호스트 PID, R/D 스레드 수, fd 사용량, 커널 소켓 주소가 없어서 `process.max_fd_pct`·`process.d_state_threads`는 0으로 나와 판정에 쓸 수 없고, 소켓 재구성은 4-tuple 결합만 쓴다.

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
- **카운터형 지표의 비교 단위**: incident 화면(`Compare`)의 `memory.oom_kill`, `cgroup.oom_kill`, `cgroup.memory_max_events`, `netstat.listen_overflows`, `netstat.softnet_dropped`, `netstat.udp_rcvbuf_errors`는 장애 구간 전체(마지막 기준 키프레임 → 트리거 키프레임)의 합이다. 기준선은 키프레임 쌍당 중앙값을 그 구간 길이(쌍 간격 중앙값 기준)로 늘린 값이다. 평상시 쌍당 2건이 있는 노드에서 10쌍 구간이면 기준선은 20건이다. 상태 규칙(`Detector`, 예: `state_listen_overflow`)은 이와 달리 키프레임 한 쌍의 값("drops/keyframe")을 기준선 없이 본다. `cgroup.memory_high_events`는 키프레임 쌍 길이로 나눈 초당 값이다.
- **listen 큐 가득 참**: 커널은 `ack_backlog > max_ack_backlog`일 때 버린다. 그래서 `socket.listen_queue_full`은 recv-q가 backlog를 **넘은** 리스너만 센다(같으면 아직 하나 더 받는다). `/proc/net/tcp`는 리스너의 backlog를 주지 않아(tx_queue 0) 판정하지 못하고, sock_diag 경로의 `listen(fd, 0)` 리스너도 판정하지 못한다.
- **시나리오 범위**: fd 고갈, conntrack 고갈, 하드웨어 I/O 오류, NUMA 불균형은 아직 시나리오로 검증하지 않았다. interrupts·limits를 트리거 시점에만 수집하는 결정은 이 범위 안에서 내린 것이다.
- **원인 분석과 상태 지표**: 조사 엔진은 상태 키프레임 지표를 증거로 쓴다(`internal/analysis/state.go`: cgroup 스로틀링, OOM, 메모리 압박, 소켓 누수 등). cgroup 간 교차검증은 같은 cgroup 또는 그 하위만 인정한다. 루트·slice 같은 조상의 PSI는 모든 자식을 포함하므로 증거가 되지 않는다(2026-12 리뷰 H1에서 수정).
- **K8s 기본 권한에서 파드 소켓**: Helm 기본값에는 SYS_ADMIN이 없어 파드 netns에 setns할 수 없다. 파드 소켓은 `/proc/<pid>/net/tcp`로 읽고, 커널 소켓 ID·LISTEN backlog·소켓별 누적 재전송이 없다. 이런 행(sock_diag 대체 경로 전체도 같음)은 netns + 4-tuple + 소켓 inode로 식별한다(SO_REUSEPORT 리스너는 inode로 구분). tcp_state 이벤트는 netns를 담지 않으므로, 커널 주소를 모르는 이벤트가 이런 행과 4-tuple이 같으면 그 행의 상태를 바꾸거나 지운다(`event_by_tuple`). 같은 4-tuple이 여러 netns에 있고 이전 상태로도 가릴 수 없으면 그 이벤트는 적용하지 않는다(`events_ambiguous`). 키프레임 뒤에 새로 생긴 파드 소켓은 netns를 알 수 없어 에이전트 netns 행(NetNS 0)으로 더해진다. 어떤 이벤트도 닿지 않은 행은 `keyframe_untracked`로 남는다. `socket.listen_queue_full`과 `socket.retransmitting_sockets`는 파드에 대해 하한값이다(지표 detail에 표시).
- **setns 실패의 범위**: setns(2) 자체가 EPERM을 돌려줄 때(SYS_ADMIN 없음)만 이후 모든 netns를 `/proc/<pid>/net/tcp`로 읽는다. 한 프로세스의 `/proc/<pid>/ns/net`을 열지 못한 경우(ptrace 권한 없음 EACCES, 프로세스 종료)는 그 netns 하나만 procfs로 읽는다. netns별 `ListenOverflows`·`RetransSegs` 카운터는 동작한다. `podNetnsIterator: true`가 이를 해소하지만 SYS_ADMIN·SYS_PTRACE와 AppArmor unconfined가 필요하다.
