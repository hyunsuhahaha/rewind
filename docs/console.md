# 운영 제어: 에이전트 컨트롤 API와 플릿 콘솔

수집 기능을 노드마다 재시작 없이 켜고 끄기 위한 구조다. 장애 대응 중에 "이 노드만 sched 이벤트를 끄자", "전체에서 cgroup 수집을 trigger 시점으로 내리자"를 플래그 수정과 재배포 없이 할 수 있다.

```
 운영자 ──▶ rewind console (:9092) ──poll/PATCH──▶ agent A (:9090)  /api/control
            플릿 표, 단계적 롤아웃,                ──▶ agent B (:9090)  /api/control
            console-audit.jsonl                    ──▶ agent C ...
                                                    각 에이전트: 검증 → 감사 로그 fsync → 적용 → control-state.json
```

## 제어 대상

| 항목 | 값 | 적용 방식 |
|---|---|---|
| 커널 이벤트 소스 `sources.{sched,block,tcp_retransmit,tcp_state}` | on/off | BPF config map의 `enabled_mask`. 프로그램은 attach된 채로 두고, 첫 줄에서 바로 return한다. 재attach 비용과 실패 위험이 없다 |
| 자동 트리거 `auto_trigger`, 규칙별 `triggers.<rule>` | on/off | 트리거 엔진의 규칙 상태. 다시 켜면 연속 카운터를 초기화하고 재무장한다(오래된 카운트로 발동하지 않도록) |
| 상태 키프레임 `keyframes`, `keyframe_every_s` | on/off, 0(트리거 시점만)–60초 | 다음 tick부터 적용 |
| 노드 상태 컴포넌트 `components.<name>` | `off` / `keyframe` / `trigger` | 다음 키프레임부터 적용. `trigger`는 트리거 키프레임에서만 수집한다 |

수동 트리거는 항상 동작한다. `auto_trigger`를 꺼도 운영자는 번들을 만들 수 있다.

## 변경 처리 순서 (에이전트)

1. **검증.** 모르는 키나 깨진 JSON은 400(`DisallowUnknownFields`), 범위 밖 값이나 모르는 모드·규칙은 422로 거부한다. 오타가 조용히 무시되지 않는다. 본문은 `Content-Type: application/json`이어야 한다(아니면 415).
2. **낙관적 동시성.** 요청에 `base_version`이 있어야 하고, 현재 버전과 다르면 409로 거부한다. 두 운영자가 서로의 변경을 모르고 덮어쓰지 못한다.
3. **actor와 reason 필수.** 둘 다 감사 로그에 남는다.
4. **감사 로그 먼저.** `control-audit.jsonl`에 append하고 fsync한 다음에야 적용한다. 기록하지 못한 변경은 적용하지 않는다.
5. **run 루프에서 적용.** tick 처리와 동시에 실행되지 않는다. 적용이 실패하면(예: 이 커널에서 iterator를 쓸 수 없는데 keyframes를 켬) 이전 설정으로 되돌리고, 롤백도 감사 로그에 남긴다. run 루프가 10초 안에 답하지 않으면 504를 돌려준다. 이때 변경은 나중에 적용될 수도 있으므로 `/api/control`의 버전을 다시 읽어 확인한다.
6. **상태 파일.** `control-state.json`을 원자적으로(임시 파일에 쓰고 rename) 갱신한다. 재시작하면 이 파일을 읽어 운영자 변경을 복원하고, 복원했다는 사실을 로그에 남긴다.
7. **번들에 기록.** 장애 시점의 controls 전체가 `manifest.capture_policy.controls`에 들어간다. 조사자는 그때 무엇이 꺼져 있었는지 알 수 있다. 이벤트 유실을 숨기지 않는다는 원칙의 연장이다.

### 가드레일 경고

허용하지만 조사 가치를 조용히 잃는 조합에는 경고를 붙인다. 경고는 API 응답, 감사 로그, 대시보드에 모두 표시된다.

