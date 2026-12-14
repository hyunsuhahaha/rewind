# SRE 검증: k3s 배포 후 장애 주입 (2026-12-13)

후속 검증: [장애 번들 저장 메모리 검증 (2026-12-14)](streaming-export-validation.md). 최신 main을 기준으로 저장 시 OOM을 재현하고, 이력과 요약을 유지하면서 저장 메모리를 줄인 결과와 다음 개선 우선순위를 정리했다.

## 환경

- VirtualBox 위 Ubuntu Desktop 24.04 VM: 4 vCPU, 6 GiB, 커널 7.0.0-44, k3s v1.37.3, clocksource `acpi_pm`
- Helm 차트로 DaemonSet 배포
- 단일 VM 결과라 물리 서버로 일반화할 수 없음

## 비교 대상

| 구분 | 커밋 | 내용 |
|---|---|---|
| 수정 전 | `f9f9f89` | 원본 |
| 수정 후 | 이 브랜치 | 소켓 보존, 호스트 cgroupfs 상시 수집, `/readyz`, 수집 상태 표시 |

- BPF 프로그램과 분석 규칙(점수·임계값)은 원본과 동일함

## 장애 실험 (각 2회, 동일 주입)

| 장애 | 수정 전: 감지 / 1위 정답 | 수정 후: 감지 / 1위 정답 | 수정 후 감지 시간 |
|---|---|---|---|
| CPU quota 제한 (250m) | 2/2 / **0/2** (cpu_contention으로 오진) | 2/2 / **2/2** (cgroup_cpu_throttling, weak) | 2.41–4.31 s |
| CLOSE_WAIT 누적 | 2/2 / 2/2 | 2/2 / 2/2 | 6.04–7.06 s |
| TCP 손실 15% | 2/2 / 2/2 | 2/2 / 2/2 | 2.44–3.33 s |
| CPU 경합 | 2/2 / 2/2 | 2/2 / 2/2 | 3.51–3.88 s |
| 무장애 대조 90 s | 캡처 0 | 캡처 0 | - |

- 수정 후 합계: 8/8 감지, 1위 원인 정답 8/8, 번들 검증 8/8 통과
- CPU quota 2회 모두 실제 제한된 Pod의 cgroup 경로를 정확히 지목함
- CPU quota의 확신도는 weak임. 점수를 조정해 높이지 않음

## 소켓 재구성: 같은 번들을 전후 코드로 재생

| 번들 | 키프레임의 ID 없는 소켓 | 수정 전 보존 | 수정 후 보존 | CLOSE_WAIT(키프레임 → 수정 전 → 수정 후) |
|---|---|---|---|---|
| close_wait-1 | 564 | 1 | 564 | 86 → 3 → 88 |
| close_wait-2 | 659 | 1 | 659 | 98 → 2 → 99 |

- procfs 경로의 소켓은 커널 ID(`Sk`)가 0이라 `map[Sk]`에서 한 행으로 덮어써졌음
- 수정 후에는 ID 없는 소켓을 키프레임 관측값으로 보존함
- 이벤트와 연결할 수 없으므로 coverage를 `partial`로 표시함

## Readiness

| 상황 | `/readyz` | Pod Ready |
|---|---|---|
| kmsg 활성화 + 장치 없음 | 503 | False |
| 원래 설정으로 복구 | 200 | True |
| cgroup 경로 오류 | 503 | - |

- 실패 시 `rewind_collection_error{component="kmsg"} 1` 메트릭이 노출됨

## 성능: HTTP 처리량, 수집 OFF/ON 각 3회 중앙값

| 빌드 | OFF req/s | ON req/s | ON p95 |
|---|---|---|---|
| 원본 (재부팅 후 재측정) | 509 | 208 | 92 ms |
| 수정 후 | 585 | 245 | 89 ms |

- 측정 범위가 겹쳐 차이가 있다고 판단할 수 없음
- 이번 변경은 성능 개선을 주장하지 않음
- 상시 수집 비용(처리량 약 −58%)은 이 VM에서 여전히 큼
- 이 VM에서 scheduler 소스만 끄면 처리량이 크게 회복됨. 후속 조사 대상

