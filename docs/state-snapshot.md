# 상태 스냅샷: 키프레임 + 이벤트 델타

기존 REWIND 번들은 **이벤트 스트림의 스냅샷**이었다. 장애 전후에 무슨 일이 일어났는지는 보여 주지만, 그때 시스템이 어떤 상태였는지(프로세스 테이블, 소켓 테이블)는 남기지 않았다. 이 문서는 상태를 함께 남기기 위해 내린 결정과, 각 결정의 근거가 된 벤치마크를 정리한다.

## 핵심 문제: 장애 순간의 상세 수집 자체가 병목이다

장애 트리거는 보통 CPU나 디스크가 포화된 순간에 발동한다. 그 순간 `/proc`을 훑어 상태를 모으면 세 가지 문제가 생긴다.

1. 프로세스마다 open/read/close가 필요하다. 수천 개면 시스템 콜 수만 번이다.
2. CPU 포화 상태에서는 수집기도 runqueue에서 기다린다. 수집이 늦어지고, 길게 늘어진 만큼 시점 일관성이 깨진다.
3. 수집기가 쓰는 CPU가 장애를 키운다.

기존 에이전트도 같은 문제를 갖고 있었다. 샘플러가 per-process CPU를 구하려고 **평상시 2초마다, 캡처 중에는 1초마다** `/proc` 전체를 읽었다. 장애 시점에 오히려 비용이 두 배가 되는 구조였다.

그래서 원칙을 이렇게 정했다.

- **장애 순간에 새로 많이 읽지 않는다.** 평소에 싼 방법으로 상태 키프레임을 쌓아 두고, 키프레임 사이는 이미 기록 중인 커널 이벤트로 메운다.
- **수집은 원자적일 수 없다.** 섹션별 읽기 시작/끝 시각을 남겨, 비일관성의 크기를 숫자로 드러낸다.

## 구조

```
시간 ─────────────────────────────────────────────────────────▶
 키프레임 #1          키프레임 #2          키프레임 #3   T0  트리거 키프레임
 (전체 테이블)        (변경분만)           (변경분만)     │   (트리거 직후)
      │◀── tcp_state 이벤트 (이미 기록 중) ──────────────▶│
      임의 시점 t의 소켓 테이블 = t 이전 마지막 키프레임 + 그 뒤 이벤트
```

| 구성 요소 | 내용 |
|---|---|
| 키프레임 | 프로세스 테이블(PID, 상태, 스레드 수, R/D 스레드 수, CPU 누적, RSS, cgroup, 컨텍스트 스위치)과 TCP 소켓 테이블(4-tuple, 상태, send/recv 큐, RTT, 재전송, cwnd) |
| 수집기 | BPF iterator (`iter/task`, `iter/tcp`) — 실험 H |
| 델타 | 기존 `inet_sock_set_state` 이벤트. 소켓 주소(sk)로 키프레임 행과 연결한다 |
| 트리거 키프레임 | 트리거 직후 한 번 더 읽는다. 재구성 자체 검증의 기준값이 된다 |
| 번들 | `state-keyframes.jsonl.gz`(첫 프레임 전체, 이후 행 단위 델타), `state-summary.json` |
| 되감기 API | `GET /api/incidents/{id}/state?at=<mono ns>` — 대시보드 "System state · rewind" |

수집하지 않는 것: 소켓 버퍼 내용, payload, 인증 정보. `ps`와 `ss -ti`가 이미 보여 주는 메타데이터만 읽는다.

---

## 결정 1. 수집 방법: BPF iterator (실험 H)

`experiments/h_snapshot_cost.sh`, 원본 `results/h_snapshot_cost/runs.jsonl`, 요약 `summary.txt`.

### 비교한 방법

| 대상 | 방법 | 동작 |
|---|---|---|
| 프로세스 | procfs | `/proc` readdir + 프로세스마다 `/proc/<pid>/stat` open/read/close, 텍스트 파싱 |
| 프로세스 | **BPF iter/task** | iterator fd 하나를 read. 커널 안에서 모든 태스크를 돌며 88+8바이트 바이너리 레코드를 `bpf_seq_write` |
| 소켓 | procfs | `/proc/net/tcp`, `/proc/net/tcp6` 텍스트 파싱 |
| 소켓 | netlink sock_diag | `ss`가 쓰는 방식. `INET_DIAG_INFO`로 tcp_info 포함 |
| 소켓 | **BPF iter/tcp** | iterator fd read. 80바이트 바이너리 레코드 |

**정확성 교차 검증** (`snapbench -check`): 세 방법이 같은 프로세스·소켓 집합을 보고, 상태·스레드 수·RSS·큐 값이 모두 일치한다. LISTEN 소켓의 send-q는 procfs가 0, sock_diag와 iterator는 최대 backlog로 표시한다. 정의 차이일 뿐 오류가 아니다.

### 조건

- 규모: 프로세스 +0/1000/2500/5000개(`sleep`), TCP 연결 +0/1000/5000/10000개(루프백, 연결당 소켓 2개).
- 부하: idle, 그리고 CPU 포화(`stress-ng --cpu 24` = vCPU의 2배). 트리거가 발동하는 조건이다.
- 조건마다 30회 연속 측정, 방법 순서를 바꿔 가며 3회 반복. 표의 값은 반복 3회의 중앙값 [최소–최대]다.
- CPU는 수집 프로세스의 rusage(user+sys)다. iterator 프로그램이 커널에서 쓴 시간과 Go GC가 포함된다.