- keyframes가 켜져 있는데 `tcp_state`가 꺼짐 → 키프레임 사이의 소켓 테이블을 재구성할 수 없다
- 자동 트리거가 꺼짐 → 수동 트리거로만 번들이 생긴다
- 모든 커널 이벤트 소스가 꺼짐
- 컴포넌트를 `keyframe`으로 설정했는데 키프레임이 꺼짐 → 수집되지 않는다

## 플릿 콘솔 (`rewind console`)

```bash
rewind console --agent node-a=http://10.0.0.11:9090,/etc/rewind/a.token \
               --agent node-b=http://10.0.0.12:9090,/etc/rewind/b.token \
               --token-file /etc/rewind/console.token --read-token-file /etc/rewind/console-read.token \
               --listen 127.0.0.1:9092
```

- **pull 전용.** 콘솔이 각 에이전트의 `/api/status`와 `/api/control`을 5초마다 조회한다. 에이전트는 바깥으로 연결하지 않고, 콘솔의 자격 증명도 갖지 않는다. 콘솔이 죽어도 에이전트는 마지막 설정으로 계속 돈다.
- **에이전트가 진실의 원천이다.** 검증, 버전 관리, 감사, 영속화는 모두 에이전트가 한다. 콘솔은 상태를 보여 주고 변경을 퍼뜨릴 뿐이다.
- **단계적 롤아웃.** 여러 에이전트를 고르면 같은 패치를 선택 순서대로 하나씩 적용하고, 첫 실패에서 멈춘다. 나머지는 `skipped`로 표시한다(HTTP 207). 각 에이전트의 현재 버전은 변경 직전에 다시 읽는다. 맨 앞에 카나리 노드를 두면 된다.
- **타임아웃.** 콘솔은 PATCH를 15초까지 기다린다(에이전트의 10초보다 길다). 시간 초과나 에이전트의 504/503이면 에이전트의 제어 이력과 버전을 다시 읽는다. 이 콘솔의 변경(같은 actor·reason, `base_version+1`)이 롤백 없이 적용됐으면 성공으로, 아니면 실패로 기록하고 롤아웃을 멈춘다.
- 에이전트 토큰 파일(`--agent ...,<token-file>`)도 에이전트와 같은 검사를 거친다: 그룹이나 다른 사용자가 읽을 수 있거나 16자 미만이면 시작을 거부한다.
- 콘솔의 감사 로그(`console-audit.jsonl`)에는 요청, 대상, 단계별 결과가 남는다. 에이전트 감사 로그의 actor에는 `<운영자> via console`이 남는다.
- 콘솔은 root도 BPF도 필요 없다. 대시보드와 같은 번들을 쓰고, `/api/fleet`가 응답하면 플릿 화면으로 뜬다.

## 보안 검토

