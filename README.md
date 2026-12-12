<h1 align="center">REWIND</h1>
<p align="center"><b>장애 당시의 노드 상황을 사후에 재현하기 위한 eBPF 기반 기록기</b><br>
<b>낮은 관측 오버헤드</b>로 상시 실행 · 장애 감지 시 전후의 커널 이벤트와 프로세스·소켓·cgroup 상태 보존</p>

<p align="center">
  <img src="docs/img/rewind.gif" alt="장애 구간을 되감으며 소켓·프로세스 테이블을 재구성하는 화면" width="900"><br>
  <sub>장애 56초 전 → 트리거 → 이후 20초. 키프레임 + tcp_state 이벤트로 각 시점의 테이블을 재구성한다</sub>
</p>

---

## 문제

장애가 끝나고 나면 남는 것은 보통 1분 단위로 평균 낸 메트릭이다. "그 30초 동안 run-queue에서 누가 기다렸나", "어느 cgroup이 스로틀링됐나", "CLOSE_WAIT가 어느 포트에 쌓였나"는 이미 사라진 뒤다.

| 방법 | 문제 |
|---|---|
| 모든 이벤트를 항상 기록 | 같은 hook 기준으로 CPU 0.775코어, p95 +57% (실험: continuous) |
| 장애가 난 뒤 `/proc`을 긁기 | 이미 늦다. 게다가 포화 상태에서는 프로세스 5,000개 스냅샷 하나에 301 ms(p95)가 걸리고, 그 CPU가 장애를 키운다 |
| 메트릭만 수집 | 평균과 집계만 남고 개별 증거(PID, 소켓, 지연 분포)가 없다 |

REWIND는 평소에는 커널 안에서 집계하고 이상치만 전송한다. 최근 2분은 고정 크기 버퍼에 들고 있다. 트리거가 걸리면 그 버퍼를 복사 없이 떼어 내고, 해당 유형만 정밀하게 기록한 뒤 번들로 저장한다.

## 동작

<p align="center"><img src="docs/img/how-it-works.svg" alt="동작 타임라인" width="900"></p>

| 단계 | 내용 |
|---|---|
| Normal | sched·block·tcp hook이 커널 안에서 log2 히스토그램을 만들고 임계값을 넘는 이벤트만 ring buffer로 보낸다. 2초마다 BPF iterator로 프로세스·TCP 소켓·cgroup 테이블을 읽어 행 단위 델타로 쌓는다 |
| Trigger | PSI, run-queue 지연 p99, block 지연 p99, 재전송률을 1초마다 기준선 상대 임계값과 비교한다(연속 3–4윈도, 히스테리시스, cooldown). 수동 트리거도 가능하다 |
| Incident | 해당 카테고리(cpu/disk/network)만 임계값을 낮추고 샘플링을 늘린다. 키프레임은 1초마다 |
| Bundle | 이벤트(pre/post), 상태 키프레임, 1초 신호, 분석 결과, manifest + sha256. atomic rename, 디스크 상한 적용 |
| 조사 | 원인 후보별 지지·반대 증거와 fact/inference 구분. 근거가 없으면 Unknown. 장애 구간의 임의 시점으로 소켓·프로세스 테이블을 되감아 본다 |

## 구조

<p align="center"><img src="docs/img/architecture.svg" alt="구조" width="900"></p>

## 측정 결과

모든 수치는 WSL2(커널 6.6, 12 vCPU)에서 반복 측정한 중앙값이다. 원본 데이터와 재현 스크립트는 `results/`, `experiments/`에 있다.

**장애 실험** — 격리된 cgroup / 전용 netns+veth에서 주입하고, 정답은 채점에만 쓴다.