### 프로세스 테이블

| 프로세스 | 부하 | 방법 | 스냅샷당 CPU (µs) | 지연 p50 (µs) | 지연 p95 (µs) | 시스템 콜 |
|---|---|---|---|---|---|---|
| 31 | idle | procfs | 753 [752–777] | 715 | 896 | 97 |
| 31 | idle | iter | **230** [221–236] | 197 | 250 | 4 |
| 1,027 | idle | procfs | 16,697 [16,005–19,102] | 15,697 | 18,296 | 3,101 |
| 1,027 | idle | iter | **2,008** [1,728–4,894] | 1,706 | 3,470 | 7 |
| 2,527 | idle | procfs | 40,026 [38,880–40,672] | 37,659 | 40,926 | 7,624 |
| 2,527 | idle | iter | **4,878** [3,826–10,428] | 4,273 | 5,053 | 11 |
| 5,027 | idle | procfs | 78,834 [77,619–84,648] | 75,037 | 77,976 | 15,163 |
| 5,027 | idle | iter | **7,487** [7,481–16,834] | 6,494 | 7,993 | 18 |
| 5,052 | **CPU 포화** | procfs | 125,722 [117,698–131,080] | 225,948 | **300,820** | 15,238 |
| 5,052 | **CPU 포화** | iter | **15,021** [12,347–19,804] | 19,398 | **80,917** | 18 |

- 프로세스 5,000개에서 CPU **10.5배**(idle), **8.4배**(포화) 차이.
- 포화 상태의 지연 p95: procfs 301 ms, iterator 81 ms. procfs는 스냅샷 하나를 읽는 데 0.3초가 걸려, 그 사이 상태가 바뀐다.
- iterator 지연 p95의 범위가 넓다(포화 61–93 ms). read 도중 선점되기 때문이다. 그래도 procfs의 p50보다 짧다.

### 소켓 테이블

| 소켓 | 부하 | procfs CPU (µs) | sock_diag CPU (µs) | **iter CPU (µs)** | procfs p95 | sock_diag p95 | **iter p95** |
|---|---|---|---|---|---|---|---|
| 11 | idle | 2,258 | 898 | **659** | 2,345 | 1,036 | **731** |
| 2,012 | idle | 8,195 | 3,877 | **2,561** | 8,507 | 4,420 | **2,765** |
| 11,015 | idle | 41,055 | 19,408 | **12,059** | 43,329 | 18,410 | **11,959** |
| 26,012 | idle | 90,130 | 44,223 | **25,394** | 83,695 | 39,609 | **25,812** |
| 25,012 | CPU 포화 | 169,569 | 70,467 | **31,809** | 375,147 | 159,203 | **83,878** |

- iterator가 sock_diag보다 1.2–2.2배, procfs보다 2.8–5.3배 싸다.
- 소켓이 거의 없어도 수백 µs가 든다. 세 방법 모두 established 해시 테이블의 빈 버킷까지 전부 훑기 때문이다.

### 결정

- **iterator를 쓴다.** 프로세스와 소켓 모두 모든 규모·부하에서 가장 싸고 빠르다.
- iterator를 쓸 수 없는 커널에서는 **procfs(프로세스) + sock_diag(소켓)** 으로 돌아간다. 소켓에서는 sock_diag가 procfs보다 2–2.5배 싸다.
  - iterator가 실제로 로드되는 커널은 **6.2 이상**(BTF 필수)이다. `iter/tcp` 자체는 5.9부터 있지만, `snapiter.bpf.c`가 `task->__state`(5.14에서 `state`에서 이름이 바뀜)와 `mm->rss_stat[i].count`(6.2에서 `rss_stat`이 `percpu_counter` 배열로 바뀐 뒤의 레이아웃)를 읽는다. 그보다 오래된 커널에서는 CO-RE 재배치가 실패해 `LoadIter`가 에러를 내고, 에이전트는 status의 keyframe note("BPF iterators unavailable: ...")를 남기고 procfs + sock_diag로 돈다. 6.2 미만 커널용 분기는 없고, 5.x에서는 검증하지 않았다.
- 샘플러의 per-process CPU도 키프레임에서 가져온다. 기존의 2초마다 `/proc` 순회를 없앤다(결정 2에서 측정).

