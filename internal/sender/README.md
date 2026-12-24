# internal/sender

claim → 렌더 → 발송 루프. 메일을 넘기는 방식은 transport의 `Kind` 마다 드라이버로 나뉩니다(SMTP, Cloudflare Email Service). 설계 근거는 [architecture.md §4.1–4.2, §8, §9.2, §10, §16](../../docs/architecture.md),
[ADR-0002](../../docs/adr/0002-store-as-queue.md) · [ADR-0003](../../docs/adr/0003-delivery-attempt-model.md) · [ADR-0011](../../docs/adr/0011-tracking-and-unsubscribe.md) · ADR-0020(transport kind).

## 루프 (§8.1)

```
Run
 ├─ heartbeatLoop      10s: Workers.Heartbeat + ListActive(now-30s) → 활성 레플리카 수
 └─ loop
     ├─ 3s: Provider.ActiveTenants + 언헬시 transport 프로브
     └─ pass()  테넌트 라운드로빈(커서 이동) × 레인(transactional → bulk → probe)
         claimInto: limit = min(레인 여유, 테넌트 여유, ClaimBatch)
           ├─ runningCampaigns(3s 캐시) → ClaimRequest.CampaignIDs
           ├─ 용량을 **미리 예약**하고 claim, 못 채운 만큼 즉시 반납
           └─ jobs 채널 → 레인 워커 풀
               process(d) → DeliveryResult → tenant batcher (100건 또는 1초)
```

`Claim` 전에 용량을 예약하기 때문에 두 번의 pass가 풀을 초과 구독할 수 없습니다.
종료 시에는 claim을 멈추고 레인 채널을 닫아 진행 중인 메일만 마무리한 뒤 배처를 flush 합니다.

## process(d)

0. **sensitive delivery**(`secret_vars`, ADR-0019)면 먼저 비밀을 엽니다: `secret_state != pending` 이거나 암호문이 없으면
   `secret unavailable`, `secret_expires_at <= now` 면 `secret expired`, cipher가 없거나 `DeliverySecretContext` 로
   복호화되지 않으면 `secret decrypt failed` — 셋 다 permanent `failed` 이고 렌더도 SMTP도 하지 않습니다(폴백 없음).
   연 값은 `render.Bindings.Secret`(`{{ secret.* }}`)에만 들어가고 `RecipientContext.Vars`·수신거부 URL 템플릿에는 없습니다.
   반대로 sensitive가 아닌 delivery의 버전이 `secret` 을 읽으면(`render.SecretUsage`, 버전별로 한 번만 검사해 캐시) 렌더 전에 `template requires secret_vars`, permanent `failed`로 끝나고 SMTP는 없습니다 — 빈 코드 메일 방지.
   최상위 `secret` 참조만 셉니다: `vars.secret.code` 같은 다른 객체의 속성, 문자열 리터럴 안의 `"secret.x"`, 그리고 버전 어디서든
   `secret` 을 로컬로 선언(`assign`/`capture`/`for`/`tablerow`/`increment`/`decrement`, `t` 의 `secret:` 인자)한 레거시 템플릿은 비밀 템플릿이 아닙니다.
1. 테넌트 설정(짧은 TTL 캐시, `store.LoadTenantSettings` — 행이 없으면 기본값으로 **만들고** 읽습니다) → 캠페인 / MessageVersion(불변, 영구 캐시) / Sender / Transport / SendingDomain
2. suppression (`SuppressionEnabled` && lane ≠ probe) → `suppressed`. `lane=probe`는 수신거부·클릭 재작성·오픈 픽셀에서도 전부 빠집니다(§11.2, ADR-0012)
3. transport를 쓸 수 있는지 판정(아래 "transport 상태") — 못 쓰면 delivery는 **queued 유지**(시도 미소모).
   이 버전이 모르는 `Kind` 도 queued + 30초, 시도 미소모입니다: 롤링 업그레이드 중에 구버전 replica가 새 kind를 만날 수 있습니다