## 제외한 변경

| 변경 | 제외 이유 |
|---|---|
| cgroup iterator CO-RE 호환 패치 | 커널 7.0에서 로딩은 됐으나 검증 중 원인 미상의 게스트 재부팅이 발생함. 원인을 배제하지 못해 원본 BPF를 유지하고 cgroupfs fallback만 사용 |
| `/dev/kmsg` 마운트 + SYSLOG 권한 | 컨테이너에서 `operation not permitted`. 차트에서는 명시적으로 off로 두고 off 상태를 표시 |
| 확신도 보정 규칙 | 기존 오진 번들 17개를 재분석했을 때 효과 없음 |

## 남은 문제

- 장애 쿨다운 중 주입된 장애는 새 사건으로 남지 않음. 수정 v1의 CLOSE_WAIT 1회에서 관측됨
- 수정 v1의 대조 실험 1회에서 CPU 포화 캡처가 발생함. 최종 빌드 대조에서는 없었음
- 시행 횟수가 적어 일반적인 정확도와 오탐률을 보장하지 않음

## 2차: 코드 리뷰 지적 수정 (같은 날)

| 지적 | 수정 | 확인 |
|---|---|---|
| cgroup 재생성 시 카운터 뺄셈이 uint64로 넘어감 | 경로가 같아도 kernfs id가 바뀌었거나 누적 카운터가 줄었으면 그 cgroup의 델타를 건너뜀 | 수정 전 코드에서 회귀 테스트가 실패함(OOM 1.8×10¹⁹, 스로틀 100%). 수정 후 통과 |
| TCP 재전송 경로에 governor 미적용 | `rw_config`의 패딩 자리에 `tcp_retx_sample_n` 추가, governor 단계 L에서 1/4^L만 기록. `SEEN` 카운터는 샘플링 전이라 트리거·점수는 그대로 | 실제 Pod에서 이벤트 예산을 낮추자 governor 1단계에서 BPF 설정 맵 값이 1 → 4 |
| 런타임에 키프레임을 켤 때 데이터 레이스 | `initKeyframes`가 지역 변수로 만든 뒤 `r.mu` 안에서 게시 | `-race` 테스트: 수정본 5회 통과, 락을 뺀 버전은 `DATA RACE`로 실패 |
| Helm이 hostNetwork + 0.0.0.0으로 조회 API를 인증 없이 노출 | 기본 listen 127.0.0.1(readinessProbe는 `host: 127.0.0.1`), `--read-token-file`과 `auth.existingSecret` 추가 | 실제 Pod: 기본값에서 노드 IP 접근 거부·Ready. 토큰 모드에서 무토큰 401, 조회 토큰 200, 조회 토큰으로 PATCH 401, `/readyz` 200 |
| focus 필터가 커널에만 있고 쓰이지 않음 | 감사 로그가 남는 운영 컨트롤(`focus_tgid`, `focus_cgroup`)로 연결. 다른 워크로드의 증거를 잃는다는 경고를 띄우고, 재시작 후에는 복원하지 않음 | PATCH 후 BPF 설정 맵에 77/4242가 반영되고, 해제 후 0으로 돌아옴 |

- BPF 객체: 같은 VM 툴체인(clang 18.1.3)으로 원본 소스를 재빌드하면 커밋된 `rewind_bpfel.o`와 바이트 단위로 같음. 따라서 객체의 차이는 위 수정분뿐임
- 전체 테스트: `go test -race ./...` 모두 통과(VM, Go 1.22)

### 장애 회귀 (수정 후 이미지, 각 2회)

| 장애 | 감지 / 1위 정답 | 감지 시간 | 1위 판정 |
|---|---|---|---|
| CPU quota 제한 | 2/2 / 2/2 | 4.11–4.19 s | supported ×2 |
| CLOSE_WAIT 누적 | 2/2 / 2/2 | 6.17–6.58 s | supported ×2 |
| TCP 손실 15% | 2/2 / 2/2 | 2.26–2.60 s | supported ×2 |
| CPU 경합 | 2/2 / 2/2 | 3.75–4.53 s | supported, weak |
| 무장애 대조 | 2회 중 1회 캡처 | - | `cpu_psi` 트리거 |