> 주의: iterator가 보는 `task->pid`/`tgid`는 init PID 네임스페이스 값(`Process.HostPID`)이다. 레코드에는 **그 태스크 자신의** 최내곽 PID 네임스페이스 번호(`ns_tid`, `ns_tgid`, `snapiter.bpf.c`의 `ns_nr()`)도 담아 `Process.PID`로 둔다. 그래서 컨테이너 안 프로세스의 `PID`는 컨테이너 안에서 보이는 값(주 프로세스는 보통 1)이고 `HostPID`와 다르다. 에이전트가 hostPID로 돌아도 마찬가지다. 에이전트 자신의 네임스페이스에 있는 프로세스(호스트 프로세스, 또는 WSL2 배포판 안의 프로세스)만 `PID`가 에이전트의 `/proc`에 보이는 값과 같다. 노드 안에서 유일한 것은 `HostPID`뿐이므로 프로세스 식별(키프레임 델타의 행 id, RSS 증가·cgroup별 CPU 집계, 지표의 "pid N" 표기, state-summary의 `pid`)과 커널 이벤트와의 연결에는 `HostPID`를 쓴다. procfs 대체 경로에는 `HostPID`가 없어(0) 에이전트 `/proc`의 PID를 쓴다.
>
> 프로세스 시작 시각(`start_ns`)은 `task->start_time`, 즉 CLOCK_MONOTONIC이다(커널 이벤트의 `task_start_ns`와 같은 시계). procfs 대체 경로는 `/proc/<pid>/stat`의 starttime(CLOCK_BOOTTIME 기준 clock tick)에서 수집 시점의 CLOCK_BOOTTIME − CLOCK_MONOTONIC(누적 suspend 시간)을 빼서 같은 기준으로 맞춘다. 해상도는 1 tick(10 ms)이고, 프로세스 시작 뒤에 suspend가 있었으면 그 길이만큼 늦게 나온다. 그래서 procfs 경로의 `start_ns`를 이벤트의 `task_start_ns`와 정확히 같다고 비교하면 안 된다(10 ms 이내로 맞춰 봐야 한다).

## 결정 2. 키프레임 주기: 평상시 2초, 캡처 중 1초 (실험 I-A)

`experiments/i_keyframe_interval.sh`, 원본 `results/i_keyframe_interval/agent.jsonl`, 요약 `summary.txt`.

- 노드: 프로세스 2,534개, TCP 소켓 10,017개 (sleep 2,500개, 루프백 idle 연결 5,000개 추가).
- 조건별로 에이전트를 40초 돌린다(워밍업 10초 별도). 조건 순서를 바꿔 가며 3회 반복.
- 에이전트 CPU는 `/proc/<pid>/stat`의 utime+stime 차이다. iterator 프로그램이 커널에서 쓴 시간도 read를 호출한 에이전트 스레드에 잡힌다.
- `off`는 키프레임을 끈 기존 동작이다. 샘플러가 2초마다 `/proc` 전체를 읽는다.

| 조건 | 에이전트 CPU (코어), 중앙값 [최소–최대] | off 대비 | RSS | 키프레임 1회 wall / read skew |
|---|---|---|---|---|
| off (기존: 2초마다 `/proc` 순회) | 0.0287 [0.0287–0.0290] | — | 31 MB | — |
| 1초마다 | 0.0227 [0.0225–0.0232] | −21% | 154 MB | 14.2 ms / 14.2 ms |
| **2초마다** | **0.0147** [0.0147–0.0155] | **−49%** | 114 MB | 13.8 ms / 13.7 ms |
| 5초마다 | 0.0095 [0.0090–0.0097] | −67% | 96 MB | 13.2 ms / 13.2 ms |

해석:

- **상태 키프레임을 켜면 CPU가 오히려 줄어든다.** 키프레임 하나가 프로세스와 소켓 두 테이블을 모두 읽는데도, 기존 `/proc` 순회(프로세스만)보다 싸다. 샘플러의 per-process CPU를 키프레임에서 가져오면서 그 순회가 사라졌기 때문이다.
- 1초 주기는 2초보다 CPU가 54% 더 든다. 5초 주기는 2초보다 35% 싸지만, 프로세스 정보의 최대 지연이 5초가 된다. 프로세스에는 fork/exit 델타 이벤트가 없어서 이 지연이 그대로 남는다.
- **결정: 평상시 2초.** 캡처 중(장애 구간, 기본 120초)에는 1초로 해상도를 올린다. 그 구간에만 +0.008코어가 든다.
- 키프레임 1회의 read skew(두 테이블을 읽는 데 걸린 시간)는 이 노드 크기에서 약 14 ms다. 키프레임 안의 비일관성은 이 시간을 넘지 않는다.

RSS가 크게 늘어난 점은 결정 3에서 다룬다.

## 결정 3. 저장 형식: 번들은 행 단위 델타 + gzip (실험 I-B)

같은 노드에서 1초 간격으로 키프레임 30개를 모아 형식별 크기를 쟀다. `static`은 노드를 그대로 둔 조건이다. `churn`은 단명 연결 초당 200개, CPU 작업자 4개, 소켓 1.5만 개를 둔 조건이다.

| 조건 | 메모리(구조체, 전체) | 전체 JSON | 전체 gz | **델타 JSON** | **델타 gz** | 인코딩 CPU 전체 / 델타 (30개) |
|---|---|---|---|---|---|---|
| static | 1,498,549 B | 2,323,010 B | 212,275 B | 78,105 B | **7,193 B** | 556 ms / 75 ms |
| churn | 1,854,954 B | 2,819,630 B | 282,670 B | 113,411 B | **10,633 B** | 1,326 ms / 166 ms |

- 행 단위 델타는 첫 프레임만 전체로 쓰고, 이후에는 바뀐 행과 사라진 행의 ID만 쓴다. 키프레임당 gzip 크기가 **27–30배** 줄었다. 디코딩 후 원본과 정확히 일치한다(round-trip 검사 `True`).
- 120초 캡처(2초 주기, 키프레임 61개)로 환산하면 번들이 12.35 MB에서 **0.42 MB**로 줄어든다. churn 조건에서는 16.44 MB에서 0.62 MB가 된다.
- 인코딩 CPU도 델타가 7–8배 싸다. 직렬화할 행 자체가 적기 때문이다.
- 결정: 번들의 `state-keyframes.jsonl.gz`는 델타로 쓴다. `--keyframe-delta=false`로 끌 수 있다.

