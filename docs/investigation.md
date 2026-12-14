# 조사 엔진: 원인 후보를 어떻게 특정하는가

> **2026-12 갱신:** 이 문서의 점수는 수정 전 채점 기준으로 계산했다. 지금은 (1) 상위 후보가 weak(점수 2)이면 판정이 `unknown`이고, (2) 같은 게이지의 상승 추세·집중도는 독립 관측으로 +2가 아니라 후보당 최대 +1만 더한다. 따라서 CLOSE_WAIT·TIME_WAIT·fd·파일시스템 게이지 하나만으로는 더 이상 `supported`가 되지 않는다. 결과 재계산 전.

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

## 결과: 첫 실행 (사전 등록 규칙 그대로)

원본: `results/m2_state_triggers/`, `results/n_operational/`, `results/n2_catalog/`

| 실험 | 내용 | 자동 탐지 | 원인 1위 | 대조군 |
|---|---|---|---|---|
| M2 | M의 10종, 상태 규칙 트리거 추가 후 | **20/20** (M: 10/20) | 18/20 | 무장애 0/2 트리거, unknown |
| N | 운영형 6종 | 8/12 | 10/12 | — |
| N2 | 카탈로그 9종 | **16/16** | **16/16** (supported 8) | 무장애·DNS 모두 0/2 트리거, unknown |

- 기준선 구간 오탐: 0 (M2 22회, N 12회, N2 20회)
- N·N2 첫 실행 중 8종은 **무효**: 하네스 `incg`가 백그라운드 subshell로 heredoc 스크립트를 넘기는 구조. job control이 꺼진 bash는 백그라운드 명령의 stdin을 /dev/null로 대체 → 파이썬 장애 스크립트가 빈 입력으로 즉시 종료, 장애 미주입. 무효 행은 `results.invalid-harness.jsonl`에 사유와 함께 보관, 하네스 수정 후 재실행 결과로 대체
- 위 N2 수치는 재실행 포함

첫 실행에서 드러난 문제와 변경 (모두 **데이터를 본 뒤의 변경**)

| 문제 | 데이터 | 변경 |
|---|---|---|
| listen 넘침에서 upstream_unreachable 1위 (M2 2/2) | 버려진 SYN의 클라이언트가 SYN_SENT 85개로 쌓임, 대상은 넘친 로컬 listener 포트 | SYN_SENT 대상이 넘친 로컬 listener이면 upstream_unreachable 1차 근거 −2 (재전송과 같은 규칙) |
| fsync 폭주에서 io_stall 1위 (N 2/2) | 디스크 사용률 94.7%인데 "디스크가 바쁘면 반대 증거"가 설명 문구로만 붙고 점수 미반영. 사전 등록 규칙의 구현 누락 | 디스크가 바쁘면 io_stall −2 |
| fsync 폭주 미탐지, disk_saturation weak | PSI io 15.9%, 큐 1.95: 동기 쓰기는 큐가 짧음. diskstats 사용률 94.7% | diskstats 사용률을 disk_saturation의 독립 근거로 추가 (+2, PSI 상승·큐 정상일 때). 상태 규칙 `state_disk_busy` (≥90%, 연속 3) |
| noisy neighbor의 범인 cgroup 미표시 (2/2) | 기본 cgroup 백엔드(BPF iterator)는 CPU 사용량을 읽지 않음 → cgroup별 CPU 귀속이 기본 설정에서 한 번도 동작한 적 없음 | 키프레임의 프로세스별 cpu_ns 차이를 cgroup_id로 합산. 추가 수집 없음 |
| thread_leak weak (2/2) | pids.max를 채운 건 스레드. 두 번째 근거가 프로세스 수뿐 | 스레드 수 지표 `process.thread_count` 추가, 프로세스 수와 같은 자격의 두 번째 근거 |
| memory_leak 미탐지 (2/2) | RSS를 보는 상태 규칙 없음 | `state_rss_growth` (2분 내 256 MB, 증가 추세, 연속 3) |

## 결과: 최종 엔진 검증 (전체 26종 × 2회)

원본: `results/v_full/` (진행 경위 `NOTES.txt`)