| 주입 | 트리거 | 탐지 지연 | 1위 원인 후보 | 커널 유실 |
|---|---|---|---|---|
| CPU 경합 (stress-ng 24) | cpu_saturation | 3.9 s | cpu_contention ✅ | 0 |
| 디스크 포화 (fio randwrite) | disk_queue | 2.9 s | disk_saturation ✅ | 0 |
| TCP 손실 (netem 8%) | tcp_retransmit | 2.9 s | tcp_loss ✅ | 0 |

**상태 컴포넌트가 원인을 짚는가** — 장애 10종 × 2회 + 무장애 대조군 3회. 원인 지표는 실험 전에 정했다 ([결정 7](docs/state-snapshot.md))

| 장애 | 원인을 짚은 컴포넌트 | 트리거 시점 값 (기준선) |
|---|---|---|
| CPU 포화 | sched | run-queue 대기 1,100–1,280 ms/s/cpu (0.5–0.9) |
| cgroup CPU 스로틀링 | cgroup | 스로틀 100% (0) — 노드 CPU는 여유 |
| OOM | cgroup · memory · kmsg | OOM kill 310–383건, 커널 로그의 프로세스 이름 |
| 메모리 압박 (memory.high) | cgroup | cgroup 메모리 PSI 81–92% (0) |
| 디스크 포화 | disk | util 100%, 큐 98–104 (0.01) |
| TCP 손실 | netstat | 재전송 62–81 /s (0) |
| CLOSE_WAIT 누수 | socket | 300 (0) |
| listen 큐 넘침 | netstat · socket | overflow 6,290건, 가득 찬 listen 큐 1개 |
| fork 폭주 | cgroup · process | pids 한도 99.8%, 프로세스 32 → 431 |
| dentry 폭증 | slab · memory | dentry 캐시 +238–706 MB |

10종 모두 2회 다 검출. 대조군에서는 3회 중 1회 `listen_overflows` = 1(실제 커널 drop 1건)이 떴다. interrupts·limits는 원인을 짚은 시나리오가 없어 트리거 시점에만 수집한다.

**관찰자 효과**

| 항목 | 값 | 근거 |
|---|---|---|
| 상주 비용 (normal) | 에이전트 0.049코어, RSS 32 MB, p95 +6.4%¹ | [results.md](docs/results.md) |
| 항상 전부 기록(비교군) 대비 | CPU 1/16, p95 증가폭 약 1/9 | 〃 |
| 스케줄러 hook 최적화 (LRU → task storage) | 호출당 커널 시간 −41%, 커널 CPU −53% | [optimization.md](docs/optimization.md) |
| 상태 키프레임 추가 후 에이전트 CPU | −49% (기존 2초마다 `/proc` 순회를 대체) | [state-snapshot.md](docs/state-snapshot.md) |

¹ 기준선의 반복 간 변동(±17%)보다 작아서 "예산 충족"이라고 주장하지 않는다.

**상태 스냅샷**

| 결정 | 비교 | 결과 |
|---|---|---|
| 프로세스 테이블 수집 | `/proc` vs BPF iter/task (5,000개, CPU 포화) | CPU 126 → 15 ms, p95 301 → 81 ms |
| cgroup 수집 | cgroup 파일 vs BPF iter/cgroup (1,141개) | 141 ms → **2.1 ms** |
| 메모리 이력 | 전체 보관 vs 행 단위 델타 (32 MB 상한) | 22 s → 68 s+ 보관, RSS −20% |
| 번들 저장 | 전체 gz vs 델타 gz (120 s 캡처) | 12.35 MB → 0.42 MB |
| 소켓 테이블 재구성 | 키프레임만 vs 키프레임 + tcp_state 이벤트 | 최저 일치율 0.6% → 98.6% |

## 화면

데모 장애(`experiments/demo_incident.sh`)로 만든 실제 번들이다. 한 cgroup이 CPU를 포화시키고, CPU 상한이 걸린 다른 cgroup이 스로틀링되며, 그 안의 서버가 CLOSE_WAIT 소켓을 쌓는다. 자동 트리거(`cpu_saturation`)가 잡았다.