- 대조 실험의 캡처 1건은 PSI 트리거라 이번 변경과 경로가 겹치지 않음. 이 VM에서는 1차 검증에서도 대조 캡처가 간헐적으로 있었음(수정 v1). 오탐률 판단에는 시행 횟수가 부족함
- CPU quota의 1위 판정이 1차(weak)보다 높게 나왔으나, 2회라 cgroup 리셋 수정의 효과라고 단정하지 않음
- 랩 VM은 NAT 포트 포워딩으로 대시보드를 보므로 `service.listen=0.0.0.0`으로 배포함. 차트 기본값은 127.0.0.1

## 3차: 독립 리뷰의 높음 3건 수정

| 지적 | 수정 | 확인 |
|---|---|---|
| H1. throttling 교차검증이 루트·조상 cgroup의 PSI로도 성립 | `cgroup.throttled_cpu_pressure_pct` 추가: 가장 많이 throttled된 cgroup(동률이면 가장 깊은 것) 자신과 하위의 cpu.pressure를 직접 조회. 규칙은 이 값을 쓰고, 이 지표가 없는 이전 번들은 같은 cgroup 또는 하위만 인정. `relatedPath`는 루트를 어떤 cgroup과도 관련 없음으로 판정 | 수정 전 코드에서 회귀 테스트 실패(루트·slice 압력만으로 supported). 실측: 새 지표가 장애 Pod의 컨테이너 scope를 지목(71.7%, 76.2%) |
| H2. 기본 권한에서 파드 소켓 재구성·소켓 지표 불가 | `retransmitting_sockets`를 (netns, 커널 주소)로 식별하고 ID 없는 행은 제외. ID 없는 소켓이 있으면 소켓 지표 detail에 하한값임을 표시. 차트에 `podNetnsIterator` 옵션(SYS_ADMIN·SYS_PTRACE, AppArmor unconfined) 추가 | 옵션 켬: setns 7/7, CLOSE_WAIT 재구성 untracked 0·coverage complete, TCP 손실에서 `retransmitting_sockets` 0 → 16(원격지 지목). capability만 추가하면 containerd 기본 AppArmor 프로필이 `/proc/<pid>/ns/net` 접근을 거부함(커널 audit 로그) |
| H3. README·docs 주장과 최신 근거 불일치 | README 오버헤드 표에 VM 처리량 −58%, 헤드라인 문구 수정, 재구성 98.6%의 적용 범위, 클러스터 검증 범위. limitations·design의 오래된 문장 수정 | - |

### 장애 회귀 (기본 권한, 각 2회)

| 장애 | 감지 / 1위 정답 | 감지 시간 | 1위 판정 |
|---|---|---|---|
| CPU quota 제한 | 2/2 / 2/2 | 4.55–5.00 s | supported ×2 |
| CLOSE_WAIT 누적 | 2/2 / 2/2 | 6.47–6.74 s | supported ×2 |
| TCP 손실 15% | 2/2 / 2/2 | 2.51–3.62 s | supported ×2 |
| CPU 경합 | 2/2 / 2/2 | 2.44–3.98 s | weak, supported |
| 무장애 대조 | 캡처 0 | - | - |

- 번들 검증 8/8 통과. 기본 권한에서 소켓 지표 detail에 "ID 없는 소켓 415/795개, 하한값"이 표시됨

## 4차: 독립 리뷰의 중간 9건·낮음 7건