- 장애 24종 × 2회 = 48회, 대조군 2종 × 2회
- 자동 탐지 **46/48**, 원인 1위 **47/48** (supported 39), 원인 대상(프로세스·cgroup·마운트·목적지) 특정 **24/24**
- 탐지 지연: 중앙값 4.92 s, 최대 9.88 s
- 메모리 누수 수정 반영 시 (`v_memory_leak_fix` 포함): 자동 탐지 48/48, 최대 지연 11.9 s
- 집계 기준: 자동 탐지 여부는 번들에 기록된 트리거 종류로 판정. 드라이버의 12초 대기 안에 번들 저장이 끝나지 않은 경우(+11.9 s 발동)를 "manual"로 잘못 분류하던 문제 수정. 기존 실험 수치 변화 없음
- 오탐: 기준선 구간 0/52, 대조군 자동 트리거 0/4, 대조군에서 supported 원인 0
- 진행 중 사건: WSL VM 재시작으로 2회차 일부 중단 → 이어서 실행. 재시작 직후 cgroup 컨트롤러 일괄 활성화가 EINVAL로 거부된 3건은 무효 처리 후 재실행 (하네스가 컨트롤러를 하나씩 켜고 확인하도록 수정)

| 남은 미흡 | 횟수 | 원인 | 처리 |
|---|---|---|---|
| memory_leak 미탐지 | 2/2 | 누수 프로세스가 장애와 함께 시작. 검출기는 창의 가장 오래된 시점과만 비교 → 그때 없던 프로세스의 증가를 0으로 계산 (사후 분석은 640 MB로 정상 계산) | 처음 관측 시점의 RSS를 기준으로 변경, 단위 테스트 추가. 별도 검증 `results/v_memory_leak_fix/`: 자동 탐지 2/2 (+11.9 s), 원인·프로세스 특정 2/2, 대조군 트리거 0/2 |
| disk_throttled에서 io_stall 1위 | 1/2 | io.max로 cgroup 안에서 지연 → 장치는 한가하고 D state 스레드 증가. 장치 관점에서는 멈춤과 구분 불가 | 미변경. io.max 값을 수집하지 않는 한 구분 근거 없음. 한계로 기록 |
| storage_error weak | 2/2 | Linux 6.5+ ext4는 오류 재마운트 시 SB_RDONLY 미설정 (실측: "Remounting filesystem read-only" 후 20초간 mountinfo `rw`) → 독립 근거가 커널 로그 하나 | 미변경 (정직한 weak). 로그의 장치명(dm-0)을 마운트와 연결해 대상 파일시스템 표시 |
| bursty_throttle weak | 1/2 | 20 ms burst: 같은 cgroup의 CPU 압박이 임계값(30%) 미만 | 미변경 |
| disk_saturation, dentry_bloat weak | 각 2/2 | 첫 실험부터 동일 (근거 하나) | 미변경 |

## 결과: K3 상태 규칙 평가 비용

원본: `results/k3_state_rule_cost/` (`experiments/k3_state_rule_cost.sh`)

| 조건 | 키프레임당 상태 규칙 평가 | 2초 주기 환산 |
|---|---|---|
| 프로세스 29개 | 평균 1.50 ms, 최대 2.97 ms | 0.00075 코어 |
| 프로세스 5,024개 | 평균 2.53 ms, 최대 5.27 ms | 0.00127 코어 |

- 참고: 같은 조건의 task iterator 1회 0.22 ms / 9.96 ms, fs 컴포넌트 0.29 ms

## 실험 P: 파드 네트워크 namespace 안의 장애

외부 리뷰 지적: 소켓 iterator와 `/proc/net/{snmp,netstat}`는 읽는 프로세스의 netns만 보여 줌. L–N의 소켓 시나리오는 모두 에이전트와 같은 host netns에서 실행되어 이 문제가 드러나지 않았음.

코드 확인 결과와 추가로 찾은 경로

- `iter/tcp`, `/proc/net/*`: 에이전트 netns만 (리뷰 지적 그대로)
- 샘플러의 재전송 비율(`internal/sysinfo`의 `/proc/net/snmp`): 같은 문제. 리뷰에 없던 경로. 파드 TCP 손실이 weak가 된 원인
- 재전송 tracepoint, `inet_sock_set_state`: 전역이라 영향 없음

변경

- task iterator가 프로세스별 netns inode 기록 → netns마다 대표 프로세스 1개
- 소켓: setns 후 그 netns에서 tcp iterator 열기. 실패하면 `/proc/<pid>/net/tcp{,6}`
- 카운터: `/proc/<pid>/net/{snmp,netstat}`를 netns별로 읽고, netns별 차이를 합산 (파드가 사라져도 음수 없음)
- 소켓 ID에 netns 포함 (두 파드의 `127.0.0.1:8080` 충돌 방지), 지표 라벨에 `in netns of <프로세스>` (Kubernetes의 `pause`는 이름에서 제외)
- 비교용 `--keyframe-host-netns-only` (수정 전 동작)