4. 수신거부 목적지: **수신자 변수(`Delivery.UnsubscribeURL` → `Vars["unsubscribe_url"]`) > 테넌트 Liquid 템플릿 > `Hooks.UnsubscribeURL`**
5. 모드별 링크 결정(아래 표) → `{{ unsubscribe_url }}` 바인딩에 **렌더 전에** 주입
6. `PrepareChain(version, recipient.locale, campaign.default_locale)` → `Render`
7. 클릭 재작성(링크마다 토큰) → 오픈 픽셀 삽입 (§9.2). sensitive delivery는 둘 다 하지 않습니다(수신거부 링크·헤더는 유지)
8. `Hooks.BeforeSend` — `ErrSkip` → `suppressed`, 그 밖의 에러 → transient(재시도 소모)
9. 드라이버의 `encode`: 본문·헤더 인젝션 검사 뒤 SMTP는 MIME 조립 + 선택적 DKIM 서명, Cloudflare는 JSON 본문. 커스텀 헤더는 `Delivery.Headers`(POST /messages) + `Vars["probe_token"]`(→ `X-Sendplane-Probe`) + `BeforeSend`가 더한 것이고, 셋 다 같은 화이트리스트(`ValidateCustomHeader`)를 통과해야 합니다
10. 레이트리밋 대기(transport 버킷, (transport, 수신 도메인) 버킷). sensitive delivery는 `secret_expires_at` 까지만 기다리고,
    그 기한이 대기를 끝내면 permanent `failed`(`secret expired`)입니다(종료로 끊긴 대기는 지금처럼 requeue).
11. 드라이버의 `open`(SMTP는 풀 커넥션, Cloudflare는 동시 요청 슬롯) → `send` → `Classify` → 성공이면 **즉시 `MarkSent`**, 결과는 배치 `Complete`.
    sensitive delivery는 커넥션을 받은 직후, RCPT·DATA 전에 만료를 한 번 더 봅니다 — 지났으면 커넥션은 풀로 돌려보내고
    `failed`(`secret expired`), 아무것도 보내지 않습니다. 비밀은 `DeliverySecretContext` 가 `email`(RCPT 문자열 그대로)의 해시에
    묶으므로, `email` 만 바꾼 행은 복호화되지 않습니다.
12. sensitive delivery의 실패 문자열(SMTP 응답, 커넥션 에러, `BeforeSend` 에러, Liquid·MIME 에러)은 **생기는 그 자리에서**
    비밀 값(그대로·HTML 이스케이프·쿼리 이스케이프, 3바이트 이상)을 `[secret]` 으로 지웁니다 — transport 상태(`StatusReason`)
    와 로그, 결과가 모두 그 뒤에 봅니다. 결과는 마지막에 한 번 더 손봅니다(`settleSensitive`): delivery·attempt 에러를
    다시 지우고(두 번째 방어선), 다음 재시도 시각이 `secret_expires_at` 이후인 deferred는 그 자리에서 `failed`(`secret expired`)로
    바꿉니다. 렌더 경고 로그도 같은 방식으로 지웁니다.

### 수신거부 모드 (§9.2)

| mode | 본문 `{{ unsubscribe_url }}` | `List-Unsubscribe` | `List-Unsubscribe-Post` |
|---|---|---|---|
| `sendplane` (도메인·키 있음) | `https://{tracking_domain}/t/u/{token}` | 같은 URL | `List-Unsubscribe=One-Click` |
| `sendplane` (도메인 또는 키 없음) | 호스트 목적지 그대로 | 같은 URL | 없음 |
| `sendplane` (목적지 없음) | 없음 | 없음 | 없음 |
| `host` | 호스트 목적지 | 같은 URL | `TenantSettings.UnsubscribeOneClick` 이고 목적지가 https일 때만 |
| `none` | 없음 | 없음 | 없음 |

