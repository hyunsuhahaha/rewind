# 조사 엔진: 원인 후보를 어떻게 특정하는가

REWIND의 목적은 장애 순간에 오버헤드를 거의 늘리지 않으면서, 운영자가 "무엇이 원인인지"를 증거로 특정하게 하는 것이다. 조사 엔진(`internal/analysis`, `rewind-rules/v2`)은 번들 하나를 읽는다. 그리고 원인 후보마다 지지 증거와 반대 증거를 붙여 순위를 매긴다. 근거가 모자라면 결론은 `unknown`이다.

## 입력

| 출처 | 내용 | 비용 |
|---|---|---|
| 1초 신호 (`metrics.json`) | PSI, run-queue 지연 p99, block 지연 p99, 디스크 큐, 재전송 | 평상시 상주 비용에 포함 |
| 원본 이벤트 (`pre/post-events`) | 지연된 태스크, I/O 발행자, 재전송 연결 | 〃 |
| 상태 지표 (`state-summary.json` → `changes`) | 키프레임 컴포넌트 값을 트리거 직전 기준선과 비교한 결과. **상위 기여자**(cgroup 경로, 포트, 장치, 프로세스)와 **추세**(rising/flat/falling)를 포함 | 키프레임마다 약 3.3 ms (state-snapshot.md 결정 7) |

v1은 앞의 두 가지만 써서 CPU·디스크·TCP 세 후보만 판정했다. 노드 전체 신호에 드러나지 않는 장애는 판정할 수 없었다. 메모리, cgroup 한도, 소켓 누수, 프로세스 한도가 그런 경우다. v2는 상태 지표로 후보를 넓혔다.

## 판정 규칙 (실험 전에 고정)

모든 후보에 같은 원칙을 적용한다.

| 점수 | 조건 |
|---|---|
| +2 | 그 장애 유형을 직접 세는 카운터가 기준선을 벗어남 (1차 근거) |
| +2 | **독립적인** 두 번째 관측이 같은 결론을 가리킴: 다른 커널 회계 출처, 같은 대상(같은 cgroup)을 본 다른 카운터, 또는 시간에 따른 누적(추세) |
| +1 | 해석을 구체화하는 맥락 |

`supported` ≥ 4, `weak` ≥ 2, 그 밖은 `not_supported`다. 그래서 supported는 언제나 **서로 독립인 관측 두 개가 일치**했다는 뜻이다. 카운터 하나만 움직이면 많아야 weak다. 1위 후보가 not_supported이면 전체 결론은 unknown이다.

| 후보 | 1차 근거 | 독립적 두 번째 근거 | 맥락 (+1) |
|---|---|---|---|
| cpu_contention | run-queue/CPU PSI 상승 | run-queue 지연 p99 상승 (eBPF 히스토그램) | CPU 사용률 ≥ 85%. 상태 지표로 CPU 상위 cgroup을 대상으로 표시 |
| disk_saturation | I/O PSI 상승 | 디스크 큐·사용률, block 지연 p99 | 요청 수 증가, I/O 발행자 |
| tcp_loss | 재전송 이벤트율 | `/proc/net/snmp` 재전송 비율 | 원격 끝점 집중도 |
| cgroup_cpu_throttling | `cpu.stat` 스로틀 비율 | **같은 cgroup**의 `cpu.pressure` | 노드 CPU에 여유가 있음 (quota 문제이지 경합이 아님) |
| memory_oom | `oom_kill` 카운터 (cgroup 또는 vmstat) | 커널 로그의 "out of memory" 레코드와 희생 프로세스 | `memory.max` 이벤트 (cgroup 한도) |
| memory_pressure | cgroup 메모리 PSI (또는 노드 메모리 PSI) | reclaim 활동: `memory.high` 이벤트(같은 cgroup), direct scan, alloc stall, refault | — |
| pid_exhaustion | `pids.current / pids.max` | 프로세스 테이블의 프로세스 수 증가 (iterator) | — |
| socket_leak | CLOSE_WAIT 수 | CLOSE_WAIT가 측정 구간 내내 **증가** (누적 = 누수) | 한 로컬 포트가 80% 이상 |
| listen_overflow | ListenOverflows ≥ 10 (1–9는 +1) | 소켓 테이블에서 accept 큐가 가득 찬 listener | — |
| kernel_memory_growth | meminfo Slab 증가 | slabinfo에서 가장 많이 늘어난 캐시 | — |
| fd_exhaustion | 프로세스 fd 사용률 (`files->next_fd / RLIMIT_NOFILE`) | fd 사용률이 계속 **증가** | 한도 도달 (100%) |
| disk_full | 파일시스템 사용률 또는 inode 사용률 | 측정 구간 중 **차오름** | ≥ 99.5% |
| upstream_unreachable | SYN_SENT 소켓 수 | netstat TCP 타임아웃 증가 | 한 원격지가 80% 이상 |
| memory_leak | 한 프로세스의 RSS 증가 | 노드 메모리 사용률 **증가** (meminfo) | — |

