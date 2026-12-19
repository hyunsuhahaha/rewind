# Raw seal: 장애 시점에는 봉인만, 해석은 나중에 (실험 N, 2026-12-19)

## 문제

- 캡처가 끝나면 `bundle.Write`가 같은 노드에서 바로 번들 전체를 만듦
  - 104B 바이너리 레코드 → JSON 줄(wall 시각 변환) → gzip → 파일마다 fsync
  - 키프레임 델타를 여러 번 재생(인코딩·요약·소켓 재구성)
  - 방금 쓴 gz를 다시 읽어 조사 엔진(`analysis.Dir`) 실행
- 캡처는 30초로 끝나지만 장애는 대개 계속되는 중 → 관측자가 포화된 노드에 CPU·메모리·디스크 부하를 얹음
- 레포 안의 근거: 실험 D의 persist 중 RSS 피크 96 MB(평상시 23–43 MB), 스트리밍 수정 전 persist OOM 272 MB(`streaming-export-validation.md`)
- 선례: 크래시 시점에는 최소한만 쓰고 변환·심볼화는 나중에(Crashpad 중간 덤프, kdump + `crash`), 런타임에는 바이너리, 포맷팅은 오프라인(NanoLog)

## 변경

| 단계 | 언제 | 하는 일 |
|---|---|---|
| Seal (`bundle.Seal`) | 캡처 종료 직후, 노드 위 | 메모리에 있는 그대로 파일 1개로: frozen chunk의 레코드 바이트, 키프레임 창의 압축 엔트리(기준 테이블 1장 + 행 델타, 재생 없음), 메타데이터(1초 샘플·clock 쌍·정책·유실 카운터) JSON. fsync 1회, rename 1회. 레코드 단위 작업 없음 |
| Materialize (`bundle.Materialize`) | 나중에 | seal을 검증(sha256)하고 `Input`을 복원한 뒤 **기존 `bundle.Write`를 그대로 호출**(분석 포함). 성공하면 seal 삭제 |

Materialize 시점(셋 중 먼저 오는 것):
- 백그라운드: recorder가 Normal 상태로 `--materialize-quiet`(기본 60 s) 유지된 뒤 1건씩. `--materialize-low-priority`(기본 켬)면 nice 19 + idle I/O class 전용 스레드
- 온디맨드: API가 아직 seal인 incident를 열 때(`/api/incidents/{id}` 등)
- 다른 머신: `.rwseal` 파일을 옮긴 뒤 `rewind materialize --bundle-dir DIR`

파일 형식(`sealed-incident-<id>.rwseal`): `RWSEAL01` | flags(bit0 = DEFLATE) | 섹션들 {kind u8, len u64, bytes} | `RWSEALEND` + sha256. 섹션: meta JSON, pre 레코드, post 레코드, 키프레임 창(gob).

동작 세부:
- 목록(`/api/incidents`, `bundle.List`)에 `status: "sealed"`로 보임. 전역 상한 정리(prune)에서 seal은 완성 번들과 같은 순위(미완성 번들이 먼저 정리됨)
- 봉인 후 cooldown 중 들어온 관련 신호는 `<seal>.late-signals.jsonl`에 쌓였다가 materialize 때 번들의 `late-signals.jsonl`로 옮겨짐
- 디스크 여유 점검은 seal 크기(레코드 바이트 + 1 MiB) 기준. 부족하면 기존과 같이 저장 포기(`skipped_low_disk`)
- 봉인 도중 크래시한 임시 파일(`.tmp-sealed-incident-*`)은 trailer가 없어 검증 불가 → 다음 시작 때 삭제
- materialize 실패(손상 등) 시 seal은 남겨 둠(재시도 가능)
- manifest에 `seal` 필드 추가: `sealed_at`, `seal_bytes`, `compressed`, `materialized_at`. `created_at`은 봉인 시각
- 플래그: `--seal`(기본 켬), `--seal-compress`(기본 끔), `--materialize-quiet 60s`, `--materialize-low-priority`. `--seal=false`면 기존 경로 그대로

## 동등성

- 단위 테스트 `TestSealMaterializeIdenticalToWrite`: 같은 입력에서 `Write` 결과와 `Seal → Materialize` 결과의 모든 파일이 바이트 단위로 같음(압축 유무 둘 다). manifest는 `created_at`·`seal` 제외 동일. 빈 슬라이스(`[]`)와 nil(`null`) 구분, 정책 JSON 필드 순서까지 확인
- 벤치마크 입력(8+8 MiB)에서 직접 비교: 이벤트·키프레임·메트릭·요약 파일 동일. `analysis.json`은 `generated_at`과 동점 기여자 표시 순서만 다름 — `Write`를 두 번 돌려도 똑같이 생기는 차이(기존 `topOf`의 map 순회 순서, `streaming-export-validation.md`에 기록된 이슈)
- 손상(바이트 1개 뒤집기, trailer 잘림) 시 `ErrSealCorrupt`, seal 유지. 동시 materialize 4회 → 번들 1개

## 측정

