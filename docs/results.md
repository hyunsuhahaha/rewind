# 실험·벤치마크 결과

모든 수치는 실제 Linux 커널(WSL2 `6.6.87.2-microsoft-standard-WSL2`, 12 vCPU, 7.6 GB)에서 측정했다. 원본은 `results/`에 있다(`run_all.out`, 실험별 디렉터리, `bench/raw.csv`, `bench/summary.json`, `bundles/`).

## 측정 환경에 대한 주의

- **유휴 상태가 조용하지 않다.** WSL2 커널을 docker-desktop/k3s와 공유한다. 측정 내내 `unattended-upgrades`가 한 코어를 100% 사용했다(사용자 프로세스라 중단하지 않음). 그래서 유휴 CPU PSI(some)가 **중앙값 40~80%**였다. 이 호스트에서 CPU PSI는 판별력이 거의 없다.
- 그래서 고정 임계값 대신 **baseline 상대 임계값**(학습된 p90 × 1.2, 30초 warm-up 후 활성)을 쓴다. 신호 자체의 상한(PSI ≤ 100%)에 막혀 판별이 불가능해지면 rule을 `insensitive`로 표시한다(`/api/status`의 `trigger_rules`).
- VM 디스크(vhdx)와 가상 CPU다. 절대 수치를 베어메탈과 비교하면 안 된다.

## 개발 중 실험이 드러낸 문제와 수정

실패도 결과다. 최종 수치는 아래 수정을 모두 반영한 뒤 **처음부터 다시 실행한 결과**에서 가져왔다. 수정 전 데이터로 다시 채점한 값은 쓰지 않았다.

| 실험 | 관찰 | 원인 | 수정 |
|---|---|---|---|
| A (초기) | 주입 4초 전에 오탐. 실제 부하는 cooldown 중이라 놓침 | 유휴 PSI가 이미 64% | baseline 상대 임계값과 startup grace |
| A (2차) | 24개 워커가 CPU를 100% 쓰는데도 미탐 | PSI baseline p90이 86 → 유효 임계값 104(도달 불가) | `runnable_per_cpu`(/proc/stat procs_running) 신호, PSI 상한 95, insensitive 표시 |
| B | fio가 디스크를 포화시켜도 미탐. **I/O PSI는 약 0%** | libaio/io_uring 제출자는 io_schedule에서 잠들지 않아 I/O stall로 집계되지 않음 | `/proc/diskstats`의 큐 깊이·사용률을 신호로 추가(`disk_queue` rule) |
| B | verify가 `post-events`에서 window 위반 4건 검출 | freeze 직전에 커널이 타임스탬프를 찍은 이벤트가 ringbuf에서 늦게 읽혀 post 청크로 들어감 | 버퍼 위치가 아니라 커널 타임스탬프로 pre/post를 재분할하고, 옮긴 개수를 manifest `loss.notes`에 기록 |
| C | TCP 손실 실험에서 원인 순위 1위가 `cpu_contention`(오답) | sched p99가 log2 버킷 한 칸(16→32 ms) 움직인 걸 근거로 셈. WSL에서는 평소 흔들림 수준 | 버킷 두 칸(×4) 이상만 인정. 재전송 비율 ≥2%를 강한 근거로 반영 |
| D | 시계열 CSV가 비어 있음 | 하네스의 Python f-string 이스케이프 오류(조용히 실패) | `%` 포맷으로 교체 |

## 최종 실험 결과 (fresh run)

정답(ground truth)은 실험 스크립트만 알고, 분석기는 보지 못한다. 채점은 사후에 한다.

| 실험 | 주입 | 트리거 | 탐지 지연 | pre 이력 | post | 1위 후보 (판정) | 정답 | verify | 주입 전 오탐 | 커널 유실 |
|---|---|---|---|---|---|---|---|---|---|---|
| A CPU 경합 | stress-ng --cpu 24 | cpu_saturation | 3.9 s | 44.0 s / 38,280 ev | 30.0 s | cpu_contention (weak) | ✅ | ✅ | 0 | 0 |
| B 디스크 포화 | fio randwrite direct, iodepth 64 × 4 | disk_queue | 2.9 s | 43.0 s / 34,833 ev | 8.0 s ¹ | disk_saturation (weak) | ✅ | ✅ | 0 | 0 |
| C TCP 손실 | netem loss 8%, delay 10 ms (전용 netns/veth) | tcp_retransmit | 2.9 s | 44.0 s / 34,415 ev | 31.0 s | tcp_loss (supported) | ✅ | ✅ | 0 | 0 |
| D 관측기 과부하 | stress-ng --switch 0→48, 1 MiB ringbuf | manual | – | 82.7 s / 234,582 ev | 15.4 s | cpu_contention (weak) | (해당 없음) | ✅ | 0 | 0 |