### 메모리: 32 MB 상한에서 44초밖에 못 담는다

실험 I-A에서 키프레임 하나는 메모리에 1.5 MB를 차지했다. 32 MB 상한에서는 22개만 남았다. 2초 주기로 **44초**, 1초 주기로 22초 분량이다. 장애 직전 2분을 되감으려면 부족하다. 메모리에 쌓아 두는 형식은 결정 4(실험 I2)에서 다룬다.

## 결정 4. 메모리 이력도 행 단위 델타로 (실험 I2)

`experiments/i2_keyframe_memory.sh`, 원본 `results/i2_keyframe_memory/agent.jsonl`, 요약 `summary.txt`.

- 노드는 I와 같다(프로세스 2,539개, 소켓 10,093개). 여기에 변화량을 더했다. 단명 연결 초당 200개와 CPU 작업자 4개라서, 델타가 비지 않는다.
- 조건마다 에이전트를 70초(워밍업 10초 포함) 돌리고, 3회 반복했다. 상한은 32 MB로 같다.
- before(`--keyframe-mem-delta=false`): 키프레임을 모두 전체로 보관한다.
- after: 가장 오래된 키프레임 하나만 전체로 두고, 나머지는 직전과의 행 단위 변경분으로 둔다. 가장 오래된 것을 내보낼 때 그 다음 것을 전체로 접는다.

| 주기 | 보관 방식 | 에이전트 CPU (코어) | RSS 최대 | 저장소 | **담긴 이력** | 축출 |
|---|---|---|---|---|---|---|
| 1초 | 전체 | 0.0492 [0.0480–0.0497] | 184 MB | 30.5 MB (상한) | **11초** | 58 |
| 1초 | **델타** | 0.0555 [0.0547–0.0563] | 146 MB | 5.3 MB | **69초 (실행 시간 전체)** | 0 |
| 2초 | 전체 | 0.0373 [0.0365–0.0382] | 169 MB | 31.1 MB (상한) | **22초** | 23 |
| 2초 | **델타** | 0.0383 [0.0382–0.0387] | 136 MB | 5.3 MB | **68초 (실행 시간 전체)** | 0 |

- 전체 보관은 32 MB 상한에 걸려 2초 주기로 **22초**밖에 못 담는다. 델타로는 실행 시간 70초를 모두 담고도 5.3 MB다. 키프레임 하나의 변경분은 약 0.16 MB로, 전체 1.5 MB의 1/10 수준이다. 120초 보존(키프레임 61개)이면 약 10 MB로 상한 안에 들어온다.
- 비용: 2초 주기에서 CPU가 +2.7%(0.0373 → 0.0383코어) 늘어난다. diff 계산 때문이다. 1초 주기에서는 +13%다.
- RSS는 20% 줄었다(169 → 136 MB). RSS가 저장소 크기만큼 줄지 않는 이유는, 키프레임을 읽을 때마다 생기는 수 MB짜리 임시 슬라이스가 Go GC의 heap 목표를 정하기 때문이다.
- **결정: 메모리 이력도 델타로 보관한다(`--keyframe-mem-delta`, 기본값 on).** 장애 직전 2분을 되감을 수 있다는 기능 요구가 2.7%의 CPU보다 중요하다.
- 정확성: `TestDeltaStoreMaterialisesExactly`가 40개 키프레임을 델타로 넣고, 상한 축출을 거친 뒤 복원한 결과가 원본과 행 단위로 같은지 확인한다.

## 결정 5. 노드 상태 컴포넌트: 무엇을, 언제 (실험 K, K2)

프로세스·소켓 테이블만으로는 "왜"를 설명할 수 없는 장애가 많다. cgroup CPU 스로틀링, OOM, 커널 메모리 누수(slab), 디스크 큐, 커널 로그 같은 것들이다. 수집 후보를 컴포넌트로 나누고, 각각의 비용(실험 K)과 원인 식별 기여도(실험 L)를 재서 수집 시점을 정했다.

| 컴포넌트 | 원본 | 주요 내용 |
|---|---|---|
| sched | `/proc/stat`, `/proc/schedstat` | CPU별 busy/iowait/steal, CPU별 run-queue 대기 시간, ctx switch, fork 수, procs_running/blocked |
| memory | `/proc/meminfo`, `/proc/vmstat` | MemAvailable, Dirty/Writeback, Slab, reclaim scan, alloc stall, major fault, refault, `oom_kill` |
| slab | `/proc/slabinfo` | 캐시별 크기 상위 15개(dentry, inode, kmalloc-* 등) |
| disk | `/proc/diskstats` | 디바이스별 util, 평균 큐 길이, await, in-flight |
| netstat | `/proc/net/{snmp,netstat,dev,softnet_stat}` | 재전송, RTO timeout, listen overflow/drop, 인터페이스 drop, softnet drop/squeeze |
| cgroup | cgroup v2 트리 | cgroup별 CPU 스로틀링, memory.events(max/oom/oom_kill), pids, cgroup별 PSI |
| kmsg | `/dev/kmsg` | 직전 키프레임 이후의 warning 이상 커널 로그(OOM killer, hung task, I/O error 등). 최신 200개, 넘친 것은 개수로 표시 |
| interrupts | `/proc/interrupts`, `/proc/softirqs` | IRQ 라인별 누적 |
| limits | `file-nr`, conntrack, loadavg, sysctl | 파일 핸들·conntrack·태스크 수 대비 한도, 주요 sysctl |