| 위협 | 대응 |
|---|---|
| 같은 네트워크의 누군가가 수집을 꺼서 흔적을 지움 | 상태를 바꾸는 요청(controls, 수동 trigger)은 `--control-token-file`이 있으면 Bearer 토큰이 필요하다(상수 시간 비교). 토큰이 없으면 **loopback 클라이언트만** 변경할 수 있다. 기본 listen 주소 127.0.0.1이 신뢰 경계다. 토큰 없이 loopback 밖에서 listen하면 시작할 때 경고한다. 프록시 헤더(`X-Forwarded-For`, `Forwarded`, `X-Real-IP`, `X-Forwarded-Host`, `X-Forwarded-Proto`)가 붙은 요청은 출발지가 127.0.0.1이어도 loopback으로 보지 않는다. 로컬 TLS·인증 프록시 사이드카 뒤에서는 모든 원격 클라이언트가 loopback에서 오는 것처럼 보이기 때문이다. 사이드카는 이 헤더 중 하나를 반드시 붙여야 한다(nginx, Envoy, oauth2-proxy는 기본으로 붙인다) |
| 네트워크에서 API를 읽어 노드의 프로세스 목록·명령 이름·소켓 테이블·번들을 수집 | `--read-token-file`이 있으면 loopback 밖의 클라이언트는 모든 요청(대시보드, API, `/metrics`)에 조회 토큰 또는 제어 토큰이 필요하다. `/readyz`와 `/livez`만 kubelet용으로 열려 있다. Helm 차트는 기본 listen을 127.0.0.1로 두고(`kubectl port-forward`로 접속, `hostNetwork: true` 필요), 0.0.0.0으로 열 때는 `auth.existingSecret`이 없으면 렌더링을 거부한다(실험용 `auth.allowUnauthenticatedReads: true`로만 우회). 조회 토큰으로는 설정을 바꿀 수 없다. `rewind serve`와 `rewind console`도 같은 `--read-token-file`을 받고, 토큰 없이 loopback 밖에서 listen하려면 `--insecure-no-read-token`을 명시해야 한다 |
| 같은 노드의 hostNetwork 파드·로컬 사용자 (loopback 공유) | hostNetwork에서는 노드의 loopback을 모든 hostNetwork 파드와 노드의 로컬 사용자가 함께 쓴다. 그래서 Helm 차트는 `auth.existingSecret`이 없으면 제어 토큰을 생성해(`<release>-control-token` Secret, 업그레이드 간 유지) 기본으로 요구한다. 유지는 `lookup`에 기대므로 클러스터 없이 렌더링하는 GitOps(ArgoCD, `helm template`)에서는 렌더링마다 토큰이 바뀐다. 이 경우 `auth.existingSecret`을 써야 한다. 토큰이 있으면 loopback도 예외가 아니다. 대시보드의 controls는 읽기 전용이 되고, 변경은 콘솔이나 토큰을 붙인 curl로 한다. 조회는 여전히 loopback에 열려 있다(`--read-token-file`로 막을 수 있음) |
| DNS rebinding (공격자 도메인을 127.0.0.1로 바꿔 브라우저가 loopback API를 같은 출처로 호출) | Host 헤더가 IP 리터럴, `localhost`, `--allow-host`에 등록한 이름이 아니면 모든 요청을 403으로 거부한다(에이전트·콘솔·serve 공통). 이 공격에서는 Origin과 Host가 같고 출발지가 loopback이라 다른 검사를 모두 통과한다 |
| 무거운 요청 반복으로 에이전트 CPU·메모리 고갈 (CPU limit 없음) | `POST /reanalyze`는 변경 요청과 같은 가드를 거치고 한 번에 하나만 실행한다(동시 요청은 429). 번들을 디코딩하는 조회(events, event 상세, timeline, state)는 동시에 2개까지만 실행하고 나머지는 503(`Retry-After: 1`)으로 돌려보낸다. 같은 번들의 state 디코딩은 한 번만 한다. `sort=value`는 `offset+limit` 10000 이하, `bucket_ms`는 100–86400000만 받는다(400). 번들 상태 캐시는 상태 4개·전체 32개로 제한한다. 차트는 `GOMEMLIMIT`(200 MiB, limit 256 MiB)을 설정한다 |
| 토큰 파일 유출 | 그룹이나 다른 사용자가 읽을 수 있는 권한(mode & 077)이면 시작을 거부한다. 16자 미만 토큰도 거부한다 |
| 브라우저를 통한 CSRF (운영자가 악성 페이지를 열었을 때 loopback API 호출) | 다른 Origin 헤더는 403으로 거부한다. 변경 API(PATCH controls, trigger, reanalyze, 콘솔 rollout)는 본문이 있으면 `Content-Type: application/json`을 요구하고(아니면 415), 깨진 JSON은 400이다. 본문도 Content-Type도 없는 trigger·reanalyze는 허용한다. 다른 출처의 페이지가 이를 보내려면 CORS preflight가 필요한데, 서버는 preflight에 응답하지 않는다. 브라우저는 다른 사이트 요청에 Authorization 헤더를 붙이지 않는다 |
| 변경 이력 조작 또는 부인 | 변경 전에 append-only 감사 로그를 fsync한다. actor와 reason이 필수다. 번들 manifest에 그 시점의 controls가 남는다 |
| 잘못된 설정으로 관찰자 효과 폭주 | 제어 가능한 항목은 모두 비용을 측정했다(실험 E/F/H/I/K). 커널 쪽 상한(governor, 이벤트율 예산)은 controls와 무관하게 항상 동작한다 |
| 콘솔 침해 시 전체 노드 제어 | 콘솔도 같은 토큰과 loopback 규칙으로 보호한다. 변경은 `--token-file`, 조회는 `--read-token-file`(또는 변경 토큰)이 loopback 밖에서 필요하다. 에이전트별 토큰을 분리할 수 있다. 콘솔이 바꿀 수 있는 것은 "무엇을 관측할지"뿐이다. 임의 명령, 장애 주입, 파일 접근 경로는 없다 |