¹ B는 초당 약 8만 건의 블록 요청이 발생했다. post 버퍼 예산(32 MiB)이 8초 만에 차서 `post_buffer_budget_reached`로 일찍 끝났다. 이 사실은 bundle의 `end_reason`에 그대로 남는다. 이 실행에서는 커널 유실은 0이었다. 다만 userspace 큐에서 1건이 drop되어 manifest와 대시보드에 "userspace dropped 1"로 표시된다.

**해석**

- 3개 장애 실험 모두에서 정답 카테고리가 1위였다. 다른 카테고리는 모두 `not_supported`였다.
- 판정 강도는 C만 `supported`이고 A·B는 `weak`이다. 이 결과에 맞춰 규칙을 다시 조정하지 않았다.
  - A: sched p99가 버킷 두 칸 이상 움직이지 않았다. PSI baseline이 75%라서 PSI도 근거가 되지 못했다.
  - B: I/O PSI가 낮았다. 디바이스 지연도 ×4(1→4 ms)에 그쳐 강한 근거 기준(16 ms)에 못 미쳤다.
  - 대신 분석 결과가 이유를 사실(fact)과 추론(inference)으로 나눠 명시한다. 예: "비동기 제출자는 I/O stall로 집계되지 않으므로 PSI로는 이 포화를 볼 수 없다."
- B의 블록 요청 발행자는 `fio`로 관측됐다. 다만 rq_issue 시점이라 "kworker일 수 있음"이라는 단서를 단다.
- A에서는 이름 기준 CPU 집계로 `stress-ng-cpu`(최대 24개 프로세스, 8.76코어, baseline 0)를 찾아냈다. PID별 top-N이었다면 워커당 0.4코어씩이라 보이지 않았을 것이다.

### 실험 D: 과부하 시 적응

Full-emit 정책과 1 MiB ringbuf로 시작한 뒤, context-switch 폭주를 0→48 워커로 키웠다.

| 단계 | 누적 seen | 누적 emitted | lost | governor | RSS |
|---|---|---|---|---|---|
| 0 워커 | 0.23 M | 75 k | 0 | 2 | 23 MB |
| 8 워커 | 13.1 M | 173 k | 0 | 5 | 36 MB |
| 24 워커 | 40.7 M | 231 k | 0 | 5 | 43 MB |
| 48 워커 + capture | 60.6 M | 321 k | 0 | 5 | 96 MB (persist 중 피크) |

- governor가 커널 정책을 단계적으로 거칠게 했다(임계값 ×2^L, 샘플링 1/(N·4^L)). 그래서 **6천만 이벤트 중 ringbuf 유실은 0**이었다.
- 유실은 0이지만 **sampled_out으로 의도적으로 버린 이벤트는 있다.** 이 숫자는 bundle `capture-stats.json`의 `kernel_window_deltas`에 seen/filtered/sampled_out/emitted/lost로 나뉘어 기록된다. 유실을 샘플링으로 바꾼 것이지 숨긴 것이 아니다.

## 오버헤드 벤치마크

워크로드는 in-process HTTP 서버와 32개 클라이언트(요청당 200 µs CPU 작업)다. 4개 조건을 교차 순서로 5회씩 반복했다(1회 20초). 값은 **중앙값 [최소–최대]**다.

| 조건 | 처리량 req/s | p95 µs | p99 µs | 에이전트 CPU (코어) | RSS MB | 디스크 쓰기 MB |
|---|---|---|---|---|---|---|
| none | 30,621 [28,650–33,013] | 2,928 [2,395–3,420] | 6,159 [5,363–7,111] | – | – | – |
| normal | 29,400 [24,466–33,343] | 3,115 [2,326–4,402] | 6,522 [5,322–9,540] | 0.049 [0.035–0.065] | 31.9 | 0 |
| incident | 28,495 [24,541–32,291] | 3,388 [2,560–4,331] | 6,974 [5,499–9,790] | 0.071 [0.054–0.088] | 33.4 | 1.8 |
| continuous (비교군) | 24,445 [23,420–28,411] | 4,593 [3,653–4,754] | 8,777 [6,653–9,722] | 0.775 [0.760–0.794] | 38.1 | 41.6 / 20 s |

none 대비 변화(중앙값 기준):

| 조건 | 처리량 | p95 | p99 |
|---|---|---|---|
| normal | −4.0% | +6.4% | +5.9% |
| incident | −6.9% | +15.7% | +13.2% |
| continuous | −20.2% | +56.9% | +42.5% |

**예산 대비 판정 (정직하게)**