**PSI(시스템 전체)** 는 기존 샘플러가 1초마다 이미 읽고 있다. 그래서 별도 컴포넌트로 두지 않는다. cgroup별 PSI는 cgroup 컴포넌트에 들어 있다.

### 실험 K: 컴포넌트별 수집 1회 비용

`experiments/k_component_cost.sh`, 원본 `results/k_component_cost/runs.jsonl`. 조건마다 50회 수집하고 3회 반복했다. 값은 회당 CPU의 p50 중앙값(µs)이고, 대괄호 안은 반복 간 최소–최대, w95는 지연 p95다.

| 컴포넌트 | idle (cgroup 141개) | CPU 포화 | cgroup 442개 | cgroup 1,141개 | JSON 크기 |
|---|---|---|---|---|---|
| sched | 248 | 304 (w95 498) | 244 | 252 | 2.3 KB |
| memory | 172 | 205 | 184 | 172 | 1.0 KB |
| slab | **2,022** | 2,383 (w95 **8,718**) | 1,886 | 1,730 | 0.9 KB |
| disk | 183 | 222 | 176 | 185 | 1.1 KB |
| netstat | 259 | 308 | 256 | 265 | 1.2 KB |
| cgroup (파일, 전체) | **11,289** | 15,730 (w95 47,630) | **50,378** | **140,933** | 156 KB |
| kmsg | 13 | 14 | 12 | 12 | 28 B (새 로그 없음) |
| interrupts | 266 | 322 | 265 | 257 | 0.9 KB |
| limits | 361 | 424 | 393 | 359 | 0.6 KB |

- procfs 파일 하나짜리 컴포넌트(sched, memory, disk, netstat, interrupts, limits, kmsg)는 회당 **0.2–0.4 ms**다. 모두 합쳐 약 1.5 ms이고, 2초 주기면 **0.00075코어**다. 키프레임 하나(프로세스+소켓 iterator, 약 14 ms)의 1/10 수준이라 **매 키프레임 수집**한다.
- slab은 2 ms이고 포화 시 p95가 8.7 ms다. `/proc/slabinfo`가 캐시마다 락을 잡고 CPU별 통계를 합산하기 때문이다. 내용(어느 캐시가 컸는지)은 원인을 좁힐 때 쓰는 정보이고, 시스템 전체 Slab 크기는 meminfo에 이미 있다. 그래서 **트리거 시점에만** 수집한다.
- cgroup을 파일로 읽으면 **cgroup 수에 비례**한다. cgroup당 약 120 µs이고 1,141개면 141 ms다. 쿠버네티스 노드(파드당 cgroup 여러 개)에서 2초 주기로 읽으면 0.07코어로, 에이전트 전체 비용보다 크다. 결정 6에서 다룬다.

### 실험 K2: cgroup 수집 방식 (파일 vs BPF cgroup iterator)

`experiments/k2_cgroup_variants.sh`, 원본 `results/k2_cgroup_variants/runs.jsonl`.

| 방식 | 읽는 것 | cgroup 141개 | 442개 | 1,141개 | 1,141개일 때 cgroup당 |
|---|---|---|---|---|---|
| 파일 full | 10개 파일 (cpu.stat, memory.*, pids.*, PSI 3개) | 11,938 µs | 50,465 µs | 140,899 µs | 123 µs |
| 파일 nopsi | 7개 파일 | 7,769 | 34,071 | 94,911 | 83 µs |
| 파일 core | 4개 파일 (cpu.stat, memory.events, pids.current/max) | 6,178 | 25,205 | 70,056 | 61 µs |
| 파일 cpu | cpu.stat 1개 | 3,118 | 10,939 | 28,929 | 25 µs |
| **BPF cgroup iterator** | 커널 구조체에서 full과 같은 값 | **354** | **923** | **2,133** | **1.9 µs** |

- 읽는 파일을 줄여도 cgroup당 디렉터리 순회와 open/read/close가 남는다. cpu.stat 하나만 읽어도 1,141개에서 29 ms다.
- iterator는 커널 안에서 cgroup 트리를 한 번 돌며 `task_group.cfs_bandwidth`(스로틀링), `mem_cgroup.memory_events[]`(max/oom/oom_kill), `pids_cgroup.counter/limit`, `psi_group.total[]`을 바로 읽는다. 전체 파일 방식보다 **66배**, cpu.stat 하나만 읽는 방식보다도 14배 싸면서 정보는 가장 많다.
- **정확성 교차 검증**(`snapbench -cgcheck`): 스로틀링 중인 cgroup과 pids 한도가 걸린 cgroup을 만들고, cgroup 1,143개를 두고 파일 값과 비교했다. 경로 1,143/1,143 일치, `nr_throttled`·`nr_periods`·`oom_kill`·`memory.events max`·`pids` 모두 일치. 차이는 읽는 사이에 바뀌는 memory.current(MiB 단위로 1–2건)와, 파일이 없는 루트 cgroup뿐이었다.

