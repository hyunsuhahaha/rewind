# Dynamic seal: 장애 중 부족한 자원은 관측자가 쓰지 않음 (2026-12-19)

[raw-seal.md](raw-seal.md)로 장애 직후 노드 비용은 CPU 1/42, 힙 1/11이 됐고 남은 비용은 디스크 쓰기(64 MiB, 압축 시 19.9 MB)뿐이다. 이 디스크 쓰기를 장애 유형에 따라 피한다. 근거는 [research/poc-prior-art.md](research/poc-prior-art.md)의 B(자원 직교 관측): 장애 중 관측자가 포화된 자원을 더 쓰지 않는다는 계약.

## 규칙

캡처가 끝나는 순간 sampler의 마지막 1초 샘플로 판단한다. 트리거 이름(`cpu_saturation` 등)이 아니라 실제로 측정한 압력을 본다. CPU 트리거가 걸렸어도 디스크가 함께 포화됐을 수 있기 때문이다.

| 측정된 상태 | 봉인 | 이유 |
|---|---|---|
| 메모리 압박 + 디스크 포화 | 압축 seal, 즉시 | 버퍼(최대 64 MiB)를 빨리 풀고, 디스크에는 적게 씀 |
| 메모리 압박 | raw seal, 즉시 | 버퍼를 가장 빨리 풂 |
| 디스크 포화 | **메모리에 보관, 디스크 쓰기 0**. 디스크가 조용해지면 raw seal, `--seal-hold-max`(기본 120 s)가 지나면 압축 seal | 포화된 디스크에 쓰지 않음 |
| CPU 포화 / 그 외 | raw seal, 즉시 | CPU를 가장 적게 씀(0.1 s) |

판정 기준(`SealThresholds`, 기본값):
- 디스크 포화: I/O PSI some ≥ 20% 또는 디스크 util ≥ 0.9 또는 평균 큐 ≥ 8. util·큐는 PSI에 안 잡히는 비동기 I/O(libaio, io_uring) 포화를 잡기 위함(design.md 2.7과 같은 이유)
- 메모리 압박: memory PSI some ≥ 10%
- 디스크가 조용해짐: I/O PSI, util, 큐가 모두 임계값의 절반 미만인 샘플이 3개 연속
- 읽기에 실패한 PSI 신호(`invalid_signals`)는 판단에 쓰지 않음. 샘플이 없으면 raw seal

## 기록

결정은 숨기지 않는다.
- manifest `seal`: `mode`(raw | compress), `reason`(측정값 포함), `held_seconds`
- `/api/status`의 incident 기록: `seal_mode`, `seal_reason`, `seal_held_seconds`
- 보관 시작은 로그 `seal held`

## 플래그

- `--seal-mode auto|raw|compress` (기본 auto). `--seal-compress`는 `--seal-mode=compress`와 같음
- `--seal-hold-max 120s`. 0이면 보관하지 않고, 디스크가 포화됐을 때 압축 seal로 씀

## 대가

- **보관 중 노드가 죽으면 증거도 사라진다.** 그래서 상한 시간을 두고, 에이전트가 종료될 때는 즉시 압축 seal로 쓴다
- 보관 중에는 recorder가 Persisting 상태라서 새 트리거는 별도 incident가 아니라 관련 신호(late signal)로 기록된다. 기존 persist 중 동작과 같고, 그 시간이 최대 `--seal-hold-max`만큼 길어진다
- 보관 중에는 frozen chunk를 계속 들고 있으므로 다음 장애의 pre 이력에 쓸 버퍼가 줄어든다(reserve 4 chunk)

## 검증

- 단위 테스트: `TestPlanSeal`(12가지 압력 조합), `TestHoldUntilCalm`(조용해지면 raw, 깜빡이면 상한에서 압축, 종료 시 즉시 압축), `TestSealDecisionReachesManifest`
- **미측정**: 실제 장애 주입 중 에이전트에서 잰 값. 계획:
  - 장애: CPU 포화(stress-ng), 디스크 쓰기 포화(fio randwrite), 메모리 압박(memory.high), CPU+디스크
  - 비교: 기존 즉시 번들 / 고정 raw seal / dynamic seal
  - 지표: 장애 구간 동안 관측자가 포화 자원을 추가로 쓴 양(디스크 장애면 관측자 쓰기 바이트·fsync 수, CPU 장애면 관측자 CPU 초), 같은 구간 앱 p99 지연(관측자 끔 대비), 번들 완성 여부와 원인 후보 정답 여부
  - 목표: 디스크 장애 중 관측자 디스크 쓰기 0바이트