- 에이전트 CPU ≤ 0.05코어: normal 중앙값 **0.049로 경계선**이다. 최대값 0.065는 초과했다. 충족했다고 보기 어렵다. 게다가 이 값에는 커널 안 eBPF 비용(http에서 0.065코어)이 빠져 있다. 아래 실험 E를 보라.
- RSS ≤ 150 MiB: **충족**. normal 32 MB, D의 최악 피크 96 MB.
- 버퍼 ≤ 64 MiB: **충족**. 설계상 고정(32+32 MiB 청크 풀).
- BPF map: 10.4 MB(memlock 기준).
- 이벤트 유실: 전 조건 0.
- P95 +5% 이내: normal 중앙값 **+6.4%로 초과**다. 다만 none 자체의 p95 범위가 2,395–3,420 µs(±17%)여서 5회 반복으로는 차이를 판별할 수 없다. **"예산 충족"이라고 주장하지 않는다.** 판별하려면 조용한 호스트에서 반복 수를 늘려야 한다.
- 핵심 결론: 같은 커널 hook을 쓰면서 **항상 전부 기록하는 방식(continuous)은 CPU가 16배, p95 증가폭이 약 9배**였다. 적응형 기록(normal)이 그 비용을 대부분 피한다. 이 비교는 반복 간 범위가 거의 겹치지 않아서 잡음과 구분된다.

### 정정: 위 "에이전트 CPU"에는 커널 안 비용이 빠져 있다 (실험 E)

위 표의 에이전트 CPU는 **유저스페이스 프로세스만** 잰 값이다. eBPF 프로그램이 커널 안에서 쓰는 시간은 각 hook을 부른 태스크의 시간으로 잡히므로 여기에 나타나지 않는다. `kernel.bpf_stats_enabled`로 커널 내부 실행 시간을 따로 측정했다(`experiments/e_overhead_audit.sh`, `results/e_overhead_audit/summary.txt`).

| 워크로드 | 호출/s | ns/call | 커널 안 비용 |
|---|---|---|---|
| http (위 벤치마크와 같음) | 28,134 | 2,297 | **0.065코어** (유저스페이스 0.049보다 큼) |
| stress-ng --switch (스케줄러 최악) | 322,604 | 1,060 | **0.34코어** (노드의 2.85%) |

hook별 최악 조건(none → normal, 5회 중앙값):

- 컨텍스트 스위치 처리량: **−24.0%**. 범위가 겹치지 않으므로 실제 비용이다.
- fio 4k randread: −10.8%(범위가 겹침). p99는 +22.5%.
- http: +0.9%(차이를 판별할 수 없음).

따라서 "normal 0.049코어"는 전체 관측 비용이 아니다. 전체 비용은 **유저스페이스와 커널 안 비용을 합쳐서** 봐야 한다. 스케줄러 hook이 대부분을 차지한다.

**캡처가 장애를 키우는가 (실험 E Part 3, 3회)**: 워크로드를 계속 돌리면서 수동 트리거로 캡처 생애주기 전체를 관측했다.

- 에이전트 자신의 활동이 트리거를 일으킨 경우: **0회** / 3회.
- 번들 저장 구간(약 1초): 에이전트 CPU 0.23–0.86코어, 쓰기 0.9–3.4 MB(시스템 전체 1.2–4.2 MB). 디스크 큐 깊이 최대 0.08로, 디스크 포화를 일으키지 않았다.
- 저장 구간의 워크로드 p99는 normal 구간의 최댓값을 넘지 않았다.
- 번들 이벤트의 2–10%는 에이전트 자신(status 폴링)의 sched/tcp_state 이벤트다. 분석할 때 걸러낼 대상으로 남겨 둔다.

### 최적화: 스케줄러 hook의 상태 저장소를 task local storage로 (실험 F)

> 반복별 원본 데이터, 코드 전후 비교, 정확성 검증은 [optimization.md](optimization.md)에 있다.

스케줄러 hook은 wakeup 시각을 저장하고 switch 때 꺼내 쓴다. 이 저장소를 전역 `LRU_HASH`(tid 키)에서 `BPF_MAP_TYPE_TASK_STORAGE`로 바꿨다. 해시 조회와 LRU 잠금이 사라지고, 태스크가 종료되면 커널이 상태를 회수하므로 exit hook도 필요 없다.

- 커널 6.2 이상에서만 스케줄러 hook에서 재진입 안전하다. 그래서 `--sched-backend auto`가 uname을 보고 고른다. 조건이 맞지 않거나 로드에 실패하면 lru로 돌아간다.
- `results/f_sched_backend_ab/` (stress-ng --switch, 5회 중앙값):

| backend | 처리량 | none 대비 | ns/call | 커널 안 비용 |
|---|---|---|---|---|
| none | 103,183 | – | – | – |
| lru | 79,807 | −22.7% | 1,259.5 | 0.261코어 |
| **tls (새 기본값)** | 88,835 | **−13.9%** | **743.7** | **0.123코어** |

