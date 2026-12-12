# REWIND — Adaptive Infrastructure Flight Recorder

장애 전후의 커널 이벤트를 **제한된 리소스로 계속 기록**하다가, 장애가 감지되면 그 시점 앞뒤의 증거를 **자동으로 묶어 보존**하는 Linux 노드용 블랙박스.

모니터링 대시보드가 "지금 상태"를 보여준다면, REWIND는 장애가 끝난 뒤 **"그때 커널 안에서 무슨 일이 있었는지"**를 증거로 재구성한다.

- eBPF(CO-RE, `tp_btf`)로 CPU run-queue latency, block request latency, TCP 재전송·상태 전이를 측정
- 평소에는 커널 안에서 집계하고 이상치만 전송(Normal Mode). 장애 시에는 해당 유형만 정밀 관측(Incident Mode)
- 고정 64 MiB chunk 풀 기반 Rolling Buffer. Snapshot은 복사 없이 소유권 이전
- PSI·지연·재전송을 기준선 상대 임계값으로 감지(연속 윈도, 히스테리시스, cooldown)
- Incident Bundle(JSONL.gz + manifest + checksum), atomic rename, 디스크 상한과 보존 정책
- 규칙 기반 조사 엔진: 원인 후보, 지지·반대 증거, fact/inference 구분, 근거가 없으면 Unknown
- 유실·필터·샘플링·ageing을 구분한 Prometheus 자기 관측 지표
- React 조사 대시보드(Timeline → 원본 이벤트 → 프로세스 식별자 추적, 번들 검증과 export)

문서: [설계와 트레이드오프](docs/design.md) · [관측 한계](docs/limitations.md) · [실험·벤치마크 결과](docs/results.md) · [관찰자 효과 최적화 (전/후 데이터)](docs/optimization.md)

## 요구사항
- Linux 커널 5.8+ (BTF, `CONFIG_DEBUG_INFO_BTF=y`), cgroup v2, PSI (`/proc/pressure`). 검증 환경은 6.6
- root (또는 `CAP_BPF`+`CAP_PERFMON`)
- 빌드: Go 1.22+, clang/llvm 14+, `libbpf-dev`, bpftool, Node 18+ (대시보드)

## 빌드
```bash
make vmlinux      # bpftool로 bpf/vmlinux.h 생성
make generate     # bpf2go: eBPF 컴파일 + Go 바인딩
make web          # 대시보드 빌드 → 바이너리에 embed
make build        # bin/rewind, bin/rwbench
make test
```

## 사용
```bash
sudo ./bin/rewind check                       # 커널 기능 점검 (먼저 실행)
sudo ./bin/rewind agent --bundle-dir /var/lib/rewind/bundles
# → http://127.0.0.1:9090  대시보드 / API / /metrics
curl -XPOST 127.0.0.1:9090/api/trigger -d '{"note":"manual"}'   # 수동 trigger

./bin/rewind serve   --bundle-dir results/bundles   # 루트 없이 번들만 조회 (:9091)
./bin/rewind analyze results/bundles/incident-<id>  # 분석 재실행
./bin/rewind verify  results/bundles/incident-<id>  # checksum과 원본/집계 일치 검증
```
주요 플래그: `--ringbuf-mb 8 --pre-mb 32 --post-mb 32 --retention 120s --capture 30s --cooldown 60s --max-total-mb 1024 --max-incident-mb 128 --min-free-mb 1024 --policy policy.json`. 기본 정책은 `rewind agent --print-policy`로 볼 수 있다.

## 실험과 벤치마크
```bash
sudo bash experiments/a_cpu_contention.sh    # stress-ng CPU 경합
sudo bash experiments/b_disk_saturation.sh   # fio, 전용 테스트 파일
sudo bash experiments/c_tcp_loss.sh          # 격리된 netns/veth + tc netem
sudo bash experiments/d_observer_overload.sh # 관측기 과부하
sudo bash bench/run.sh                       # 4개 조건 × 5회 반복
```
모든 실험은 격리된 리소스만 쓰고, 시간 제한과 trap 기반 cleanup이 있다. 정답 데이터(`ground_truth*.json`)는 결과 채점에만 쓰이고, 분석 엔진의 입력이 되지 않는다.

## API
| | |
|---|---|
| `GET /api/status` | 상태 머신, 버퍼, governor, 최근 sample |
| `POST /api/trigger` | 수동 trigger (`{"note": "..."}`) |
| `GET /api/incidents` | incident 목록 |
| `GET /api/incidents/{id}` | manifest, analysis, metrics, capture-stats, late signals |
| `GET /api/incidents/{id}/timeline?bucket_ms=` | 원본 이벤트 기반 시간 버킷 |
| `GET /api/incidents/{id}/events?phase&type&pid&from&to&sort&offset&limit` | 원본 이벤트 조회 |
| `GET /api/incidents/{id}/events/{phase}/{seq}` | 단일 이벤트와 같은 프로세스 식별자의 관련 증거 |
| `GET /api/incidents/{id}/verify` | 번들 검증 |
| `POST /api/incidents/{id}/reanalyze` | 분석 재실행 (번들은 수정하지 않음) |
| `GET /api/incidents/{id}/export` | tar.gz export |
| `GET /metrics` | Prometheus (`rewind_*`) |

## 범위
MVP는 단일 노드다. Kubernetes DaemonSet/Helm, Terraform, Argo CD, Alertmanager 연동은 다음 단계다(docs/results.md "다음 단계"). LLM 진단, payload 수집, 자동 복구, 멀티 클러스터 순서 보장은 범위에 넣지 않는다.