구현하면서 찾은 커널 동작 두 가지:

1. **cgroup iterator는 read() 사이에서 순회를 이어 가지 못한다.** cgroup_mutex를 놓기 때문에, 두 번째 read에서 `EOPNOTSUPP`를 돌려준다. seq_file 버퍼가 32 KiB라서, 레코드를 seq_file에 쓰면 약 128개 cgroup에서 순회가 **잘린다**. 첫 구현이 실제로 1,143개 중 127개만 돌려줬고, 교차 검증에서 드러났다. 그래서 레코드를 BPF array map에 쓰고 seq_file에는 아무것도 쓰지 않는다. 순회 전체가 read 한 번 안에 끝나고, 사용자 공간은 batch lookup 한 번으로 가져온다. map이 꽉 차면(16,384개) 넘친 수를 따로 센다.
2. **이름(64자 Docker container ID)은 레코드에 담지 않는다.** cgroup id가 cgroup 디렉터리의 inode 번호와 같다. 그래서 처음 보는 id가 나타났을 때만 디렉터리를 순회해 경로를 캐시한다. 제어 파일은 읽지 않는다.

cilium/ebpf v0.16은 cgroup iterator의 link 옵션(루트 fd, 순회 순서)을 넘길 수 없다. 그래서 `BPF_LINK_CREATE`를 직접 호출한다.

### 결정

| 컴포넌트 | 기본 모드 | 근거 |
|---|---|---|
| sched, memory, disk, netstat, kmsg | **keyframe** | 회당 0.2–0.4 ms. 기준선과 비교하려면 장애 전 값이 필요하다 |
| cgroup | **keyframe** (iterator) / trigger (파일 대체 경로) | iterator로 cgroup 1,141개에 2.1 ms. iterator가 없는 커널(< 6.1)에서는 파일 방식이 cgroup 수에 비례해 트리거 시점으로 내린다(로그 경고) |
| slab | trigger | 2 ms, 포화 시 p95 8.7 ms. 총량은 meminfo로 매번 본다 |
| interrupts, limits | trigger | 싸지만 실험 L에서 원인을 짚은 시나리오가 없었다(결정 7) |

최종 기본값은 결정 7에 있다.

## 결정 6. 키프레임 사이를 이벤트로 메운다: 재구성 정확도 (실험 J)

`experiments/j_recon_accuracy.sh`, 원본 `results/j_recon_accuracy/eval.jsonl`, `truth-*.jsonl`, 요약 `summary.txt`.

장애 시점의 소켓 테이블을 키프레임만으로 보면, 최대 키프레임 주기만큼 오래된 상태를 보게 된다. 그래서 이미 기록 중인 `inet_sock_set_state` 이벤트를 키프레임 뒤에 적용한다. 이렇게 재구성한 테이블이 실제와 얼마나 맞는지 독립적인 정답과 비교했다.

- 부하: 연결을 계속 열고 닫는 루프백 워크로드(소켓 약 2,400개, 실행당 tcp_state 이벤트 약 17.7만 건).
- 정답: 에이전트와 별개인 프로세스(`snapbench -truth`)가 0.3–1.7초의 무작위 간격으로 소켓 테이블을 읽어 시각과 함께 저장한다.
- 채점: 같은 시각을 번들에서 재구성해 (소켓, 상태) 쌍의 일치율을 계산한다. 일치 / 양쪽 합집합이다. TIME_WAIT/NEW_SYN_RECV minisocket은 상태 전이 이벤트가 없어서 제외했다(한계에 기록).
- 주기 2초와 5초, 각 2회, 실행당 74–81개 시점.

| 주기 | 반복 | 시점 | 키프레임만: 중앙값 / 최저 | **키프레임 + 이벤트: 중앙값 / 최저** |
|---|---|---|---|---|
| 2초 | 1 | 74 | 0.9966 / **0.0059** | **1.0000 / 0.9882** |
| 2초 | 2 | 81 | 0.9966 / **0.0204** | **1.0000 / 0.9864** |
| 5초 | 1 | 81 | 0.9913 / 0.9770 | **1.0000 / 0.9919** |
| 5초 | 2 | 80 | 0.9917 / 0.9785 | **1.0000 / 0.9930** |

키프레임 나이(base age)별 평균(반복 합산):

| 주기 | 키프레임 나이 | n | 키프레임만 (틀린 행) | + 이벤트 (틀린 행) |
|---|---|---|---|---|
| 2초 | 0–0.5 s | 48 | 0.9989 (2.6) | 0.9999 (0.3) |
| 2초 | 0.5–1 s | 47 | 0.9552 (37.3) | 0.9990 (1.5) |
| 2초 | 1–2 s | 60 | 0.9772 (47.8) | 0.9990 (2.3) |
| 5초 | 2–3.5 s | 41 | 0.9882 (28.0) | 0.9982 (4.3) |
| 5초 | 3.5–6 s | 40 | 0.9820 (42.5) | 0.9992 (1.8) |