- 호출당 비용 **−41%**. 1.4 MB짜리 LRU 맵도 없어졌다(sched_tls memlock 768 B).
- http에서는 두 backend 모두 약 2.6–2.7 µs/call이었다. 이 워크로드에서는 none 자체의 범위(20k–41k req/s)가 넓어 처리량 차이를 판별할 수 없었다.

### 기각: wakeup hook 없이 `sched_info.last_queued`만 쓰기 (실험 G)

커널이 이미 기록하는 `sched_info.last_queued`를 쓰면 switch hook 하나로 runqueue 대기 시간을 잴 수 있다. 같은 스위치에서 tls, lru, si 세 방식을 동시에 계산해 비교했다(`bpf/siprobe.bpf.c`, `results/g_schedinfo_probe/summary.txt`).

- **lru와 tls는 4가지 부하에서 약 109만 건의 같은 스위치 모두에서 차이 0으로 일치했다.** 저장소를 바꿔도 측정 의미가 같다는 근거다.
- si 방식은 싸다. 호출당 253 ns, switch 부하에서 0.04코어.
- 그러나 **값을 체계적으로 작게 잰다.** 평균 대기 시간이 idle에서 tls 10.9 µs 대 si 2.1 µs, switch에서 9.6 µs 대 2.0 µs였다. ±10 µs 안에서 일치한 비율은 78–94%였다. `rq->clock`이 enqueue 시점에 갱신되지 않은 값을 쓰기 때문으로 보인다.
- 이 값은 트리거와 분석의 근거이므로 이 오차는 받아들일 수 없다. **기본값은 tls로 유지한다.** si는 대략적인 추세만 필요할 때의 선택지로만 남긴다.
- 이번 실행의 처리량(none 111,789 / si +2.5% / tls −0.4%)은 none 범위가 넓어 판별할 수 없었다. 처리량 비교는 실험 F를 기준으로 한다.

## 테스트

- `go test ./internal/...`: rolling, trigger, bundle, analysis 패키지의 단위 테스트가 모두 통과한다.
  - bundle round-trip과 변조 검출, 크기 상한 시 오래된 pre부터 절단, 디스크 부족 시 아무것도 쓰지 않음, retention, 크래시 복구, freeze 경계 재분할, ID 경로 검증을 확인한다.
  - analysis는 합성(synthetic) 데이터로 규칙만 확인한다. 평탄한 신호면 Unknown, 높은 PSI baseline에서도 CPU 포화를 판정하는지, libaio 디스크 포화를 판정하는지 등이다.
- `rewind check`: 9개 hook 모두 attach에 성공했다.
- E2E 수동 트리거: bundle 생성과 13개 verify 항목을 통과했다.

## 검증하지 못한 것 / 다음 단계

- **Kubernetes/Helm**: `deploy/helm/rewind`는 **초안**이다. privileged 대신 `CAP_BPF`/`CAP_PERFMON`/`CAP_SYS_RESOURCE`, readOnlyRootFilesystem, hostPID를 쓴다. 클러스터에 배포해 검증하지 않았다. 사용자의 기존 클러스터를 건드리지 않기 위해서다.
  - 리뷰 반영: `system-node-critical`, CPU limit 제거(장애 중 에이전트 스로틀링 방지), 메모리 requests = limits, `hostNetwork`(host netns를 BPF iterator로). `helm template` 렌더링은 helm 미설치로 미검증
  - 파드 netns: 차트 권한으로 `/proc/<pid>/net/*` 경로 동작을 `setpriv`로 실측 ([실험 P](investigation.md))
  - 미구현: 번들의 노드 외부 업로드. 노드 소실(디스크 풀, 커널 패닉, 오토스케일러 회수) 시 번들도 소실
- **Terraform / Argo CD / Alertmanager**: 미착수다. 유료 클라우드 리소스는 만들지 않았다.
- **베어메탈과 다른 커널 버전**: WSL2 6.6에서만 검증했다. CO-RE fallback(`__state`/`state`)은 코드에만 있고, 구형 커널에서 실행해 보지 않았다.
- **판정 강도 보정**: A·B가 `weak`에 머문 원인은 이 호스트의 baseline 소음이다. 규칙 가중치를 조정하려면 별도 호스트에서 독립 실험을 해야 한다. 같은 데이터로 조정하면 과적합이다.
- **오버헤드 예산 판별력**: 조용한 호스트에서 반복 ≥ 20회가 필요하다.

## 상태 스냅샷과 장애 시나리오

상태 키프레임(BPF iterator), 컴포넌트별 수집 비용, 재구성 정확도, 장애 10종 시나리오 결과는 [state-snapshot.md](state-snapshot.md)에 결정별로 정리했다(실험 H, I, I2, J, K, K2, L). 원본은 `results/h_*` ~ `results/l_*`에 있다.