권한: 차트는 `privileged: false`이지만 `CAP_BPF`+`CAP_PERFMON`+`hostPID`면 `bpf_probe_read_kernel`로 커널 메모리를 읽을 수 있어 **사실상 노드 root와 같은 권한**이다(`podNetnsIterator`는 여기에 SYS_ADMIN을 더한다). 에이전트 이미지와 배포 경로의 무결성이 곧 노드의 무결성이다.

남은 위험: 토큰은 평문 HTTP로 전송된다. 노드 간 통신은 TLS 종단(사이드카, 서비스 메시)이나 사설망 안에서 쓰는 것을 전제로 한다. 내장 TLS는 아직 없다. TLS 사이드카는 위의 프록시 헤더를 붙여야 원격 클라이언트가 loopback 신뢰를 얻지 못한다.

## 검증

- 단위 테스트(`internal/capture/control_test.go`): 패치 적용과 원본 불변, 경고, 거부 케이스(stale version, actor 없음, 모르는 키, 잘못된 모드, 범위 밖 주기, 모르는 규칙), no-op은 버전을 올리지 않음, 감사 로그와 상태 파일 재로드.
- 트리거 엔진(`internal/trigger/trigger_test.go`): 끈 규칙 재무장, 모르는 규칙 거부.
- 실제 커널 검증: 실험 L이 시나리오마다 에이전트를 띄우고 **컨트롤 API로** 모든 컴포넌트를 `keyframe`으로 바꾼 뒤 측정한다. 
- 에이전트 실측(WSL2, 커널 6.6, 같은 바이너리):
  - stale `base_version` → 409, 모르는 필드 → 400, 다른 Origin → 403, 정상 PATCH → 200(v1).
  - 수동 트리거 번들의 manifest에 `controls` v1이 기록된다. 재시작 뒤 v1이 복원되고 로그에 `restored operator controls`가 남는다.
- 콘솔 E2E(에이전트 2대 + 콘솔, `experiments/demo_incident.sh`):

| 시험 | 결과 |
|---|---|
| node-a → node-b 순서로 `keyframe_every_s: 5` 롤아웃 | 200, 두 단계 모두 ok. 두 에이전트 모두 5 s로 바뀜 |
| node-b → node-a 순서로 잘못된 모드(`slab: always`) | **207**. node-b는 422 사유와 함께 실패, node-a는 `not attempted: an earlier agent failed`(skipped). node-a 버전은 그대로 |
| 원복 롤아웃 | 200 |
| 콘솔 감사 로그 `console-audit.jsonl` | 요청 3건이 단계별 결과와 함께 순서대로 남음 |

- 회귀 한 건을 E2E에서 찾았다. 에이전트가 모르는 `/api/*` 경로에 SPA의 index.html을 200으로 돌려줬다. 그래서 대시보드가 `/api/fleet` 응답을 보고 에이전트를 플릿 콘솔로 오인했다. 지금은 모르는 API 경로에 JSON 404를 돌려주고, 대시보드도 응답이 JSON인지 확인한다(`internal/api/server_test.go`).