- **최저 0.6%와 2.0%** 는 두 실행의 첫 시점들이다. 워크로드가 연결을 846개에서 2,021개로 늘리던 구간이었고, 직전 키프레임에는 새 연결이 거의 없었다. 장애 때 흔한 "연결이 한꺼번에 몰리는 순간"에 키프레임만 쓰면 이렇게 무너진다. 같은 시점을 이벤트로 메우면 0.988과 0.999였다.
- 이벤트를 적용하면 키프레임이 얼마나 오래됐든 정확도가 거의 일정하다(0.998–1.000). 남는 오차는 대부분 정답을 읽는 데 걸리는 시간 동안 실제로 바뀐 행이다.
- **에이전트 자체 검증**(번들마다 자동): 트리거 이전 키프레임과 이벤트로 T0의 테이블을 재구성하고, 트리거 직후(0.9 ms 뒤) 읽은 키프레임과 비교한다. 4개 번들에서 일치율은 0.9937–0.9992였다. 불일치는 모두 "재구성에만 있음"(2–17건)이었고 상태 불일치는 0이었다. 이 값은 대시보드의 State 패널에 그대로 표시된다.

**결정:** 키프레임 사이를 tcp_state 이벤트로 메우는 방식을 유지한다. 컨트롤 콘솔에서 tcp_state를 끄면 이 정확도를 잃는다는 경고를 띄운다. 이벤트를 적용하면 주기 5초에서도 정확도가 2초와 같다(중앙값 1.0, 최저 0.99). 그래도 주기는 2초로 둔다. 프로세스 테이블에는 fork/exit 델타 이벤트가 없어서 주기가 곧 신선도이기 때문이다(결정 2).

## 결정 7. 컴포넌트가 실제로 원인을 짚는가: 장애 시나리오 (실험 L)

`experiments/l_fault_scenarios.sh`, 원본 `results/l_fault_scenarios/indicators.jsonl`(최종), `indicators-run1.jsonl`(수정 전), 요약 `summary.txt`.

비용만 보고 고르면 "싸지만 쓸모없는" 컴포넌트가 남는다. 그래서 시나리오마다 원인을 짚어야 할 지표(정답)를 미리 정했다. 그리고 트리거 키프레임의 지표가 장애 주입 전 30초의 기준선을 벗어났는지 채점했다.

- 절차: 에이전트 시작 → **컨트롤 API로** 모든 컴포넌트를 keyframe으로 전환 → 기준선 30초 → 주입 → 20초 뒤 수동 트리거 → `snapbench -indicators`로 채점. 시나리오마다 2회, 무장애 대조군은 3회.
- 지표 판정: 값 ≥ max(최소값, 기준선 × 배수 + 여유). 판정 규칙은 실험 전에 정했다(`internal/snapshot/indicators.go`).
- 격리: 모든 장애는 전용 cgroup(`/sys/fs/cgroup/rewind-l`), 스크래치 디렉터리, 전용 netns/veth, 루프백 포트 안에서만 일으켰다.

| 시나리오 | 주입 | 원인을 짚은 지표 (2/2회) | 값 (기준선) |
|---|---|---|---|
| CPU 포화 | stress-ng --cpu 24 | sched.cpu_busy_pct, runqueue_wait, procs_running | 100% (4%), 1,100–1,280 ms/s/cpu (0.5–0.9) |
| cgroup 스로틀링 | cpu.max 0.2 CPU + stress-ng 4 | **cgroup**.max_throttled_pct | 100% (0) |
| OOM | memory.max 200 MB, 300 MB 할당 ×2 | cgroup.oom_kill, memory.oom_kill, **kmsg** | 310–383건 (0), 커널 로그 "Memory cgroup out of memory: Killed process … (stress-ng-vm)" |
| 메모리 압박 | memory.high 200 MB, 260 MB 상주 | **cgroup**.max_memory_pressure_pct | 81–92% (0) |
| 디스크 포화 | fio 4k randwrite, iodepth 32 ×4 | disk.busiest_util_pct, avg_queue | 100% (0.2–0.4), 큐 98–104 (0.01) |
| TCP 손실 | netem 15% (전용 veth) | netstat.tcp_retrans_segs_per_s | 62–81 /s (0) |
| CLOSE_WAIT 누수 | close 안 하는 서버 | **socket**.close_wait | 300 (0) |
| listen 큐 넘침 | backlog 8, accept 안 함, 400 연결 | netstat.listen_overflows, socket.listen_queue_full | 6,290건⁽ᵃ⁾ (0), 1개 (0) |
| fork 폭주 | pids.max 400 cgroup에서 fork 루프 | **cgroup**.max_pids_pct, process.process_count | 99.8% (0.7), 431개 (32) |
| dentry 폭증 | 없는 경로 stat 반복 | **slab**.top_cache_growth_mb (= `dentry`), memory.slab_growth_mb | +238–706 MB (0) |
| **무장애 대조군** | 없음 | — | 3회 중 1회 `listen_overflows` = 1 (오탐 1건) |

**10개 시나리오 모두 정답 지표가 2회 다 떴다.** 굵게 표시한 컴포넌트는 그것 없이는 원인을 짚을 수 없는 경우다. 예를 들어 cgroup 스로틀링에서 노드 전체 CPU는 여유가 있다. sched 지표는 원인을 말하지 못하고, cgroup 컴포넌트만 "이 cgroup이 100% 스로틀링됐다"고 말한다.