## 파일

| 파일 | 내용 |
|---|---|
| `sender.go` | `Config`(+기본값), 레인 풀, 라운드로빈 pass, 하트비트, 프로브 |
| `process.go` | 수신자 1명 파이프라인, 수신거부 해석, 결과 조립 |
| `secret.go` | sensitive delivery(ADR-0019): 비밀 열기, 실패 문자열 비밀 제거, 발송 중 만료 검사, 결과 정리(만료 후 재시도 차단) |
| `message.go` | MIME(go-mail), 헤더 화이트리스트/인젝션 검사, DKIM(go-msgauth) |
| `classify.go` | SMTP 코드·enhanced·본문 → `store.ErrorClass` 규칙 테이블 |
| `policy.go` | 재시도/백오프/지터, `IncrementAttempt`, auth → queued |
| `ratelimit.go` | 토큰 버킷 + 워커 수 분할 + AIMD |
| `driver.go` | `driver`/`session`/`prober` 인터페이스와 SMTP 드라이버(ADR-0020) |
| `pool.go` | SMTP transport별 커넥션 풀 |
| `cloudflare.go` | Cloudflare 드라이버: JSON 본문, 동시 요청 제한, 응답 분류 |
| `results.go` | `Complete` 배치 커밋 + `delivery.sent`/`delivery.failed` outbox (§12) |
| `health.go` | transport 서킷(cooldown/unhealthy) + `StatusUntil` 영속화/조정 |
| `cache.go` | 테넌트별 TTL 캐시, 복호화된 비밀 캐시 |
| `metrics.go` | 메트릭 이름 상수 (싱크는 `host.Metrics`) |

## 드라이버 (ADR-0020)

`Sender.send` 는 `Kind` 로 드라이버를 고르고 `encode → open → send → release` 순서로 부릅니다. 렌더, 레이트리밋,
재시도 정책, transport 서킷은 드라이버 바깥에 있어 모든 kind가 같이 씁니다. 새 kind는 `driver` 를 구현하고
`New` 의 `drivers` 맵에 넣으면 됩니다. 메일 없이 상태를 확인할 수 있는 드라이버만 `prober` 도 구현합니다.

| | `smtp` | `cloudflare` |
|---|---|---|
| 형식 | MIME, 선택적 DKIM 서명 | `POST /accounts/{account_id}/email/sending/send` JSON |
| 자격 증명 | `Username` + `Password` | `AccountID` + `Password`(API 토큰) |
| `MaxConns`(기본 4) | 열린 커넥션 수. 재시작해야 바뀜 | 동시 요청 수. 행이 바뀌면 바로 적용 |
| Return-Path / DKIM | VERP / 도메인 키 | Cloudflare가 정함. VERP와 도메인 키는 쓰지 않음 |
| 저장되는 `MessageID` | 우리가 만든 값 | Cloudflare가 돌려준 `message_id`(꺾쇠 제거, 없으면 빈 값) |
| 프로브 | dial + EHLO + AUTH | 없음. `StatusUntil` 이 지난 뒤의 delivery가 프로브 |

Cloudflare에서 알아 둘 점:

- 허용되지 않는 헤더가 하나라도 있으면 요청 전체가 거절됩니다. 그래서 값이 빈 헤더는 빼고, 대소문자만 다른 중복은 하나로 줄이며,
  `List-Unsubscribe` 는 https/mailto가 아니면 `-Post` 와 함께 생략합니다(본문 링크는 그대로).
- `to` 는 `Delivery.Email` 입니다. `BeforeSend` 가 `Recipient.Email` 을 바꿔도 SMTP 봉투와 똑같이 원래 수신자에게 갑니다.
- 2xx인데 본문을 읽을 수 없으면 **보낸 것으로** 처리하고 경고를 남깁니다. 다시 보내면 중복 발송입니다.
- 이미 시작한 요청은 종료 중에도 `SendTimeout`(기본 2분)까지 끝냅니다. 끊어도 메일은 되돌아오지 않고 결과만 잃어 재시도가 중복 발송이 됩니다.
- 에러 문자열에는 토큰과 요청 URL이 들어가지 않고, 리다이렉트는 따라가지 않습니다.