| 지적 | 수정 | 확인 |
|---|---|---|
| M1 governor가 tcp_state까지 줄임 | TCP 상태 전이는 governor 레벨 4까지 그대로 두고, 그 위에서만 줄임(`TCPProtectLevels`) | 단위 테스트 |
| M2 새 프로세스 RSS 전체를 증가로 셈 | 기준 구간에서 처음 보인 시점부터 측정, 트리거 때만 보인 프로세스 제외 | 수정 전 코드: 롤아웃한 900 MB 프로세스가 1위(실패) |
| M3 /proc/stat·softnet·UDP·디스크 언더플로 | 역행 카운터는 0, busy는 idle+iowait 합계로 계산, softnet은 CPU 수가 같을 때만 | 수정 전 코드: iowait 4.2e18 % (실패) |
| M4 throttled %에 period 하한 없음 | CFS period 5개 이상일 때만 계산 | 수정 전 코드: 1/1 period = 100 % (실패) |
| M5 readiness 의미 | 제어 루프·키프레임 신선도 검사, 키프레임 off는 ready+표시, 트리거 전용 컴포넌트 실패는 degraded만, `/livez` + livenessProbe | 실측 아래 |
| M6 loopback 신뢰·DNS rebinding | Host 헤더 허용 목록(IP·localhost·`--allow-host`), 차트가 제어 토큰을 생성해 기본으로 요구 | 실측: 외부 Host 403, 토큰 없는 PATCH·trigger·reanalyze 401, 토큰 PATCH 200 |
| M7 reanalyze 무인증·캐시 무제한 | reanalyze에 변경 가드와 동시 1개 제한, 캐시 상태 4개·전체 32개, 차트 `GOMEMLIMIT` | 단위 테스트 |
| M8 5.8+ 주장 | 5.11 미만에서는 block insert/issue hook을 실패로 보고, gendisk를 CO-RE fallback(`q->disk`/`rq->rq_disk`)으로 읽음, README에 검증 커널 명시 | 커널 7.0 로드·attach 8/8. 5.x 커널은 미검증 |
| M9 기준선 래칫 | clear 수준 위의 값은 기준선 +2 %까지만 학습 | 수정 전 코드: 임계값 28.8 → 96.5로 따라 올라 영영 미발동(실패) |
| L1 선점 태스크 | `preempt`면 runnable로 처리 | BPF 재생성 |
| L2 focus가 leaf만 비교 | 조상 cgroup까지 비교(최대 16단계) | 실측: Pod slice 지정 시 sched 177건 통과(수정 전 0건), 없는 id는 전부 걸러짐 |
| L3 트리거 키프레임 고루틴 | 종료 시 기다린 뒤 수집기를 닫음 | 코드 |
| L4 read token + scrape 어노테이션 | 토큰을 쓰면 어노테이션 생략 | `helm lint` |
| L5 권한 | console.md에 "사실상 root" 명시 | - |
| L6 Baseline 주석 | 실제 동작대로 수정 | - |
| L7 증거의 양 | README에 "정확도 주장이 아님" 명시 | - |

배포 검증에서 찾아 고친 것 두 가지:
- 커널 6.15+에서 `kernfs_node.parent`가 `__parent`로 바뀌어 새 focus 코드가 검증기에서 거부됨(에이전트 CrashLoop). 두 이름을 CO-RE로 처리.
- readiness가 시계를 먼저 읽고 수집 결과를 나중에 읽어, 그 사이 저장된 키프레임을 "없음"으로 판정(실행 중 2분에 7회 503, 회귀 스크립트 시간 초과). 수정 후 2분간 0회.

### 장애 회귀 (차트 기본값: 생성된 제어 토큰, 각 2회)

| 장애 | 감지 / 1위 정답 | 감지 시간 | 1위 판정 |
|---|---|---|---|
| CPU quota 제한 | 2/2 / 2/2 | 4.21–4.57 s | supported ×2 |
| CLOSE_WAIT 누적 | 2/2 / 2/2 | 5.36–6.51 s | supported ×2 |
| TCP 손실 15% | 2/2 / 2/2 | 2.34–2.62 s | supported ×2 |
| CPU 경합 | 2/2 / 2/2 | 3.88–4.44 s | supported ×2 |
| 무장애 대조 | 캡처 0 | - | - |

번들 검증 8/8 통과. 3차와 비교해 감지·판정은 같고(CPU 경합은 weak 1회 → supported 2회), 회귀는 없음.