- 도구: `cmd/sealbench`(모드마다 별도 프로세스), 스크립트 `experiments/n_raw_seal.sh`, 집계 `experiments/n_summarize.py`, 원본 `results/n_raw_seal/`
- 환경: WSL2 Ubuntu, 커널 6.18.33.2, 12 vCPU, 로컬 ext4. 5회 × 실행 순서 2가지(write 먼저 / seal 먼저) = 모드당 10회
- 입력(SYNTHETIC, 고정 시드): 이벤트 버퍼 둘 다 가득(32 MiB pre + 32 MiB post = 645,276개, sched 70% / block 20% / tcp 10%), 키프레임 창 90장(프로세스 2,000 · 소켓 3,000, 프레임당 약 3% 행 변경), 1초 샘플 161개
- CPU: `getrusage` user+sys(GC 포함). 메모리: Go 힙 피크(1 ms 샘플, 기준선 대비), RSS 피크(`clear_refs` 후 VmHWM, 입력 자체 포함)
- CPU 포화 조건: 측정 내내 busy loop 12개(= vCPU 수)

값은 중앙값 [최소–최대].

**유휴**

| 모드 | wall s | CPU s | 힙 피크 MB | RSS 피크 MB | write() MB | 파일 |
|---|---|---|---|---|---|---|
| 기존 `Write` (분석 포함) | 3.848 [3.595–4.376] | 4.256 [3.994–4.821] | 104.2 | 187.9 | 32.8 | 8 |
| **seal** | **0.095** [0.090–0.117] | **0.101** [0.096–0.124] | **9.7** | 86.2 | 64.0 | 1 |
| seal + DEFLATE | 0.343 [0.331–0.548] | 0.362 [0.350–0.589] | 10.4 | 86.5 | 19.9 | 1 |
| materialize (seal → 번들) | 3.871 [3.759–5.500] | 4.484 [4.366–6.328] | 172.5 | 185.4 | 32.8 | 8 |
| materialize (DEFLATE seal → 번들) | 4.252 [4.094–5.312] | 4.895 [4.729–6.140] | 223.4 | 230.9 | 32.8 | 8 |

**CPU 포화 (busy loop 12개)**

| 모드 | wall s | CPU s | 힙 피크 MB | write() MB |
|---|---|---|---|---|
| 기존 `Write` | 16.204 [14.890–19.554] | 13.239 [12.615–16.997] | 105.8 | 32.8 |
| **seal** | **0.331** [0.212–0.464] | **0.260** [0.188–0.395] | **9.7** | 64.0 |
| seal + DEFLATE | 1.231 [0.721–1.455] | 0.999 [0.738–1.384] | 10.4 | 19.9 |
| materialize (seal) | 17.614 [15.151–21.186] | 14.143 [11.860–16.699] | 176.3 | 32.8 |

장애 시점(노드 위, 캡처 직후) 비용, 기존 대비:

| | 유휴 | CPU 포화 |
|---|---|---|
| seal: CPU | 1/42 | 1/51 |
| seal: wall | 1/41 | 1/49 |
| seal: 힙 피크 | 1/11 | 1/11 |
| seal + DEFLATE: CPU | 1/12 | 1/13 |

- 포화 상태에서 기존 경로는 wall 16 s(유휴의 4배) 동안 CPU 13 s를 경쟁 상대로부터 가져감. seal은 0.33 s
- RSS 피크(86 MB)는 대부분 입력 자체(이벤트 64 MiB를 메모리에 들고 있음): seal이 더하는 것은 힙 약 10 MB

## 대가와 한계

- **디스크 바이트**: 압축 없는 seal은 64 MiB를 씀(기존 32.8 MB의 약 2배). 디스크 포화 장애에서는 `--seal-compress`(19.9 MB, 기존보다 적음, CPU는 여전히 1/12)가 나음. 장애 유형에 따라 고르는 것은 [dynamic-seal.md](dynamic-seal.md)(기본값 auto: 디스크 포화 중엔 메모리 보관)
- **materialize 메모리**: seal 파일 전체를 읽어 복원하므로 힙 피크가 기존 `Write`보다 큼(172 vs 104 MB, DEFLATE면 223 MB). 조용할 때·다른 머신에서 실행되는 전제지만, 메모리 제한이 빡빡한 DaemonSet(256 MiB)에서는 DEFLATE seal의 노드 위 materialize가 한도에 가까움 → 섹션 스트리밍·mmap으로 줄일 여지
- **총량은 그대로**: materialize 비용은 기존 `Write`와 같음(같은 함수). 바뀐 것은 언제·어디서 하느냐
- **증거가 사람에게 보이는 시점**: 백그라운드 materialize 전까지 대시보드 목록에는 `sealed`로만 보이고 원인 후보가 없음. 열면 그 자리에서 materialize(이번 입력 기준 약 4 s)
- **노드 소실**: seal도 노드 디스크에 있음. 다만 파일 1개의 원시 바이트라 외부 전송이 기존 번들보다 단순해짐(미구현)
- 측정은 WSL2 한 호스트, 합성 입력. 실제 장애 주입 중 에이전트(recorder 경로 전체)에서 다시 재야 함. recorder 통합 경로(`endCapture` → seal → 백그라운드 materialize)는 단위 테스트가 없고 실커널 검증 전