메트릭 `sendplane_sender_smtp_seconds` 는 대시보드 호환 때문에 이름을 유지하지만 **두 kind 모두**의 전송 시간입니다.

## delivery 이벤트 (§12)

배치 `Complete` 가 커밋된 **뒤에** 같은 스토어의 outbox에 씁니다 — 캠페인/바운스 이벤트와 같은 outbox 패턴이라
저장소를 가로지르는 트랜잭션이 없습니다. `sent` → `delivery.sent`, `failed`(종단) → `delivery.failed`.
그 외 상태는 이벤트가 없습니다: `deferred` 는 종단이 아니고, `suppressed`/`bounced` 는 그 판정을 내리는 쪽의 몫입니다.

**테넌트가 구독한 것만** 씁니다(`TenantSettings.EventTypes`, 비어 있으면 기본 집합). `delivery.sent` 는
기본 집합에서 빠져 있습니다 — 계약이 **delivery 하나당 행 하나**라서 100만 수신자 캠페인이면 행도 POST도 100만 건입니다.
enqueue가 실패해도 delivery 결과는 이미 커밋돼 있으므로 로그만 남기고 넘어갑니다. 되돌리면 결과를 다시 쓰게 됩니다.

## 에러 분류 테이블 (§4.2)

위에서부터 첫 매치가 이깁니다. 한 규칙 안에서 코드/enhanced/본문 조건은 **AND**, 각 조건의 항목들은 **OR**.

| 규칙 | 조건 | class |
|---|---|---|
| `auth.code` | 530, 534, 535, 538 | `auth` |
| `auth.enhanced` | 5.7.8 / 5.7.9 / 4.7.8 | `auth` |
| `ratelimit.421` | 421 | `rate_limited` |
| `ratelimit.4xx.text` | 450·451·452 + `rate\|too many\|too quickly\|throttl\|slow down\|deferred due to` | `rate_limited` |
| `ratelimit.enhanced` | 4.7.0 / 4.7.28 / 4.2.1 | `rate_limited` |
| `policy.enhanced` | 5.7.* | `policy` |
| `policy.text` | 5xx + `spam\|blocked\|blacklist\|blocklist\|reputation\|policy\|abuse` | `policy` |
| `permanent.5xx` | 5xx | `permanent` |
| `transient.4xx` | 4xx | `transient` |
| `auth.tls` | 인증서 검증 실패, TLS 레코드 오류 | `auth` |
| `transient.timeout` / `transient.connection` | 타임아웃, EOF, `*net.OpError` | `transient` |
| `transient.unknown` | 그 외 | `transient` |

`auth` 가 `policy` 보다 위인 것이 중요합니다 — 535는 enhanced가 5.7.8이라 순서를 바꾸면 policy로 잘못 분류됩니다.

`ratelimit.4xx.text` 에는 일부러 `"try again later"` 를 넣지 않습니다 — Postfix/Exim 이 평범한 일시 실패에도
쓰는 상투 문구라(`internal/chaossmtp` 의 tempfail 응답이 그 예: `451 4.3.0 Temporary local problem, try again later`)
너무 넓게 잡혀 진짜 일시 실패까지 `rate_limited` 로 오분류했습니다. 이 문구를 쓰는 진짜 레이트리밋 응답은
421(`ratelimit.421`) 이거나 enhanced code 4.7.0/4.7.28/4.2.1(`ratelimit.enhanced`) 을 동반하므로 다른 규칙이 잡습니다.