권한 실측 (`setpriv`, 파드 대신 root 프로세스가 든 netns)

| 에이전트 권한 | `/proc/<pid>/ns/net` stat | setns | `/proc/<pid>/net/tcp`, `snmp` |
|---|---|---|---|
| 차트 그대로 (BPF, PERFMON, SYS_RESOURCE) | EACCES | 실패 | 읽힘 |
| + SYS_PTRACE | 가능 | EPERM | 읽힘 |
| + SYS_PTRACE + SYS_ADMIN | 가능 | 성공 | 읽힘 |

- 결정: 차트에 권한 추가 없음. procfs 경로로 동작. ns stat이 막히면 pid 재사용 확인은 comm 비교
- 대가: procfs의 listen 소켓 tx_queue는 0 → 파드의 `socket.listen_queue_full` 불가. `ListenOverflows` 카운터는 동작
- WSL2 실측: BPF tgid(71047)와 에이전트 `/proc`의 pid(3236)가 다름 (배포판이 중첩 pid namespace) → host pid와 innermost pid를 모두 시도

시나리오 (`experiments/lib/scenarios.sh`, `PODS`): 파드형 샌드박스 = 자체 netns + veth + 자체 cgroup + 가장 낮은 pid의 `pause` + 워크로드

- `pod_close_wait_leak`, `pod_listen_overflow`: L의 같은 장애를 파드 안에서
- `pod_tcp_loss`: 파드 → host 서비스, 파드 인터페이스에서 손실 15% (재전송은 파드 netns에만 집계)
- `pod_port_exhaustion`: keep-alive 없는 파드 클라이언트 → 같은 노드의 다른 파드 (직접 veth)
- `pod_no_fault`: 대조군

결과 (각 2회, 원본 `results/p_pod_netns*`)

| 모드 | 자동 탐지 | 원인 1위 | 원인 대상 특정 | 기준선 오탐 | 대조군 |
|---|---|---|---|---|---|
| 수정 전 (`--keyframe-host-netns-only`) | 4/8 | 2/8 (supported 0) | 2/8 | 0/10 | 트리거 0/2 |
| 수정 후, root (setns) | **8/8** | 4/8 (supported 4) | 6/8 | 0/10 | 트리거 0/2 |
| 수정 후, 차트 권한 (procfs) | **8/8** | 4/8 (supported 4) | 4/8 | 0/10 | 트리거 0/2 |

| 시나리오 | 수정 전 | 수정 후 (root / 차트 권한) |
|---|---|---|
| CLOSE_WAIT 누수 | 미탐지 2/2 | socket_leak supported 1위, "local port 8080 in netns of podapp" 2/2 |
| listen 넘침 | tcp_loss weak 1위, 정답 후보 not_supported | 탐지 2/2, 정답 2위(root)·3위(차트 권한) |
| TCP 손실 | 1위 weak (재전송 비율 0%) | 1위 supported 2/2 |
| 포트 고갈 | 미탐지 2/2 | 탐지 2/2, 1위 socket_leak (오답) |

남은 오답 (미수정, 그대로 기록)

- listen 넘침: "넘친 listener 대상 재전송은 손실이 아님" 규칙을 포트+netns 비교로 바꾼 뒤, netns 정보가 없는 재전송 이벤트 대상(`127.0.0.1:8080`)과 매칭 실패. 이벤트 쪽에 netns가 없으면 포트만 비교하는 것이 다음 수정 후보 (재검증 필요)
- 포트 고갈: 서버 쪽 netns도 이제 보임 → 하네스 서버(연결당 스레드)의 CLOSE_WAIT 누적과 listen 넘침이 먼저 잡힘. 스모크 확인: 같은 장애에서 클라이언트 TIME_WAIT 27,122개(포트 범위 28,232) 실측. N2의 포트 고갈 정답은 서버가 다른 netns에 있어 안 보였던 덕분일 가능성

진행 중 데이터를 본 뒤의 변경 (본 실행 전 스모크에서)

- 라벨 접미사 때문에 listener 포트 파싱이 깨짐 → 포트와 netns를 따로 파싱
- host netns 판정: 전역 PID 1의 netns 기준이 WSL에서 어긋남 → 에이전트 자신의 netns 소켓은 netns 0
- 포트 고갈 하네스: 서버를 에이전트 netns에 둔 두 구성(스레드, asyncio)이 accept를 못 따라감(서버 CLOSE_WAIT 4,083 = accept 큐 가득) → 서버를 별도 netns로
- 차트 권한에서 netns 전부 skip → comm 확인 경로 추가

<!-- results appended below -->
