# 부품은 이미 있다, REWIND는 조합으로 승부한다

세 방향 모두 개별 기법은 이미 발표됐다. 하지만 **eBPF 노드 플라이트 레코더라는 자리에서 그 기법들을 결합하고, 결과를 정량화한 사례는 찾지 못했다.** 그래서 REWIND의 신규성은 "개념"에서 나오지 않는다. "적용 위치와 측정 계약"에서 나온다. (A) 가치·놀람 기반 퇴출과 예측 잔차 부호화는 Sifter(손실=놀람), Time Machine(콘텐츠 기반 컷오프로 약 32배 보존 연장), Mint(공통/가변 분리로 저장 2.7%), Sprintz(0 잔차 블록 RLE)로 이미 각 부품이 존재한다. 그러나 고정 메모리 상시 커널 이벤트 링 안에서 놀람 순서로 퇴출하고 "늦은 트리거에서도 원인이 남는가"를 측정한 사례는 없다. (B) 관측자가 장애를 키운 사례는 OpenAI 2024년 12월 사고와 Cloudflare 2025년 11월 사고 두 건이 1차 사후분석으로 확인된다. 그런데 "포화된 자원을 관측자가 ε 이하로만 쓴다"는 자원 직교 계약과 그 측정은 어디에서도 찾지 못했다. (C) Hindsight(NSDI'23)는 요청 경로를 따라 노드 버퍼를 소급 수집하는 메커니즘을 이미 증명했다. 동시에 커널·하위 계층 데이터 통합을 스스로 "열린 연구 문제"라고 적었다. 그 빈자리가 바로 C다. 정리하면 세 방향 모두 **"부분적 신규(조합·측정 신규)"** 판정이다. PoC는 Hindsight식 "이벤트 지평(event horizon)·트리거 지연 대비 일관성" 곡선을 공통 척도로 삼아야 한다. 동시에 각 방향이 넘어야 할 가장 강한 비학습 기준선을 같은 메모리·같은 CPU 예산에 함께 세워야 한다. 아래 근거는 2026년 12월 기준 연구 노트에서 출처 URL이 확인된 내용만 사용했다. "찾지 못했다"는 "없음이 증명됐다"가 아니다.

## 세 방향은 모두 Hindsight를 기준점으로 공유한다

REWIND의 현재 설계는 120초/32 MiB FIFO 링, 104바이트 sched/block/tcp 레코드, 행 델타 키프레임, 트리거 시 동결로 이루어져 있다. 이 구조는 Hindsight의 "대시캠" 설계를 노드 커널 계층으로 옮긴 것과 같다. Hindsight는 모든 요청을 노드별 공유 메모리 풀(기본 1 GB, 32 kB 버퍼)에 상시 기록하고, 트리거가 발화했을 때만 수집한다. 오버헤드는 **트레이스포인트당 약 8 ns, 100% 요청 추적 시 처리량 영향 3.5% 미만**이다. 엣지 케이스는 99~100% 포착했고, 같은 조건의 비동기 테일 샘플링은 3k r/s에서 28%에 그쳤다 ([Hindsight, arXiv 2202.05769](https://ar5iv.labs.arxiv.org/html/2202.05769)). 그래서 세 방향 각각에서 Hindsight는 넘어야 할 기준선이자 비어 있는 칸을 보여 주는 지도 역할을 한다. A 관점에서 Hindsight의 퇴출은 "트리거되지 않은 트레이스 중 LRU"다. 가치 기반이 아니라 나이 기반이다. B 관점에서 Hindsight는 정상 상태 오버헤드만 평가한다. 호스트가 포화된 상황에서 트리거 경로가 치르는 비용은 다루지 않는다. C 관점에서 Hindsight 논문 §7.2는 교차 계층 통합을 "열린 연구 문제"이자 "진행 중인 작업"이라고 명시한다 ([arXiv](https://arxiv.org/pdf/2202.05769)).

Hindsight가 남긴 가장 중요한 실험 언어는 **이벤트 지평**이다. 1 GB 풀의 지평은 약 1분이었다. 하지만 330 MB/s 부하에서는 5.2초로 줄었다. 10 MB 풀은 트리거가 500 ms 늦으면 일관성이 58%, 600 ms 늦으면 20% 미만으로 무너졌다. 100 MB 풀은 3초 지연까지 90% 이상을 유지했지만 6.4초에서 20% 아래로 떨어졌다. 또 전역 지평은 경로상 가장 짧은 노드의 지평과 같다 ([arXiv](https://ar5iv.labs.arxiv.org/html/2202.05769)). 이 숫자가 REWIND에 주는 교훈은 분명하다. 보존 기간은 설정값이 아니라 부하의 함수다. sched_switch처럼 장애 중에 빈도가 폭증하는 이벤트를 담는 링이라면 지평은 정확히 장애 순간에 가장 짧아진다. 그래서 세 방향의 PoC는 모두 "고정 메모리에서 몇 초를 보존하는가"가 아니라 **"트리거가 X초 늦었을 때 원인 증거가 몇 % 남는가"**를 헤드라인 곡선으로 보고해야 한다.

## A: 가치 기반 퇴출은 Time Machine의 32배를 넘어야 의미가 있다

### 놀람을 값으로 쓰는 아이디어는 2018~2019년에 이미 나왔다

"나이가 아니라 정보 가치로 보존 여부를 정한다"는 발상 자체는 새롭지 않다. Sifter(SoCC'19)는 경로 모델의 **예측 손실을 놀람 척도로 삼아** 최근 k개 트레이스와 비교해 샘플링 확률을 매긴다. 모델은 샘플링 여부와 상관없이 모든 트레이스로 갱신해서 편향을 막는다 ([MSR](https://www.microsoft.com/en-us/research/?p=920223), [Sifter 해설](https://jivimberg.github.io/blog/2021/07/28/sifter-scalable-sampling-for-distributed-traces/)). 그 전신인 가중 샘플링 연구는 2018년에 발표됐다 ([MSR](https://www.microsoft.com/en-us/research/?p=920196)). Mint(ASPLOS'25)는 "보존/폐기" 이분법을 버렸다. 공통 패턴은 모든 요청에 대해 집계하고, 가변 파라미터만 걸러낸다. 그 결과 **모든 요청을 포착하면서 저장은 평균 2.7%, 네트워크는 4.2%로** 줄였다 ([arXiv 2411.04605](https://arxiv.org/html/2411.04605v1)). 감시 영상 분야에서는 중요도 점수로 롤오버 덮어쓰기를 대체하는 특허(US7760230B2)가 이미 존재한다 ([Google Patents](https://patents.google.com/patent/US7760230)). 반면 운영 시스템은 여전히 나이 기반이다. OTel Collector `tail_sampling`은 넘치면 오래된 트레이스부터 퇴출한다 ([Grafana Alloy docs](https://grafana.com/docs/alloy/latest/reference/components/otelcol.processor.tail_sampling/)). Go 1.25 FlightRecorder도 `MinAge`/`MaxBytes`만으로 창을 정한다 ([Go source](https://go.dev/src/runtime/trace/flightrecorder.go)).

가장 직접적인 선례이자 A가 반드시 이겨야 할 상대는 **Time Machine**이다. 연결당 앞 N바이트만 저장하는 단순한 콘텐츠 인지 컷오프로 꼬리가 두꺼운 분포를 활용했다. LBNL 시뮬레이션에서 20 KB 컷오프로 4일 보존에 68 GB가 들었는데, 이는 벌크 기록 3시간(64 GB)과 비슷한 용량이다. 같은 공간에서 **약 32배 긴 보존**을 얻은 셈이다 ([IMC'05](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html)). 후속 버전은 NIDS 경보에 따라 해당 연결의 컷오프를 해제하고 호스트를 별도 저장 클래스로 옮겼다. 스캐너 소음이 경보 보존을 잠식하지 않도록 "scanners" 클래스를 따로 두기도 했다 ([SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)). 다만 32배는 네트워크 바이트의 극단적 꼬리(연결의 12~15%가 바이트의 87~99.86%) 덕분이다. 엔터티별 sched/block/tcp 이벤트에서도 같은 배수가 나온다고 가정할 근거는 없다.

### 위험은 이미 문서화돼 있다: 기준선 상실, 낮게 매겨진 이상, 잘린 원인

선행연구는 A의 실패 양식도 이미 보여 준다. 2025년 연구에 따르면 Sifter·Perch·TraceMesh 같은 편향 샘플러는 비정상 트레이스를 80% 넘게 덮는다. 그 대가로 **정상 트레이스는 1% 미만만 남겨** 비교 진단의 기준선이 사라진다 ([arXiv 2509.13852](https://arxiv.org/pdf/2509.13852)). 손실 기반 확률이 이상 트레이스에 오히려 낮은 값을 줄 수 있다는 지적도 있다 ([SampleHST](https://arxiv.org/pdf/2210.04595)). Time Machine은 트로이목마 다운로드를 15 KB에서 잘라 버렸다. 그래서 LBNL 운영자는 벌크 기록을 병행해야 했다 ([SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)). REWIND에 이 교훈을 옮기면 이렇다. "정상처럼 보이는 이벤트의 비율 변화"로만 드러나는 서서히 타는(slow-burn) 장애, 예컨대 메모리 누수나 cgroup 스로틀링이 점점 심해지는 경우에서 놀람 퇴출이 원인을 먼저 지울 수 있다. 따라서 무작위 저장소(reservoir) 예약과 클래스별 쿼터는 선택 사항이 아니라 설계 요건이다.

### 예측 잔차 부호화: "정상 구간 ≈ 0 바이트"의 템플릿은 Sprintz다

A의 압축 측면에서는 수치 시계열의 예측·잔차 부호화가 이미 성숙했다. Gorilla는 delta-of-delta와 XOR로 **포인트당 1.37바이트(약 12배)**를 달성했다 ([Crossref](https://api.crossref.org/works/10.14778%2F2824032.2824078), [Facebook Beringei](https://engineering.fb.com/2017/02/03/core-data/beringei-a-high-performance-time-series-storage-engine/)). Sprintz는 예측기 → zigzag → 블록별 비트 패킹 → **전부 0인 블록의 런렝스 부호화** 파이프라인을 1 KB 미만 메모리로 돌린다. 단일 코어 기준 압축은 약 200~600 MB/s, 압축 해제는 3 GB/s 이상이다 ([ar5iv 1808.02515](https://ar5iv.arxiv.org/html/1808.02515)). "0 잔차 블록 = 카운터 하나"라는 이 경로는 "정상 구간은 거의 0 바이트"라는 A의 목표를 문자 그대로 구현한 것이다. ModelarDB+는 오차 한계 안에서 세그먼트를 모델 파라미터로 저장하는 방식으로 최대 113배 압축을 보고했다 ([arXiv 1903.10269](https://arxiv.org/pdf/1903.10269)). LFZip은 디코더 동기화를 위해 재구성된 값 위에서 예측하는 오차 한계형 손실 모드를 보였다 ([arXiv 1911.00208](https://arxiv.org/pdf/1911.00208)). 로그·트레이스 쪽에서는 "템플릿 = 예측, 변수 = 잔차" 구조가 지배적이다. CLP는 평균 32.2배(gzip 16.4배)를 냈고 Uber에서는 169배를 냈다 ([OSDI'21 slides](https://usenix.org/system/files/osdi21_slides_rodrigues.pdf), [Uber blog](https://www.uber.com/blog/reducing-logging-cost-by-two-orders-of-magnitude-using-clp)). Perfetto는 sched_switch/sched_waking 전용으로 열 단위 packed varint와 comm 문자열 인터닝을 쓴다 ([compact_sched.h](https://flutter.googlesource.com/third_party/perfetto/+/d06bef7807a8b90de9bce77132e188f68459a714/src/traced/probes/ftrace/compact_sched.h)).

REWIND에 바로 쓸 수 있는 결론은 세 가지다. 첫째, REWIND 레코드는 대부분 정수다(pid, tid, cpu, ns 타임스탬프, 바이트 수, 상태 코드). 그래서 Gorilla/Elf/ALP의 부동소수 XOR 기법보다 **정수 delta + zigzag + 비트 패킹** 계열이 맞는다. 둘째, 104바이트 고정 레코드는 이벤트 유형마다 템플릿이 정적으로 알려져 있다. 따라서 학습 모델을 붙이기 전에 Perfetto식 열 단위 varint/delta가 먼저 넘어야 할 무학습 기준선이다. 셋째, CPU 예산은 충분하다. 0.05 코어는 초당 50 ms다. 100k 이벤트/s면 이벤트당 500 ns, 1M 이벤트/s면 50 ns가 주어진다. Sprintz급 처리량으로 104바이트를 부호화하면 약 0.1~0.5 µs가 든다(필자 계산이며 공개된 레코드당 수치는 아니다). 그러므로 **100k ev/s 이하는 링 배출 후 사용자 공간 배치 부호화로 충분하고, 1M ev/s 이상에서는 필드 가지치기가 필요하다.** BPF 프로그램 안에서 부호화하는 것은 검증기의 루프 제약과 핫패스 지연 때문에 피해야 한다. 커널 이벤트 스트림의 엔트로피나 압축률을 측정한 공개 연구는 찾지 못했다 ([Gebai survey](https://publications.polymtl.ca/3816/1/2018_Gebai_Survey_analysis_kernel_userspace_tracers.pdf)). 그래서 "전부 0인 잔차 블록 비율" 측정 자체가 REWIND의 기여가 될 수 있다.

### A의 신규성 판정과 PoC 설계

판정은 **부분적 신규**다. 신규라고 주장할 수 있는 부분은 세 가지다. (1) 고정 메모리 상시 eBPF 노드 레코더 *내부*에서, 내보내기 샘플링이 아니라 **놀람 순서로 퇴출**하는 것. (2) 놀람의 단위가 분산 트레이스가 아니라 엔터티 상태 델타·이벤트 창이라는 것. (3) 동일한 분위수 기준선을 트리거와 코덱 예측기로 함께 써서 예측 오차가 이상 점수이자 비트 할당 신호가 되는 것. 이와 가장 가까운 것은 저해상도 정상 텔레메트리를 이상 시 고해상도로 전환하는 특허 US7577542B2 ([Google Patents](https://patents.google.com/patent/US7577542))와, 재구성 오차를 압축과 이상 탐지에 함께 쓰는 오토인코더 연구다 ([MDPI Sensors](https://www.mdpi.com/1424-8220/23/2/1043/html)). 커널 이벤트용 피어 리뷰 시스템은 찾지 못했다. 방어 가능한 주장은 "가치 기반 보존 일반"이 아니라 "**학습된 기준선 기반 놀람 퇴출을 eBPF 노드 레코더에 처음 적용하고, 늦은 트리거에서의 원인 보존 이득을 정량화했다**"이다.

| 기준선 (32 MiB 동일 예산) | 근거 선례 | 확인하려는 것 |
|---|---|---|
| B0 FIFO + 동결 (현행) | Go FlightRecorder, ftrace | 출발점 |
| B1 FIFO + 점진적 노화 (최근 T초 원본, 이후 엔터티별 카운터·히스토그램) | Thanos 다운샘플링, forward decay | 콘텐츠 무관 경쟁자 중 최강 |
| B2 Time Machine식 엔터티·(엔터티, 유형)별 앞 K건 컷오프 + 카운터 | Time Machine 32배 | 모델 없는 콘텐츠 인지가 얼마나 가는가 |
| B3 빈도 휴리스틱 (상위 k 빈출 키부터 퇴출) | 로그 템플릿 빈도 | 학습 없이 "놀람"을 근사 |
| B5 Hindsight식 보호 영역 + LRU | Hindsight | 트리거 고정의 효과 |
| 무손실 코덱 사다리: gzip/zstd 배치, 열 단위 varint+delta, Gorilla | Sprintz, Perfetto | 학습 전 압축 이득 |
| **A 제안안**: 키별 EWMA/count-min 또는 소형 예측기 놀람 퇴출 + Mint식 퇴출 요약 + 5~10% 무작위 저장소 + 클래스별 쿼터 + Sprintz식 잔차 부호화 | Sifter, Mint, Sprintz | 위 모두 대비 순이득 |

지표의 헤드라인은 **트리거 지연(0초~30분) 대비 원인 증거 잔존율** 곡선이다. 여기에 동일 메모리에서의 유효 이력 지평(평균과 p5), 정상 구간·장애 구간별 초당 바이트, 고정 질의나 분석가(사람 또는 LLM)가 덤프만으로 근본 원인을 맞히는지를 보는 진단 충분성, 장애 이전 정상 맥락의 잔존 비율(편향 샘플러 비판 대응), 이벤트당 점수·부호화 ns와 0.05 코어 예산 대비 CPU, 단일 소음원이 차지하는 버퍼 점유율을 함께 보고한다. 장애 시나리오는 원인 시각을 알고 있는 slow-burn 계열로 구성한다. 느린 메모리 누수, 점진적 디스크 채움, TCP 재전송 증가, cgroup 스로틀링 심화, 포크 폭탄, 시끄러운 이웃이 여기에 해당한다. 여기에 "정상 유형 이벤트의 비율만 변하는" 미지의 미지 시나리오와, 장애 직전 워크로드 위상 변화(기준선 노후화) 시나리오를 반드시 추가해야 한다. 이 두 시나리오에서 FIFO보다 재현율이 떨어지는지가 리뷰어의 첫 질문이 될 것이다.

## B: 관측자가 장애를 키운 1차 사례가 있고, 그 반대 계약은 비어 있다

### OpenAI와 Cloudflare는 각각 "규모 비례 비용"과 "장애 시 최대 비용"을 보여 준다

2024년 12월 11일 OpenAI 전 서비스는 4시간 넘게 심각하게 저하되거나 중단됐다. 원인은 K8s 제어 평면 지표를 수집하려고 배포한 **새 텔레메트리 서비스**였다. 모든 노드가 클러스터 규모에 비례하는 API 연산을 수행하면서 대형 클러스터 대부분의 API 서버를 마비시켰다. 과부하된 제어 평면 자체가 복구 경로였기 때문에 엔지니어는 문제 서비스를 제거할 수도 없었다 ([OpenAI write-up](https://status.openai.com/incidents/ctrsv3lwd797/write-up)). 2025년 11월 18일 Cloudflare 사후분석은 장애 중 CDN 지연 증가를 "디버깅·관측 시스템이 대량의 CPU를 소비한 것"으로 돌렸다. 이 시스템들은 잡히지 않은 오류에 디버깅 정보를 자동으로 덧붙이고 있었다. 사후 조치 항목에는 "코어 덤프나 기타 오류 보고가 시스템 자원을 압도할 수 없게 한다"가 들어갔다 ([Cloudflare blog](https://blog.cloudflare.com/18-november-2025-outage/)). 반면 자주 인용되는 Datadog 2023년 3월 장애는 관측 *업체*의 장애일 뿐, 에이전트가 원인이 아니었다 ([Datadog blog](https://datadoghq.com/blog/engineering/2023-03-08-deep-dive-into-platform-level-recovery)). 그래서 동기 사례로 쓰면 안 된다.

Cloudflare 사례는 REWIND 현행 설계와 모양이 똑같다. REWIND는 트리거가 걸리면 예산을 5k/s에서 40k/s로 8배 올리고, 즉시 JSON + gzip + fsync를 수행한다. 오류가 쏟아지는 순간 관측 비용이 최대가 되는 **경기 순응적(pro-cyclical) 관측**이다. 디스크 포화 시나리오의 위험도 실재한다. 파일시스템이 가득 차서 로그 기록이 또 다른 오류를 부르고 CPU·메모리 스파이크로 이어지는 피드백 루프가 공급업체 권고문에 기록돼 있다 ([Flexera KB](https://community.flexera.com/s/article/agent-processes-may-encounter-cpu-and-memory-usage-spikes-in-a-situation-where-logging-an-error-results-in-another-error-such-as-when-the-filesystem-containing-log-files-is-full-IOK-2033395)). REWIND가 k3s에서 측정한 sched_switch 훅 기인 HTTP 처리량 -58%도 같은 구조로 설명된다. 비용은 (이벤트당 비용) × (컨텍스트 스위치율)이고, 스위치율은 CPU 장애 때 급증한다. eBPF 이벤트당 비용 자체는 작다. 빈 프로브는 약 15 ns, 단순 맵 증가는 getpid 대비 약 30%다 ([cloudflare/ebpf_exporter](https://github.com/cloudflare/ebpf_exporter/blob/v2.4.1/benchmark)). 그러나 빈도에 곱해지면 작지 않다. sched_switch BPF 비용을 애플리케이션 처리량 대비 백분율로 분리해 보고한 공개 벤치마크는 찾지 못했다. 그래서 REWIND의 k3s 측정 자체가 새 데이터 포인트가 된다.

### 기존 시스템은 관측자 자신만 보호하고, 매체 선택은 정적이다

고전적 추적·프로파일링 시스템은 고정 비율이나 목표 비율 샘플링으로 오버헤드를 억제한다. Dapper는 1/1 샘플링에서 지연 +16.3%, 1/16에서 +2.12%를 보고했다. 데몬은 "한 코어의 0.3%를 넘지 않게" 하고 "부하가 큰 호스트에서 CPU 경합이 생길 경우에 대비해" 최저 우선순위로 돌렸다 ([Dapper PDF](https://static.googleusercontent.com/media/research.google.com/en//archive/papers/dapper-2010-1.pdf)). Parca는 19 Hz 고정 샘플링을 쓴다 ([Parca](https://www.parca.dev/docs/parca-agent-design)). Pixie는 프로파일러 CPU를 1.27%에서 0.31%로 줄였다 ([Pixie blog](https://blog.px.dev/cpu-profiling-3)). Dapper의 적응형 샘플러와 REWIND의 현행 거버너는 모두 *관측자 자신의 처리량*(초당 트레이스, 링 손실)에 반응할 뿐, *어떤 호스트 자원이 포화됐는지*에는 반응하지 않는다. 텔레메트리 파이프라인의 자기 보호도 마찬가지다. Fluent Bit은 `mem_buf_limit`, `storage.pause_on_chunks_overlimit`, `storage.total_limit_size`를 제공한다 ([Fluent Bit docs](https://docs.fluentbit.io/manual/administration/backpressure)). OTel `memory_limiter`는 소프트 한계를 넘으면 데이터를 거부하고 하드 한계에서 GC를 강제한다 ([OTel README](https://github.com/open-telemetry/opentelemetry-collector/blob/main/processor/memorylimiterprocessor/README.md)). 둘 다 관측자의 메모리나 큐를 보호한다. B가 지키려는 것은 반대로 *애플리케이션이 쓰는 포화 자원*이다. 특히 Fluent Bit의 `storage.type`은 정적 설정이다. 파일시스템 버퍼링으로 설정해 두면 디스크 포화 장애 중에도 디스크에 계속 쓴다. 이것이 B의 동기에서 인용할 반례다. PSI(`/proc/pressure/*`)로 버퍼링 매체를 고르는 시스템은 찾지 못했다.

장애 순간에 하는 일을 최소화하는 패턴은 크래시 리포터가 오래 다듬어 왔다. Crashpad iOS 설계는 크래시 시점에 중간 덤프만 쓴다. 미니덤프 변환은 "크래시한 프로세스 안에서 안전하지 않을 가능성이 높고", 업로드는 "확실히 안전하지 않다"며 다음 실행으로 미룬다 ([Crashpad design](https://chromium.googlesource.com/crashpad/crashpad/+/HEAD/doc/ios_overview_design.md)). 폴백 핸들러는 실행 명령줄을 미리 계산해 둔다 ([Chromium review](https://codereview.chromium.org/2596463002)). 다만 그 근거는 *정합성*(크래시한 프로세스 상태를 믿을 수 없음)이지, *자원 예산*이 아니다. HPC 쪽 측정 섭동 연구(Malony·Shende·TAU)는 관측자의 시간 섭동을 모델링해 사후에 빼 준다. 섭동이 상호 의존 이벤트를 통해 다른 프로세스로 번진다는 점도 보였다 ([ICL UTK 2005](https://hpcg.icl.utk.edu/files/publications/2005/icl-utk-235-2005.pdf)). 그러나 스트레스 중에 섭동을 *제한*하지는 않는다.

### B의 신규성 판정과 PoC 설계

판정은 **부품은 비신규, 조합과 명시적 측정 경계는 신규**다. 로컬 링 + 트리거(Hindsight), 장애 시 최소 작업(Crashpad), 자기 보호 파이프라인(Fluent Bit, OTel), 저우선순위 관측자(Dapper), 섭동 모델링(TAU)은 모두 이미 있다. 찾지 못한 것은 세 가지다. (1) *어떤 호스트 자원이 포화됐는가*를 조건으로 포착·봉인·내보내기를 직교 자원으로 돌리는 정책. (2) "자원 R이 포화된 동안 관측자의 R 추가 사용 ≤ ε"라는 명시적 계약. (3) 관측자가 자신이 기록하는 바로 그 장애 중에 치르는 트리거 시점 비용의 평가. 주장의 골격은 이렇게 잡는다. "REWIND의 현행 ×8 + 즉시 직렬화 동작은 Cloudflare 2025가 증폭 요인으로 지목한 바로 그 패턴이며, B는 이를 자원 직교 장애 포착 계약으로 대체하고 ε를 측정한다." CPU 장애 때는 메모리 봉인만 하고, 디스크 장애 때는 디스크 쓰기 0, 네트워크 장애 때는 내보내기를 하지 않는다. JSON·gzip·fsync·분석은 자원이 회복되거나 피어가 가져갈 때까지 미룬다. 이는 Crashpad 중간 덤프 패턴을 자원 축으로 일반화한 것이다.

| 장애 시나리오 | 주입 방법 | B의 목표 계약 |
|---|---|---|
| CPU 포화 + 컨텍스트 스위치 폭풍 | `stress-ng --cpu N` + `--switch` | 관측자 추가 CPU-초 ≤ ε, 메모리 봉인만 |
| 디스크 포화 / 디스크 거의 가득 참 | `fio` O_DIRECT 랜덤 쓰기, `fallocate` | 관측자 wbytes = 0, fsync = 0 |
| 메모리 압박 | `stress-ng --vm`, PSI memory some > 20% | 사전 예약 메모리 외 추가 할당 없음 |
| 네트워크 포화 | `iperf3`, `tc netem` 손실·대역 제한 | 장애 창 내 내보내기 바이트 = 0 |
| 복합 (CPU + 디스크) | 위 조합 | 두 자원 모두 ε 이하 |
| 장애 중 노드 사망 / OOM | 장애 중 kill | 메모리 전용 봉인의 손실 범위 정량화 |

각 시나리오는 관측자 끔 / 현행 REWIND / REWIND-B 세 조건으로 돌린다. 포화 자원 분류는 PSI로 하고, 그 결정을 기록한다. 측정은 REWIND cgroup의 `cpu.stat usage_usec`와 BPF `run_time_ns` 합, `io.stat` wbytes/wios와 fsync 횟수, cgroup_skb 카운터 기반 네트워크 바이트, `memory.peak`로 한다. ε_R = (관측자의 R 사용량) / (창 내 가용 R)를 실행별 분포로 보고하고, ε ≤ 1% 같은 합격선을 둔다. 애플리케이션 영향은 정상 상태가 아니라 **장애 창 안에서의** p50/p99/p999 지연과 처리량 차이로 보고한다. 지연된 봉인이 복구를 늦추지 않는지도 함께 확인한다. 증거 완전성 지표로는 마커 PID·syscall·경로의 포착률, 키프레임 공백, 링 손실, 봉인 성공 여부, 근본 원인 식별 가능성을 본다. 핵심 비교는 "×8 예산"과 "동일 이하 예산 + 자원 직교"다. 즉 장애 중에 더 많이 포착하는 것이 실제로 진단 가치를 사는지, 아니면 장애만 키우는지를 가려야 한다. 마지막으로 sched_switch 훅 on/off의 상시 비용을 프로그램별 BPF 통계로 분리해 보고해야 한다. 측정 행위 자체가 BPF 비용을 키울 수 있다는 점도 유의해야 한다 ([Red Hat](https://developers.redhat.com/articles/2022/06/22/measuring-bpf-performance-tips-tricks-and-best-practices)).

## C: Hindsight가 남긴 교차 계층 공백을 커널 증거로 메운다

### 조인 키와 메커니즘은 이미 증명돼 있다

C의 파이프라인은 "앱 트리거 → 요청 경로 → 해당 노드에서만 커널 증거 소급 회수 → 홉별 커널 원인 귀속"이다. 이 파이프라인의 각 단계에는 검증된 부품이 있다. Hindsight의 브레드크럼은 요청이 거친 노드의 에이전트 주소를 공유 메모리 큐에 남기고, 트리거 시 코디네이터가 재귀적으로 회수한다. **트래버설은 0.1k 트리거/s에서 13 ms 미만, 스팸성 트리거에서도 86 ms 이하**였다. 에이전트는 페이로드가 아니라 메타데이터(traceId → bufferId)만 색인한다 ([arXiv](https://arxiv.org/pdf/2202.05769)). TriggerSet이 포착하는 "측면(lateral) 트레이스"는 큐를 막은 앞선 요청들을 함께 잡는다. 이는 커널 쪽에서 같은 CPU의 시끄러운 이웃 cgroup을 "측면 증거"로 함께 끌어오는 설계로 자연스럽게 옮겨진다. DeepFlow(SIGCOMM'23)는 (pid, tid) 기반 syscall 쌍 맺기, 고루틴 의사 스레드, 노드 간 TCP 시퀀스 번호로 무계측 스팬을 구성한다. 훅 비용은 syscall당 277~889 ns이고 종단 간 오버헤드는 7% 이하다 ([DeepFlow PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)). Pyroscope eBPF 프로파일러는 고정(pinned) BPF 맵으로 OBI와 프로세스·트레이스 맥락을 공유한다 ([Alloy docs](https://grafana.com/docs/grafana-cloud/send-data/alloy/reference/components/pyroscope/pyroscope.ebpf)). Gelle 등(2021)은 Jaeger 스팬 경계를 LTTng-UST 이벤트로 커널 트레이스와 같은 파일에 남겨, **요청별 임계 경로를 커널 상태 시퀀스**(실행, 선점, IO 차단)로 분해했다. 다만 단일 호스트·상시 전체 기록 조건이었다 ([MDPI](https://mdpi.com/2079-9292/10/21/2610)). BufScope(NSDI'22)는 SmartNIC과 스위치에서 피해 요청 ID를 이벤트에 주입하는 버퍼 기반 설계로, 네트워크 계층판 C에 해당한다 ([USENIX](https://www.usenix.org/conference/nsdi22/presentation/gao-kaihui)).

하지만 이 산업·학술 도구들은 모두 **상시 수집 후 태그·시계열로 상관**시킨다. DeepFlow, OBI, Coroot는 노드·파드 태그로 스팬을 지표에 연결한다. Coroot는 지연 회계 `cpu_delay`와 스로틀 시간으로 컨테이너 수준 CPU 기아를 판정한다 ([Coroot blog](https://coroot.com/blog/linux-delay-accounting/)). FIRM(OSDI'20)은 요청별 임계 경로와 cAdvisor·perf 카운터로 **원인 인스턴스 위치 파악 93%**를 냈지만, 텔레메트리는 연속 수집이다 ([arXiv 2008.08509](https://ar5iv.labs.arxiv.org/html/2008.08509)). 원시 sched/IO/TCP 이벤트를 링에 보관했다가 특정 요청 하나를 위해 그 경로의 노드에서만 꺼내는 시스템은 찾지 못했다.

### 공정 기준선 연구가 C의 승부처를 좁혀 준다

2026년 "Do You Need eBPF for Microservice RCA?" 공정 기준선 연구는 C의 평가 설계에 결정적이다. 지속적인 CPU 경합과 패킷 손실에서는 **PSI와 네임스페이스별 재전송 카운터가 eBPF와 같거나 더 나았다.** eBPF가 앞선 것은 1초 `ss` 폴링이 평균화해 버리는 *1초 미만* 지연 버스트뿐이었다(한 테스트베드 기준). 100 ms netlink 폴러는 16개 파드에서는 eBPF와 대등했지만 414개 파드에서는 최대 6.9배 비용이 들었다 ([GitHub](https://github.com/Ilakiancs/ebpf-rca-fair-baseline)). 결론은 명확하다. 정상 상태 cgroup 스로틀링 같은 시나리오에서 C가 서비스 수준 `cpu.stat`·PSI 조인보다 낫다고 주장하면 반박당한다. C의 차별적 가치는 두 곳에서 보여야 한다. 첫째는 **1초 미만 과도(transient) 장애**다. 짧은 스로틀링 버스트, 짧은 IO 정체, 재전송 버스트가 여기에 해당한다. 둘째는 **요청별 귀속**, 즉 어느 요청이 어느 홉에서 무엇 때문에 느려졌는지를 지목하는 것이다.

### C의 신규성 판정과 PoC 설계

판정은 **조합으로서 신규**다. 앱 트레이스의 소급 교차 노드 수집(Hindsight), 네트워크 패브릭의 요청 ID 태깅 버퍼(BufScope), 단일 호스트 요청별 커널 임계 경로(Gelle), 상시 서비스 수준 eBPF 상관(DeepFlow·OBI·Coroot)은 모두 존재한다. 그러나 "앱 트리거 → 요청 경로 → 그 노드 레코더에서만 원시 커널 이벤트 온디맨드 회수 → 요청·홉별 커널 원인 귀속"은 찾지 못했다. Hindsight 논문 스스로 이 영역을 열린 문제로 남겼고, 저자 그룹의 2024~2025년 후속작에서도 커널 확장은 보이지 않는다 ([alphaXiv Mace profile](https://www.alphaxiv.org/@jonathan-mace)). 따라서 주장은 "**Hindsight식 소급 수집을 커널 증거로 확장하고 요청별 귀속을 더한 것**"으로 프레이밍하는 것이 가장 단단하다.

PoC 토폴로지는 3노드(VM, 또는 노드마다 별도 REWIND 인스턴스를 둔 네트워크 네임스페이스) 체인 A(프론트엔드) → B(서비스) → C(스토리지)다. 각 서비스는 OTel로 계측하고 스팬 속성에 tid와 cgroup id를 기록한다. tid-스팬 매핑은 이 방식이 가장 싸다. eBPF syscall 쌍 맺기나 소켓 5-튜플 매칭은 그다음 단계로 미룬다. 트리거는 프론트엔드의 p99 PercentileTrigger 또는 고정 임계값이다. 경로 발견은 두 가지로 구현해 비교한다. (a) Jaeger/Tempo 백엔드에서 스팬을 질의하는 방식은 단순하지만 샘플링이 트레이스를 남겼을 때만 작동한다. (b) 노드별 소형 브레드크럼 색인(traceId, tid, cgroup, t)과 코디네이터 팬아웃 방식은 소급 주장에 더 잘 맞는다. 각 REWIND 노드는 `POST /evidence {cgroup_ids[], tids[], t_start, t_end, kinds}` 형태의 API로 필터된 원시 이벤트와 요약 분해를 돌려준다. 동시에 해당 링 구간을 고정한다(Hindsight의 "트리거됨 ⇒ 퇴출 불가" 규칙). 조인은 *노드별*로 한다. 해당 노드의 스팬 시각과 그 노드의 `bpf_ktime_get_ns`를 비교하고, 노드 간 시각은 창을 고르는 데만 쓰면서 NTP/PTP 오차만큼 ε 패딩을 준다. 그러면 노드 간 시계 정렬 문제를 대부분 피할 수 있다(설계 추론이며 출처로 검증되지는 않았다). 스팬 시간은 on-CPU, 런큐 대기, CFS 스로틀, 블록 IO 대기, TCP 재전송으로 분해하고, 나머지는 "설명되지 않음"으로 남긴다.

| 구분 | 내용 |
|---|---|
| 장애 주입 (정상 상태 + 1초 미만 과도 변형 모두) | B의 cgroup `cpu.max` 버스트 스로틀링; B CPU의 시끄러운 이웃(런큐 지연); C의 블록 IO 정체(`fio`/`dm-delay`); A→B 링크 `tc netem` 버스트 손실; 대조군: 앱 수준 sleep(정답 = "커널로 설명 불가") |
| 기준선 | 1초 폴링 `cpu.stat`·PSI·재전송 카운터의 서비스 수준 시계열 조인("eBPF 불필요" 공정 기준선); 상시 전송 eBPF(DeepFlow/OBI/Coroot식 집계); FIRM식 트레이스 전용 임계 경로("어디"는 알지만 "왜"는 모름) |
| 지표 | 주입 정답 대비 (노드, 원인 유형) top-1 정확도와 스팬 지연 설명 비율; 트리거 → 증거 확보 시간(경로 발견/회수 분리); 트리거당 회수 바이트 vs 상시 전송 비용; 트리거 지연 대비 증거 잔존율(Hindsight Fig. 4b 대응); 정상 상태 p50/p99·처리량·에이전트 CPU·메모리 |

검증할 가설은 다음과 같다. 정상 상태 장애에서는 폴링 기준선이 근접할 것이다. 과도 장애와 요청별 질문에서는 C가 상시 전송보다 훨씬 적은 바이트로 이길 것이다. 가장 큰 실현 가능성 위험은 **실제 sched_switch 빈도에서 REWIND 링의 이벤트 지평**이다. 경로상 모든 노드의 지평이 트리거 지연과 경로 발견 지연의 합보다 길어야 한다. 그런데 이것은 아직 측정되지 않았다.

## 세 방향은 하나의 실험 하네스로 묶을 때 가장 강해진다

세 방향은 따로 노는 아이디어가 아니라 서로의 전제 조건이다. C의 실현 가능성은 노드별 이벤트 지평에 달려 있다. 그 지평을 늘리는 수단이 A다. 그리고 A가 지평을 늘리는 방식(놀람 점수 계산, 잔차 부호화)이 장애 중 CPU를 더 쓰면 B의 계약을 깬다. 반대로 B가 장애 중 JSON·gzip을 미루면 C의 증거 회수 API가 직렬화되지 않은 원시 봉인본을 다룰 수 있어야 한다. 따라서 PoC는 하나의 하네스에서 공통 척도 세 가지로 보고해야 한다. 첫째, **트리거 지연 대비 원인 증거 잔존율**(A·C의 헤드라인). 둘째, **장애 창 내 포화 자원별 ε**(B의 헤드라인이자 A·C의 제약 조건). 셋째, **덤프만으로 근본 원인을 맞히는 진단 충분성**(세 방향 공통의 최종 효용). 장애 주입 집합도 공유할 수 있다. cgroup 스로틀링, 시끄러운 이웃, 디스크 포화, 네트워크 손실 각각에 slow-burn·정상 상태·1초 미만 과도 변형을 두면, 하나의 실행이 세 방향의 질문에 동시에 답한다.

실행 순서도 이 의존성을 따르는 것이 합리적이다. 먼저 현행 FIFO의 이벤트 지평과 sched_switch 프로그램별 비용을 BPF 통계로 측정한다. 이것만으로 "커널 스트림의 예측 가능성(0 잔차 블록 비율)"과 "sched_switch의 처리량 영향"이라는 두 가지 미발표 데이터 포인트가 생긴다. 그다음 B의 자원 직교 봉인을 넣는다. 가장 구현이 작고 동기가 가장 선명하며(Cloudflare 사례), 이후 A·C 실험이 장애를 키우지 않는다는 안전판이 되기 때문이다. 이어 A를 무학습 사다리(열 단위 delta → Time Machine 컷오프 → 빈도 휴리스틱)부터 쌓는다. 학습 모델은 그 사다리를 넘을 때만 정당화된다. C는 지평이 확보된 뒤에 3노드 체인으로 검증한다.

## 결론

이 조사로 바뀐 판단은 두 가지다. 첫째, REWIND의 경쟁 상대는 "아무것도 없음"이 아니라 **잘 튜닝된 단순 휴리스틱**이다. A에서는 Time Machine식 컷오프와 점진적 노화, B에서는 Dapper식 최저 우선순위와 정적 버퍼링 설정, C에서는 1초 PSI·`cpu.stat` 폴링이 그 상대다. 공정 기준선 연구가 보여 주듯, 정상 상태 장애에서는 이 휴리스틱들이 eBPF와 대등하다. 따라서 세 방향의 가치는 모두 **"늦게 걸린 트리거", "포화된 자원", "1초 미만 과도"라는 극단 조건에서만 입증 가능하다.** 평가를 그 조건에 집중하지 않으면 신규성 주장이 측정으로 뒷받침되지 않는다.

둘째, 세 방향의 신규성은 모두 "개념"이 아니라 "**계약과 측정**"에서 나온다. 늦은 트리거 하의 원인 잔존 곡선, 포화 자원별 ε 경계, 요청·홉별 커널 원인 귀속 정확도가 그것이다. 이것은 강점이자 위험이다. 2024~2026년 NSDI·OSDI·EuroSys·SoCC와 eBPF 워크숍 논문, Pixie·Tetragon·Falco 저장 형식, CRIU 증분 체크포인트, Sifter 원문 수치는 이번 조사 범위에서 빠졌다. 그러므로 투고 전 표적 검색으로 "우리가 아는 한"이라는 단서를 검증해야 한다. 한편 측정 자체가 기여인 항목도 있다. 커널 이벤트 스트림의 조건부 엔트로피와 sched_switch 훅의 처리량 비용을 다룬 공개 수치가 없다는 사실은, REWIND가 첫 PoC 측정만으로도 문헌에 빈칸을 하나 채울 수 있음을 뜻한다.