### 판단 근거

- **두 관측의 일치를 요구하는 이유.** 카운터 하나는 잡음이나 다른 원인의 2차 효과로도 움직인다. 실험 L의 무장애 대조군에서 `listen_overflows`가 1건 떴다. CPU 포화 때는 cgroup CPU 압박이 같이 떴다. 독립 관측 두 개가 일치할 때만 supported로 두면, 이런 2차 효과가 1위 후보를 차지하기 어렵다.
- **"같은 대상"을 확인하는 이유.** 스로틀링 판정에서 압박이 다른 cgroup에서 나왔다면 근거가 되지 않는다. 그래서 상위 기여자 경로가 같거나 포함 관계일 때만 두 번째 근거로 센다. 단위 테스트 `TestThrottlingTiesPressureToTheSameCgroup`로 고정했다.
- **추세를 독립 근거로 쓰는 이유.** 누수는 "많다"가 아니라 "계속 는다"로 정의된다. 키프레임마다 값이 증가했는지는 순간값과 다른 정보다. 순간 급증(burst)과 누적(leak)을 가른다.
- **fd 사용률 정의.** `files->next_fd`는 비어 있을 수 있는 가장 낮은 fd 번호이고, fd 할당이 거기서 시작한다. 그래서 `next_fd ≥ RLIMIT_NOFILE`은 EMFILE 조건 그 자체다. 열린 fd 비트맵을 세지 않으므로 iterator 비용이 거의 늘지 않는다.

### 판정하지 않는 것

- **DNS 실패**: UDP 소켓 상태를 수집하지 않으므로 볼 수 없다.
- **conntrack 테이블 고갈**: `nf_conntrack_max`가 호스트 전체 설정이다. 시험하려면 같은 호스트의 다른 서비스에 영향을 주게 되어 재현하지 않았다. 커널 로그 패턴(`nf_conntrack: table full`)과 `limits` 컴포넌트는 수집한다.
- **느린 메모리 누수**: 시간 단위로 조금씩 늘어나는 누수는 2분 창 밖이다. 메트릭 시스템이 더 적합하다. 엔진은 창 안의 증가만 말한다.
- **인과**: 엔진은 상관된 증거로 순위를 매긴다. "확인된 근본 원인"이라고 말하지 않는다.

## 실험 M 결과 (엔진 고정 상태, 기본 설정)

- 장애 10종 × 2회 + 무장애 대조군 2회, 원본: `results/m_detect_identify/`
- 자동 탐지 10/20, 원인 1위 17/20 (supported 14)
- 탐지 지연 (자동): 중앙값 4.84 s, 최대 7.34 s
- 기준선 구간 오탐 0 (22회), 대조군 자동 트리거 0/2, 결론 unknown 2/2

| 문제 | 근거 | 조치 |
|---|---|---|
| 탐지 공백: OOM, 메모리 압박, CLOSE_WAIT 누수, fork 폭주, dentry 폭증 | 10/10회 수동 트리거로만 번들 생성. 1초 신호(PSI, run-queue, block, 재전송)가 움직이지 않는 장애 | 상태 규칙 트리거 추가 (아래) |
| listen_overflow가 2위 (2/2회) | 1위 tcp_loss의 재전송 1,935건 100%가 넘친 listener 포트(36039)로 향함. 버려진 SYN의 클라이언트 재시도 | 재전송 대상이 넘친 listener 포트와 같으면 tcp_loss 1차 근거 −2 |
| dentry_bloat 1회 not_supported | 2회차 slab 증가 0. 1회차가 만든 negative dentry가 캐시에 남아 같은 이름 stat()이 새 dentry를 만들지 않음 | 하네스 수정: 실행마다 고유 이름 |
| 기록 누락 2건 | 후보의 `entities`가 `null`로 직렬화되어 기록 스크립트 중단 | 빈 배열로 직렬화. 누락 2건은 저장된 analysis JSON에서 복원, 행에 `note` 표시 |

모두 **데이터를 본 뒤의 변경**. 효과는 같은 시나리오 재실행(M2)으로 따로 보고.

## 상태 규칙 트리거 (M 이후 추가)

- 위치: `snapshot.Detector`, 주기 키프레임마다 평가 (`trigger.DefaultPolicy`의 `state_*` 규칙, 런타임 컨트롤로 on/off·임계값 변경 가능)
- 비용: 새 키프레임의 지표만 1회 계산, 기준선은 캐시된 값의 중앙값. 기존 키프레임 수집 외 추가 수집 없음
- 판정: 값 ≥ max(규칙 하한, 기준선 중앙값 × factor + add), 연속 N개 키프레임. 기준선 = 15초 이전 키프레임, 최소 5개 (기동 직후 약 25초는 판정 불가)
- 카운터형(oom_kill, listen_overflows, 커널 로그)은 기준선 없이 하한만 비교 (정상값 0)
- 재무장: 값이 임계값의 70% 아래로 내려간 뒤