문서는 이 표를 YAML로 두자고 했지만 **Go 리터럴**로 두었습니다: 어차피 컴파일되어야 하고,
규칙과 테스트가 같은 디렉터리에서 함께 움직이는 편이 낫습니다. 테넌트별 오버라이드가 필요해지면
같은 행 구조를 YAML에서 읽어 넣으면 됩니다.

### Cloudflare 응답 분류

SMTP 표를 거치지 않고 `cloudflare.go` 의 `cloudflareRules` 가 정합니다. 에러 메시지, 또는 HTTP 상태가 맞을 때의 코드로 찾고,
없으면 HTTP 상태로 정합니다. `smtp_code` 는 항상 0이고 HTTP 상태는 에러 문자열에 남습니다(`cloudflare: http 429: 10004 ...`).

| 응답 | class |
|---|---|
| 401, 404(계정 ID 오류), 10102·10105·10203·10207, 표에 없는 403, 400의 6003(토큰 형식 오류) | `auth` |
| 10204(발신 도메인 미설정), 10208(요금제의 수신자 제한), 10205·`suppressed_recipients`(Cloudflare 억제 목록) | `policy` |
| 429(일일 한도 포함) | `rate_limited` |
| 408, 409, 5xx, 네트워크 오류 | `transient` |
| 그 밖의 4xx, `permanent_bounces` | `permanent` |

10204·10208이 `auth` 가 아닌 이유: 발신 도메인이나 수신자 하나의 문제인데 `auth` 로 두면 공유 transport가 모든 테넌트에서 멈춥니다.

## 정책 (§4.1, ADR-0003)

- `transient` / `rate_limited` 만 시도를 소모. 백오프는 테넌트 `RetryPolicy` + 지터 ±20%, 마지막 항목 재사용.
- `rate_limited` 는 `RateLimitCap`(기본 5분)으로 상한 — 실제 간격 조절은 레이트리미터가 합니다.
- `permanent` / `policy` → `failed`, 시도 미소모.
- `auth` → **delivery는 `queued` 유지**, 시도 미소모, `AuthRetryAfter`(기본 1분) 뒤 재적격 + transport `unhealthy` 마킹.
- 렌더 실패·헤더 인젝션·인코딩(MIME, JSON) 실패 → `failed`(permanent). 같은 입력이면 재시도해도 같은 결과입니다.
- 스토어 읽기 실패 등 **sender 자신의 문제**는 `queued` + 30초, 시도 미소모.

## transport 상태 (§8.3)

replica의 로컬 서킷 하나만으로는 부족합니다. 실패를 본 적 없는 replica는 클러스터가 이미 고장으로 아는 transport로
메일을 계속 보내고, `unhealthy` 를 쓴 replica가 그대로 죽으면 아무도 그 상태를 풀어 주지 않습니다.
그래서 `Transport.StatusUntil` 이 심판을 봅니다:

- cooldown/unhealthy 를 쓸 때마다 `StatusUntil = now + TransportProbeInterval` 을 같이 씁니다. healthy 는 zero.
- 저장된 상태가 `unhealthy` 면 로컬 서킷과 무관하게 건너뜁니다.
- 단, `StatusUntil` 이 **이미 지났으면** 로컬 상태와 무관하게 다시 시도합니다 — 다음 delivery가 곧 프로브입니다.

프로브가 없는 드라이버(Cloudflare)는 마지막 규칙이 유일한 복구 경로입니다. `probeTransports` 는 이런 transport를 건드리지 않고,
프로브로 나간 delivery의 결과를 `recordProbeDelivery` 가 저장합니다: 또 `auth` 면 `StatusUntil` 을 새로 밀어 큐 전체가
고장 난 API로 쏟아지지 않게 하고, 성공이면 다른 replica나 재시작 전의 자신이 쓴 `unhealthy` 도 지웁니다.