정답에 넣었지만 뜨지 않은 지표(임계값을 바꾸지 않고 그대로 기록):

- TCP 손실의 `socket.retransmitting_sockets`: 테스트 트래픽이 연결 1–2개라 최소값 5에 못 미쳤다(값 2). 대신 netstat가 원인을 짚었다.
- fork 폭주의 `sched.forks_per_s`: pids 한도에 곧바로 막혀 fork가 **실패**했다. 실패한 fork는 `/proc/stat processes`에 잡히지 않는다(값 2–4/s). 원인은 cgroup pids가 짚었다.

정답 외에 매번 뜬 지표는 모두 설명 가능한 2차 효과였다. CPU 포화 → cgroup CPU 압박, 스로틀링 → run-queue 대기, OOM → memory.max 이벤트, 디스크 포화 → 인터럽트·ctx switch, listen 넘침 → SYN 재전송과 타임아웃.

(a) 측정 당시 지표는 `ListenOverflows + ListenDrops`였다. 커널은 accept 큐 overflow마다 두 카운터를 모두 올리므로 overflow 1건이 2로 셌다. 지금은 `ListenDrops`(상위 집합)만 센다. 임계값 10은 그대로라서 실제 감도는 drop 5건에서 10건으로 바뀌었다. 재측정 전.

**무장애 대조군의 오탐 1건**은 실제로 커널이 연결 1개를 버린 사건이다(`ListenOverflows` +1). "1건이라도 있으면 표시"로 정의한 카운터형 지표라서 생긴 결과다. 데이터를 본 뒤에 임계값을 올리지 않았다. 대시보드에는 값과 기준선이 함께 나오므로 1건인지 6,290건인지는 바로 구분된다.

### 실험이 드러낸 버그와 데이터를 본 뒤의 변경 (투명하게)

1회차(`summary-run1.txt`)에서 메모리 압박은 1/2회만 떴고, 값이 **806%** 였다. PSI 퍼센트가 100을 넘을 수는 없다. 원인은 트리거 키프레임이 직전 주기 키프레임과 약 0.1초 차이로 찍히는 데 있었다. 커널이 2초마다 갱신하는 PSI 누적값의 증가분을 0.1초로 나눈 것이다. 그래서 트리거 시점 비율은 **최소 1.9초 간격의 키프레임 쌍**으로 계산하도록 고쳤다(`MinRateWindow`). 이것은 측정 버그 수정이다.

같은 1회차에서 listen 넘침의 `socket.syn_recv_and_backlog`(SYN_RECV 수 + 가득 찬 accept 큐 길이의 합)는 9로, 최소값 10에 1이 모자랐다. 큐 길이를 더하는 정의가 애초에 잘못이었다. "가득 찬 accept 큐가 있다"는 크기와 무관하게 이상 상태다. 그래서 `socket.listen_queue_full`(큐가 가득 찬 listen 소켓 수, 1 이상이면 표시)로 바꿨다. **데이터를 본 뒤의 정의 변경**이므로 여기에 밝혀 둔다. 두 수정 뒤 모든 시나리오를 다시 돌린 결과가 위 표다.

### 최종 기본값

| 컴포넌트 | 기본 | 비용 (K/K2) | 원인 식별 (L) |
|---|---|---|---|
| sched | keyframe | 0.25 ms | CPU 포화 |
| memory | keyframe | 0.17 ms | OOM, dentry(총량) |
| disk | keyframe | 0.18 ms | 디스크 포화 |
| netstat | keyframe | 0.26 ms | TCP 손실, listen 넘침 |
| cgroup | keyframe (iterator) | 2.1 ms @1,141 | 스로틀링, OOM, 메모리 압박, fork 폭주 |
| kmsg | keyframe | 0.01 ms | OOM (프로세스 이름까지) |
| slab | trigger | 2.0 ms, p95 8.7 ms | dentry (어느 캐시인지) |
| interrupts | trigger | 0.27 ms | 짚은 시나리오 없음 |
| limits | trigger | 0.36 ms | 짚은 시나리오 없음 |

- 원인을 짚은 컴포넌트 중 싼 것은 매 키프레임 수집한다. 기준선과 비교하려면 장애 전 값이 필요하기 때문이다.
- slab은 원인을 짚었지만 비싸다. 총량 증가는 memory(meminfo Slab)가 매번 잡고, 어느 캐시인지는 트리거 시점의 slab 상위 목록으로 본다. trigger 모드에서는 기준선이 없어서 `slab.top_cache_growth_mb` 지표는 계산되지 않는다(목록만 남는다).
- interrupts와 limits는 10개 시나리오 어디에서도 원인을 짚지 못했다. 싸지만 매번 모을 근거가 없어 trigger로 둔다. fd 고갈과 conntrack 고갈 시나리오는 아직 만들지 않았다(다음 단계).
- 모든 모드는 콘솔에서 바꿀 수 있다. 바꾸면 감사 로그와 번들에 남는다.

정리하면, 매 키프레임에 붙는 컴포넌트 6개의 비용은 iterator cgroup 포함 약 3.3 ms다. 2초마다 0.0017코어다. 이 비용으로 이 실험의 장애 10종 모두에서, 그리고 그중 4종은 오직 이 컴포넌트들로만 원인을 짚을 수 있었다.