**장애 상세** — 트리거 조건, 보존 구간(직전 56 s / 이후 20 s), 유실 0, 근거가 붙은 원인 후보

<img src="docs/img/incident.png" alt="장애 상세" width="900">

**상태 되감기** — 기준선 대비 벗어난 지표(cgroup 스로틀링 100%, run-queue 대기 0.7 → 1,306 ms/s, CLOSE_WAIT 0 → 208)와, 슬라이더로 고른 시점의 프로세스·소켓 테이블. 아래 자기 검증은 T0 재구성과 직후 키프레임의 일치율(223/223)

<img src="docs/img/state.png" alt="상태 되감기" width="780">

**런타임 컨트롤** — 이벤트 소스, 트리거 규칙, 상태 컴포넌트를 재시작 없이 바꾼다. 변경마다 작성자·사유가 감사 로그에 남고, 번들에 당시 설정이 기록된다

<img src="docs/img/controls.png" alt="런타임 컨트롤" width="900">

**플릿 콘솔** — `rewind console`이 여러 에이전트를 pull 방식으로 조회한다. 여러 노드를 골라 같은 변경을 한 대씩 적용하고, 첫 실패에서 멈춘다

<img src="docs/img/fleet.png" alt="플릿 콘솔" width="900">

## 빠른 시작

요구사항: Linux 5.8+ (BTF), cgroup v2, PSI, root 또는 `CAP_BPF`+`CAP_PERFMON`. cgroup iterator는 6.1+(없으면 cgroup 파일로 대체). 빌드에는 Go 1.22+, clang 14+, bpftool, Node 18+가 필요하다.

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

주요 플래그: `--retention 120s --capture 30s --pre-mb 32 --post-mb 32 --keyframe-every 2 --max-total-mb 1024 --control-token-file`. 기본 정책은 `rewind agent --print-policy`로 볼 수 있다.

## 문서

| 문서 | 내용 |
|---|---|
| [design.md](docs/design.md) | 설계와 트레이드오프 |
| [state-snapshot.md](docs/state-snapshot.md) | 상태 키프레임·컴포넌트 설계, 결정마다 원본 벤치마크와 기각한 대안 |
| [console.md](docs/console.md) | 런타임 컨트롤, 플릿 콘솔, 보안 검토 |
| [optimization.md](docs/optimization.md) | 관찰자 효과 감사와 스케줄러 hook 최적화 (전/후) |
| [results.md](docs/results.md) | 장애 실험, 오버헤드 벤치마크 |
| [limitations.md](docs/limitations.md) | 관측 한계 |

## API

| | |
|---|---|
| `GET /api/status` | 상태 머신, 버퍼, governor, 키프레임 저장소 |
| `POST /api/trigger` | 수동 트리거 |
| `GET /api/incidents`, `/api/incidents/{id}` | 목록, manifest·분석·상태 요약 |
| `GET /api/incidents/{id}/timeline`, `/events` | 원본 이벤트 기반 버킷, 원본 이벤트 조회 |
| `GET /api/incidents/{id}/state?at=<mono ns>` | 해당 시점의 소켓·프로세스 테이블 재구성 |
| `GET /api/incidents/{id}/verify`, `/export` | 번들 검증, tar.gz |
| `GET·PATCH /api/control`, `GET /api/control/history` | 런타임 컨트롤, 변경 이력 |
| `GET /metrics` | Prometheus (`rewind_*`) |

## 범위

단일 노드 에이전트와 pull 방식 플릿 콘솔까지다. 수집하지 않는 것: 패킷 payload, HTTP body, 인증 정보, TLS 평문. `deploy/helm/rewind`(DaemonSet, privileged 대신 CAP_BPF/CAP_PERFMON)는 클러스터에서 검증하지 않은 초안이다. Alertmanager 연동은 다음 단계다. 측정 환경이 WSL2 단일 호스트라는 한계는 각 문서에 적어 두었다.