| 규칙 | 지표 | 하한 | 연속 | 비고 |
|---|---|---|---|---|
| state_oom_kill | memory.oom_kill | 1 | 1 | |
| state_kernel_error | kmsg.kernel_warnings | 1 | 1 | 알려진 장애 패턴만 (우선순위만으로는 판정 안 함) |
| state_memory_pressure | cgroup.max_memory_pressure_pct | 10% | 2 | |
| state_pids_limit | cgroup.max_pids_pct | 90% | 2 | |
| state_fd_limit | process.max_fd_pct | 90% | 2 | |
| state_close_wait | socket.close_wait | 20 | 3 | 증가 추세 필수 (상시 높은 수준은 기준선) |
| state_syn_sent | socket.syn_sent | 20 | 2 | |
| state_listen_overflow | netstat.listen_overflows | 10 | 1 | 대조군의 1건 drop은 제외 |
| state_slab_growth | memory.slab_growth_mb | 128 MB | 2 | |
| state_fs_full / state_fs_inodes | fs 사용률 / inode 사용률 | 95% | 2 | |

## N2 사전 등록: 장애 카탈로그 시나리오

- 시나리오 출처: `docs/failure-catalog.md` (공개 포스트모템 기반 38개 유형 중 안전하게 재현 가능한 것)
- 아래 규칙은 N2 첫 실행 전에 고정. 첫 실행 결과는 튜닝 없이 보고

새 지표

| 지표 | 정의 | 하한·factor·add | 근거 |
|---|---|---|---|
| socket.time_wait | TIME_WAIT 소켓 수, 원격 ip:port별 귀속 | 10,000 · 2 · 2,000 | 기본 로컬 포트 범위 28,232의 약 1/3 |
| fs.read_only_count | 읽기 전용 superblock 수 (mountinfo super options) | 1 · 1 · 1 | 기준선 대비 1개 증가 = 비상 재마운트 |

새 후보

| 후보 | 1차 근거 (+2) | 독립적 두 번째 근거 (+2) | 맥락 (+1) |
|---|---|---|---|
| port_exhaustion | TIME_WAIT 수 | TIME_WAIT **증가** 추세 | 한 목적지가 기본 포트 범위의 절반(14,116) 이상 |
| storage_error | 커널 로그의 스토리지 오류 (I/O error, EXT4-fs error, read-only 재마운트) | 읽기 전용이 된 파일시스템 (mountinfo) | 둘 다 성립 |
| io_stall | D state 스레드 수 | D state **증가** 추세, 또는 `/proc/stat` procs_blocked | 동시에 바빠진 디스크 없음 (느림이 아니라 멈춤). 디스크가 바쁘면 반대 증거 |

새 트리거 규칙

| 규칙 | 지표 | 하한 | 연속 |
|---|---|---|---|
| state_time_wait | socket.time_wait (증가 추세 필수) | 10,000 | 2 |
| state_fs_read_only | fs.read_only_count | 1 | 1 |
| state_cpu_throttling | cgroup.max_throttled_pct | 50% | 3 |
| state_blocked_threads | process.d_state_threads (증가 추세 필수) | 8 | 3 |

시나리오와 기대 원인

| 시나리오 | 카탈로그 | 재현 | 기대 원인 | 원인 대상 |
|---|---|---|---|---|
| inode_exhaustion | #14 | inode 4,096개 loop ext4, 초당 800개 빈 파일 | disk_full | 마운트 경로 |
| bursty_throttle | #1 | cpu.max 1 CPU, 8개 프로세스가 200 ms마다 20 ms 동시 burst (평균 0.8 CPU) | cgroup_cpu_throttling | — |
| thread_leak | #30 | pids.max 512, 끝나지 않는 스레드 초당 100개 | pid_exhaustion | threadleak |
| zombie_leak | #31 | pids.max 512, wait() 없는 fork 초당 100개 | pid_exhaustion | zombier |
| stuck_io | #34 | dm-linear 장치 suspend (fs freeze 없이), 0.3초마다 새 writer 진입 | io_stall | stuckw |
| fs_io_error | #18 | dm 테이블을 error target으로 교체, errors=remount-ro | storage_error | 마운트 경로 |
| disk_throttled | #16 | io.max 쓰기 2,000 → 20 IOPS (burst credit 소진) | disk_saturation | — |
| dns_timeout | #21 | resolver 응답 100% 손실, 질의 스레드 40개 | **없음** (공백 대조군) | — |
| port_exhaustion | #22 | 요청마다 새 연결, 클라이언트가 먼저 close, 프로세스 8개 | port_exhaustion | 10.204.0.2:8080 |

- dns_timeout: UDP 소켓 상태와 payload를 수집하지 않으므로 판정 불가가 정답. 잘못된 원인이 supported가 되는지 확인하는 대조군
- disk_throttled: 장치 자체는 한가하고 cgroup에서 대기. 기존 후보 중 가장 가까운 disk_saturation을 기대값으로 고정

<!-- results appended below -->