`rate_limited` 는 **한 번의 응답으로 cooldown에 들어가지 않습니다.** healthy → cooldown 전환에는 최근
`rateLimitWindow`(기본 1분) 안에 `rateLimitThreshold`(기본 3)개 이상의 `rate_limited` 인스턴트가 쌓여야
합니다(`transportHealth.rateLimits`, 매 `fail`/`success` 호출마다 창을 가지치기합니다). 반대로 cooldown →
healthy 복귀는 창이 **완전히 빌 때만**, 즉 마지막 `rate_limited` 이후 `rateLimitWindow` 가 통째로 지나야
일어납니다 — 그다음 바로 온 성공 한 건으로는 돌아오지 않습니다. 수 퍼센트의 응답이 산발적으로
deferred되는 정상 트래픽에서 cooldown/healthy를 매 전송마다 오가며 DB에 쓰고 outbox 이벤트를 내는 플래핑을
막기 위한 장치입니다. 이 두 값은 `Sender.Config` 가 아니라 `internal/sender/health.go` 의 패키지 상수
(`defaultRateLimitThreshold`, `defaultRateLimitWindow`)입니다 — 인증/TLS/connect 실패에 쓰는
`TransportFailThreshold`/`TransportProbeInterval` 과 달리 테넌트별로 노출되어 있지 않습니다.

## 레이트리밋 (§8.2)

`share = transport.RatePerSecond / 활성 sender 레플리카 수`.
레플리카 수는 하트비트(10s)로 갱신되므로 스케일 변화에 1주기 내로 수렴합니다.
두 버킷(transport, (transport, 수신 도메인))을 **같은 시각으로 전진**시켜 한쪽이 기다리는 동안 다른 쪽 토큰을 태우지 않습니다.
`rate_limited` 응답 → 해당 버킷 절반(하한 `share/64`), 이후 **분당 +10%** 로 share까지 회복(AIMD).

## 루트 패키지와의 연결

이 패키지는 `sendplane` 루트를 import하지 **않습니다**(루트의 `RunSender` 가 여기를 호출하므로 사이클이 됩니다).
전에는 그래서 `Hooks` / `OutboundMessage` / `RecipientContext` / `SecretCipher` / `ErrSkip` / `Metrics` 를
여기에 복제해 두고 루트가 어댑터를 썼지만, 지금은 전부 leaf 패키지 [`host`](../../host)에 있습니다(architecture §2.1).
루트가 그 타입들을 **별칭**으로 재노출하므로 어댑터가 없습니다 — 변환도, 복사도, `ErrSkip` 번역도 없습니다:

```go
snd, err := sender.New(s.opts.Store, sender.Config{
    WorkerID: c.WorkerID,
    Hooks:    s.opts.Hooks,   // sendplane.Hooks == host.Hooks
    Secrets:  s.opts.Secrets,
    Metrics:  s.opts.Metrics,
})
```

`metrics.go` 에는 메트릭 **이름 상수만** 남았습니다. 싱크 인터페이스(`Count`/`Observe`)는 `host.Metrics` 입니다 —
`Config.Metrics` 가 루트의 `Options.Metrics` 로 그대로 채워지므로, 여기에 선언해 두면 루트가 타입 하나 때문에
`internal/sender` 를 import해야 합니다.

## 라이브러리

| 용도 | 선택 | 메모 |
|---|---|---|
| MIME 빌더 + SMTP 클라이언트 | `github.com/wneessen/go-mail` v0.8.1 | 메시지는 `mail.Msg` 로 만들고 **`WriteTo` 로 바이트를 얻은 뒤** `go-mail/smtp` 클라이언트로 직접 MAIL/RCPT/DATA 합니다. `mail.Client` 를 쓰지 않는 이유: envelope sender(VERP)와 커넥션 수명·재사용을 sender가 직접 통제해야 하고, DKIM 서명을 완성된 바이트에 적용해야 하기 때문 |
| DKIM | `github.com/emersion/go-msgauth/dkim` v0.7.0 | `dkim.Sign(w, r, opts)`, relaxed/relaxed, RSA·Ed25519(PKCS#1/PKCS#8 PEM) |
