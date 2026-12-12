# 장애 카탈로그: 실험 시나리오의 출처

- 목적: 벤치마크 시나리오를 공개 포스트모템·장애 사례 기반으로 선정, 임의 목록 배제
- 조사 범위: 공개 포스트모템 모음, Kubernetes 장애 사례집, SRE 문헌, 벤더 장애 보고서 (2026-12 조사)
- 한계: Reddit·Hacker News 커뮤니티 스레드는 검색되지 않아 미반영. 일부 출처는 검색 요약으로만 확인 (표에 "(요약)" 표시)

## 출처와 빈도 기준선

| 출처 | 확인 범위 | 노드 수준 장애 비중 |
|---|---|---|
| [danluu/post-mortems](https://github.com/danluu/post-mortems) | README 약 200건 | 설정 변경 약 55건, 하드웨어·전원 약 15건, 시간 5건, 노드 자원·커널 약 25–30건 |
| [k8s.af](https://k8s.af/) | 59건 전체 | DNS 14, OOMKill 10, CPU limit·스로틀링 9, NotReady 8, conntrack 6, IP 고갈 1, eviction 1 |
| [Dan Luu, Reading postmortems](https://danluu.com/postmortem-lessons/) | 본문 | 전역 장애의 약 50%가 설정 변경. Yuan et al. 인용: 치명적 장애의 92%가 잘못된 에러 처리 |
| [Google SRE, Addressing Cascading Failures](https://sre.google/sre-book/addressing-cascading-failures/) | 본문 | 고갈 자원: CPU, 메모리, 스레드, fd. 자원끼리 연쇄, 겉 증상이 원인과 다른 경우가 많음 |

- 노드 자원·커널 메커니즘이 인과 사슬에 포함된 비율: 전체 공개 장애의 약 30–40% (원인 또는 증폭 요인)
- 노드 수준이 근본 원인인 비율: 약 10–20%
- REWIND가 설명 가능한 범위: 자원 고갈형 장애의 메커니즘, 재시도 폭주·DNS fan-out 같은 증폭 요인
- REWIND가 설명 불가능한 범위: 장애를 시작한 설정 변경·배포 자체

## 카탈로그와 REWIND 커버리지

★: 빈도·영향 상위. 재현: 전용 cgroup·netns·loop/dm 장치·프로세스 한도 안에서, 호스트 전역 설정 변경 없이 가능한지 여부.

| # | 장애 유형 | 공개 사례 | 재현 | REWIND 시나리오 | 원인 후보 |
|---|---|---|---|---|---|
| 1 ★ | CFS quota 스로틀링 (평균 CPU는 낮음) | [Buffer](https://erickhun.com/posts/kubernetes-faster-services-no-cpu-limits/), [Omio](https://medium.com/omio-engineering/cpu-limits-and-aggressive-throttling-in-kubernetes-c5b20bd8a718), [Twitter](https://danluu.com/cgroup-throttling/) | 가능 | `cgroup_throttle`, `bursty_throttle` | cgroup_cpu_throttling |
| 2 ★ | Noisy neighbor | [Netflix](https://netflixtechblog.com/noisy-neighbor-detection-with-ebpf-64b1f4b3bbdd) (요약) | 가능 | `noisy_neighbor` | cpu_contention |
| 3 ★ | 앱 버그로 CPU 폭주 (정규식 backtracking 등) | [Cloudflare 2019](https://blog.cloudflare.com/details-of-the-cloudflare-outage-on-july-2-2019/), [Stack Exchange 2016](https://web.archive.org/web/20160720200842/https://stackstatus.net/post/147710624694/outage-postmortem-july-20-2016) | 가능 | `cpu_saturation` | cpu_contention |
| 4 | 과부하 연쇄·재시도 폭주 | [Datadog gRPC](https://www.datadoghq.com/blog/engineering/grpc-dns-and-load-balancing-incident/), [Zalando DNS](https://github.com/zalando-incubator/kubernetes-on-aws/blob/dev/docs/postmortems/jan-2019-dns-outage.md) | 가능 | `upstream_timeout` (일부) | upstream_unreachable |
| 5 ★ | cgroup OOM kill | Zalando (위), k8s.af 10건 | 가능 | `memory_oom` | memory_oom |
| 6 ★ | 노드 전체 OOM | [Blue Matador](https://www.bluematador.com/blog/post-mortem-kubernetes-node-oom), [NU.nl](https://www.tibobeijen.nl/2019/02/01/learning-from-kubernetes-cluster-failure/) | 부모 cgroup으로 근사 | `memory_oom` | memory_oom |
| 7 ★ | 메모리 누수 | [AWS EBS 2012](https://aws.amazon.com/message/680342/) | 가능 | `memory_leak` | memory_leak |
| 8 | 메모리 압박 (reclaim stall, GC death spiral) | SRE book | 가능 | `memory_pressure` | memory_pressure |
| 9 | fork 폭주 | [GitHub DNS](https://github.blog/news-insights/the-library/dns-outage-post-mortem/) (요약) | 가능 | `fork_storm` | pid_exhaustion |
| 10 | THP·compaction stall | [kernel doc](https://docs.kernel.org/6.12/admin-guide/mm/transhuge.html) | 불가 (전역 sysfs) | — | 미판정 |
| 11 | 커널 메모리(slab) 누수 | [Tencent](https://cloud.tencent.com/developer/article/2247270), [Platform9](https://platform9.com/kb/kubernetes/centos-nodes-fluctuating-between-ready-and-notready-states) | 근사 (negative dentry) | `dentry_bloat` | kernel_memory_growth |
| 12 | TCP 메모리 압박·수신 버퍼 팽창 | [Cloudflare](https://blog.cloudflare.com/unbounded-memory-usage-by-tcp-for-receive-buffers-and-how-we-fixed-it/) | 일부 | — | 미판정 |
| 13 ★ | 디스크 꽉 참 | [Tarsnap](https://mail.tarsnap.com/tarsnap-announce/msg00035.html), [GitLab](https://gitlab.com/gitlab-com/gl-infra/production/-/issues/4716), [Netlify](https://www.netlify.com/blog/2016/12/01/learning-review-for-our-22-november-api-and-origin-outage/) | 가능 | `disk_full` | disk_full |
| 14 | inode 고갈 | [Red Hat](https://access.redhat.com/solutions/641333) | 가능 | `inode_exhaustion` | disk_full |
| 15 | 삭제됐지만 열린 파일 | 출처 없음 | 가능 | — | 미판정 |
| 16 ★ | 디스크 포화·느린 볼륨 (burst credit 소진) | Blue Matador (위), [Flowdock](https://web.archive.org/web/20220704223244/https://flowdock-resources.s3.amazonaws.com/legal/Flowdock-RCA-For-Incident-On-2020-04-21.pdf) | 가능 | `disk_saturation`, `fsync_storm`, `disk_throttled` | disk_saturation |
| 17 | dirty page writeback 스로틀링 | [LWN](https://lwn.net/Articles/572911/) | 일부 | — | 미판정 |
| 18 | I/O 오류·읽기 전용 재마운트 | [Heroku](https://engineering.heroku.com/blogs/2017-02-15-filesystem-corruption-on-heroku-dynos/) | 가능 (dm-error) | `fs_io_error` | storage_error |
| 19 ★ | conntrack 테이블 가득 참 | [loveholidays](https://deploy.live/blog/kubernetes-networking-problems-due-to-the-conntrack/), [Cloudflare](https://blog.cloudflare.com/conntrack-tales-one-thousand-and-one-flows/) | 불가 (`nf_conntrack_max` 전역) | — | 커널 로그 패턴만 |
| 20 ★ | conntrack insert race (DNS 5초 지연) | [MindTickle](https://medium.com/techmindtickle/intermittent-delays-in-kubernetes-e9de8239e2fa), [Preply](https://medium.com/preply-engineering/dns-postmortem-e169efd45afd) | 비결정적 | — | 미판정 |
| 21 ★ | DNS 증폭·resolver 장애 | Zalando (위), [Toyota Connected](https://www.adammargherio.com/a-perfect-dns-storm/), k8s.af 14건 (최다) | 가능 | `dns_timeout` (공백 대조군) | 미판정 (UDP·payload 미수집) |
| 22 ★ | ephemeral port 고갈·TIME_WAIT | [Heroku](https://www.heroku.com/blog/sockets-in-a-bind/), [Cloudflare](https://blog.cloudflare.com/how-to-stop-running-out-of-ephemeral-ports-and-start-to-love-long-lived-connections/), [Box](https://blog.box.com/ephemeral-port-exhaustion-and-web-services-at-scale) | 가능 | `port_exhaustion` | port_exhaustion |
| 23 ★ | accept 큐·SYN backlog 넘침 | [Cloudflare](https://blog.cloudflare.com/syn-packet-handling-in-the-wild/) | 가능 | `listen_overflow` | listen_overflow |
| 24 | CLOSE_WAIT·FIN_WAIT_2 누적 | [GKE](https://cloud.google.com/blog/products/networking/the-three-layer-gke-network-mystery) | 누수만 가능 | `close_wait_leak` | socket_leak |
| 25 | 노드 라우트·룰 삭제 | [Datadog 2023](https://www.datadoghq.com/blog/engineering/2023-03-08-deep-dive-into-platform-level-impact/) | 가능 | — | 미판정 |
| 27 | 경로 포화로 인한 패킷 손실 | [Slack 2021](https://slack.engineering/slacks-outage-on-january-4th-2021/) | 가능 | `tcp_loss` | tcp_loss |
| 29 ★ | fd 고갈 (EMFILE) | [GitLab CI](https://gitlab.com/gitlab-com/gl-infra/production/-/issues/20601), [Gitaly](https://gitlab.com/gitlab-org/gitaly/-/issues/1824) | 가능 | `fd_leak` | fd_exhaustion |
| 30 ★ | 스레드·PID 한도 | [AWS Kinesis 2020](https://aws.amazon.com/message/11201/) | 가능 | `thread_leak` | pid_exhaustion |
| 31 | 좀비 누적 | [Red Hat](https://access.redhat.com/node/7148255) | 가능 | `zombie_leak` | pid_exhaustion |
| 34 | hung task (D state) | 일반 | 가능 (dm suspend) | `stuck_io` | io_stall |
| 35 | soft lockup·RCU stall | [GCP doc](https://docs.cloud.google.com/compute/docs/troubleshooting/troubleshooting-cpu-soft-lockup) | 불가 | — | 커널 로그 패턴만 |
| 37 ★ | 윤초·시계 step | [Cloudflare 2017](https://web.archive.org/web/20211104160742/https://blog.cloudflare.com/how-and-why-the-leap-second-affected-cloudflare-dns/) | 불가 (CLOCK_REALTIME 전역) | — | 미판정 |
| 38 | 시계 skew·NTP 불통 | [Keboola](https://status.keboola.com/post-mortem-failing-transformation-in-eu-region) | 불가 | — | 미판정 |

- 전체 38개 유형 중 표에 없는 번호(26, 28, 32, 33, 36): rp_filter drop, softirq stall, crash loop, 패키지 업데이트에 의한 호스트 변경, 커널 회귀. 모두 미판정
- 시나리오 커버: 25개 유형 중 ★ 13개

## 사후 분석이 어려운 이유와 설계 반영

| 포스트모템에서 반복되는 문제 | 사례 | REWIND 반영 |
|---|---|---|
| 피크 시점 데이터 부재 | Blue Matador: 로그 rotate, OOM 직전 디스크 I/O 급증 원인 미확인 | 직전 2분 링 버퍼, 트리거 시 동결 |
| 모니터링이 장애와 함께 다운 | Zalando: 클러스터 내 알림 다운, 그래프는 복구 이후분만 | 노드 로컬 번들 저장 |
| 증상이 원인과 다른 곳을 가리킴 | Kinesis: 메모리 가설로 수시간 소모, 실제 원인은 스레드 한도 | 후보별 지지·반대 증거, 독립 관측 2개 요구 |
| 평균이 문제를 가림 | Twitter: 예약 CPU 약 50%에서 장애 | cgroup별 스로틀 비율, run-queue 지연 히스토그램 |
| 조용한 drop | conntrack, rp_filter, accept 큐 넘침: 애플리케이션 에러 없음 | netstat 카운터 델타, 커널 로그 패턴 |
| 다른 namespace·cgroup에서 발생 | Blue Matador: 다른 namespace의 fluentd | 노드 전체 수집, 모든 지표에 cgroup·프로세스 귀속 |
| 비결정적 재발 | DNS 5초 race: 원인 파악에 수주 | 낮은 관측 오버헤드로 상시 실행 |

## REWIND 범위 밖

- 설정 변경·배포 자체: 공개 전역 장애의 약 50%. 노드 효과(CPU 포화 등)만 관측
- 애플리케이션 로직·에러 처리 버그
- 컨트롤 플레인: admission webhook, etcd, IAM. k8s.af 59건 중 최소 25건
- 호스트 밖 네트워크: BGP, 클라우드 게이트웨이, NIC·하이퍼바이저 수준 conntrack 한도
- 하드웨어·전원, 인증서 만료
