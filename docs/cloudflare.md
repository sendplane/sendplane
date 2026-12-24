# Cloudflare로 보내고 받기

sendplane을 Cloudflare Email Service에 연결하는 방법입니다.

- **송신**: `kind: cloudflare` transport가 [Email Sending REST API](https://developers.cloudflare.com/email-service/api/send-emails/rest-api/)를 호출합니다.
- **수신**: Email Routing이 받은 메일을 Email Worker가 sendplane 웹훅(`POST /probe/inbound/sendplane`)으로 전달합니다.

송신과 수신은 서로 독립입니다. 한쪽만 써도 됩니다. 설계 이유는 [ADR-0020](adr/0020-pluggable-transports-cloudflare.md)에 있습니다.

Cloudflare 쪽 내용은 2026-12-24에 공식 문서로 확인했습니다.

## 먼저 확인할 것

| 항목 | 내용 |
|---|---|
| **용도** | Cloudflare는 [트랜잭션 메일만 허용](https://developers.cloudflare.com/email-service/reference/faq/)합니다. 뉴스레터와 마케팅 캠페인은 SMTP transport로 보내세요. sendplane이 캠페인 발송을 막지는 않습니다. |
| **요금제** | Workers Free에서는 계정에 등록하고 인증한 주소로만 보낼 수 있습니다. 임의의 수신자에게 보내려면 [Workers Paid](https://developers.cloudflare.com/email-service/platform/pricing/)가 필요합니다. |
| **한도** | 계정마다 [일일 한도](https://developers.cloudflare.com/email-service/platform/limits/)가 있고, 새 계정은 낮게 시작합니다. |
| **바운스** | 접수된 뒤에 생긴 바운스와 스팸 신고는 sendplane에 기록되지 않습니다. [아래](#바운스와-suppression)를 읽어 주세요. |

## 1. 송신: Email Sending API

### 1.1 도메인 등록

대시보드의 **Compute > Email Service > Email Sending > Onboard Domain**에서 발신 도메인을 등록합니다. CLI로도 됩니다.

```sh
npx wrangler email sending enable example.com
npx wrangler email sending dns get example.com    # 추가된 레코드 확인
```

Cloudflare가 `cf-bounce.example.com`에 MX와 SPF를, `cf-bounce._domainkey.example.com`에 DKIM을 추가합니다.
DMARC 레코드가 없으면 `p=reject`로 만듭니다. 같은 도메인으로 다른 곳에서도 메일을 보낸다면 그쪽의 SPF/DKIM 정렬을 먼저 확인하세요.

### 1.2 API 토큰

**Email Sending Write** 권한만 있는 [API 토큰](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/)을 만들고,
대시보드에서 계정 ID(32자리 16진수)를 확인합니다. sendplane에 넣기 전에 직접 보내 보면 문제를 나누기 쉽습니다.

```sh
curl "https://api.cloudflare.com/client/v4/accounts/$CLOUDFLARE_ACCOUNT_ID/email/sending/send" \
  -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" \
  -H "Content-Type: application/json" \
  --data '{
    "from": {"address": "hello@example.com", "name": "Example"},
    "to": ["you@example.net"],
    "subject": "test",
    "text": "test"
  }'
```

### 1.3 transport 만들기

> 여러 replica를 운영 중이면 sender를 모두 이 버전으로 올린 뒤에 만드세요. 이전 버전은 `kind`를 모릅니다.

콘솔의 **트랜스포트 > 새로 만들기**에서 종류를 Cloudflare Email Service로 고르거나 API로 만듭니다.

```sh
curl -X POST https://sendplane.example.com/api/v1/transports \
  -H "Authorization: Bearer $SENDPLANE_TOKEN" -H "Content-Type: application/json" \
  --data '{
    "name": "cloudflare",
    "kind": "cloudflare",
    "account_id": "0123456789abcdef0123456789abcdef",
    "password": "<API 토큰>",
    "max_conns": 4,
    "rate_per_second": 5
  }'
```

- `password`에 API 토큰을 넣습니다. 암호화해서 저장하고 응답에는 나오지 않습니다.
- `max_conns`는 sender replica 하나가 동시에 보내는 요청 수입니다.
- Cloudflare는 초당 한도를 숫자로 공개하지 않습니다. `rate_per_second`를 낮게 잡고 시작하세요. 429를 받으면 sendplane이 스스로 속도를 줄입니다.
- `host`, `port`, `tls`, `username`은 넣지 않습니다. 넣으면 `422`입니다.
- `kind`는 나중에 바꿀 수 없습니다. 새 transport를 만들고 발신자를 옮기세요.

모든 테넌트가 함께 쓰는 transport는 설정 파일에 적습니다.

```yaml
platform:
  transports:
    - id: cloudflare
      name: Cloudflare Email Service
      kind: cloudflare
      account_id: 0123456789abcdef0123456789abcdef
      password: ${SENDPLANE_CLOUDFLARE_API_TOKEN}
      rate_per_second: 5
  senders:
    - id: transactional
      name: Transactional
      transport_id: cloudflare
      from_name: "{{ tenant.name }}"
      from_email: "no-reply@example.com"
      uses: [transactional]     # 캠페인에 쓰지 못하게 막습니다
```

### 1.4 발신 도메인과 발신자

발신 도메인을 이렇게 등록하면 DNS 진단이 Cloudflare 레코드를 검사합니다.

| 필드 | 값 |
|---|---|
| `domain` | `example.com` |
| `dkim_selector` | `cf-bounce` |
| `dkim_private_key` | 비워 둡니다. 서명은 Cloudflare가 합니다. |
| `return_path_domain` | `cf-bounce.example.com` |
| `expected_spf` | `include:_spf.mx.cloudflare.net` |

그다음 이 transport와 도메인을 쓰는 발신자를 만듭니다. `from_email`은 1.1에서 등록한 도메인의 주소여야 합니다.

SPF 진단은 `From` 도메인의 레코드를 봅니다. Cloudflare는 SPF를 `cf-bounce` 하위 도메인에 두므로, 최상위 도메인에 SPF가 없으면
진단에 경고가 나올 수 있습니다. 발신 상태 판정은 실제로 받은 메일의 인증 결과로 하므로 이 경고의 영향을 받지 않습니다.

### SMTP transport와 다른 점

| | SMTP | Cloudflare |
|---|---|---|
| Return-Path | sendplane VERP | Cloudflare가 정함 |
| Message-ID | sendplane이 만듦 | Cloudflare가 만든 값을 delivery에 저장 |
| DKIM | sendplane 또는 릴레이 | Cloudflare |
| `List-Unsubscribe` | 그대로 | `https://`와 `mailto:`만 가능. `http://`이면 헤더를 빼고 보냅니다(본문 링크는 그대로). |
| 커스텀 헤더 | sendplane 허용 목록 | 같은 목록에 더해 값은 2,048바이트, 전체는 16KB까지. 넘으면 메일이 `failed`가 됩니다. |
| `smtp_code` | SMTP 응답 코드 | 항상 비어 있음. 원인은 `error`에 있습니다. |

### 바운스와 suppression

Cloudflare로 보낸 메일의 반송 메일은 sendplane이 아니라 Cloudflare로 갑니다.

- API가 바로 알려 주는 영구 실패는 delivery가 `failed`가 됩니다.
- **접수된 뒤에 생긴 바운스와 스팸 신고는 기록되지 않습니다.** delivery는 `sent`로 남고 `delivery.bounced` 이벤트도, sendplane suppression 등록도 없습니다.
- 그 주소는 Cloudflare의 [suppression 목록](https://developers.cloudflare.com/email-service/concepts/suppressions/)에 들어갑니다. 이후 발송은 `failed`가 되고 오류에 `10205`가 남습니다.
- 목록은 Cloudflare 대시보드에서 확인하고 해제합니다.

바운스를 sendplane에서 추적해야 하면 SMTP transport를 쓰세요.

### 문제 해결

실패 원인은 delivery의 `error`에 `cloudflare: http 403: 10204 ...` 형식으로 남습니다.

| 코드 | 뜻 | 조치 |
|---|---|---|
| `10101`, `10103`, `6003` | 토큰이 틀리거나 형식이 잘못됨 | 토큰을 다시 입력합니다. 메일은 대기열에 남아 있다가 발송됩니다. |
| `10102` | 권한 없음 | 토큰에 Email Sending Write 권한을 줍니다. |
| `10000` (404) | 계정을 찾지 못함 | `account_id`를 확인합니다. |
| `10204` | 발신 도메인 미등록 | 1.1을 진행한 뒤 실패한 delivery를 재시도합니다. |
| `10205` | Cloudflare suppression 목록에 있는 주소 | 대시보드에서 확인합니다. |
| `10208` | 무료 플랜에서 인증하지 않은 주소로 발송 | Workers Paid로 바꾸거나 수신 주소를 인증합니다. |
| `10004` (429) | 속도 제한 또는 일일 한도 | 자동으로 재시도합니다. 계속되면 `rate_per_second`를 낮추거나 한도 증액을 요청합니다. |

토큰이나 계정 문제가 생기면 transport가 `unhealthy`가 됩니다. 고치면 1분쯤 뒤 다음 메일이 나가면서 정상으로 돌아옵니다.

## 2. 수신: Email Worker에서 웹훅으로

발신 상태 점검([프로브](architecture.md#11-도메인--발신-헬스-체크-루프백))은 테스트 메일을 보내고, 도착한 메일의 인증 결과를 읽어 판정합니다.
도착한 메일을 IMAP으로 읽는 대신 Cloudflare가 받아 sendplane으로 넘기게 할 수 있습니다.

```
sendplane ──(프로브 메일)──> probe@example.com
                                  │ Cloudflare Email Routing
                                  ▼
                             Email Worker
                                  │ POST /probe/inbound/sendplane (서명)
                                  ▼
                              sendplane ──> 판정
```

이 웹훅은 **프로브 메일만** 처리합니다. 바운스 메일은 받지 않습니다. SMTP transport의 바운스는 지금처럼 IMAP/POP3 바운스 메일박스로 읽습니다.

### 2.1 sendplane 설정

웹훅 시크릿을 만듭니다.

```sh
openssl rand -hex 32
```

설정 파일에 웹훅을 추가하고 control을 다시 시작합니다. 웹훅 주소는 인터넷에서 HTTPS로 접근할 수 있어야 합니다.

```yaml
probe:
  enabled: true
  hmac_key: ${SENDPLANE_PROBE_HMAC_KEY}
  webhooks:
    - provider: sendplane
      secrets:
        - ${SENDPLANE_PROBE_WEBHOOK_SECRET}
```

### 2.2 Email Routing 등록

대시보드의 **Compute > Email Service > Email Routing > Onboard Domain**에서 수신 도메인을 등록합니다.

> Email Routing은 도메인의 MX를 Cloudflare로 바꿉니다. 이미 다른 메일 서비스를 쓰는 도메인이면 하위 도메인이나 다른 도메인을 쓰세요.

### 2.3 Worker 배포

샘플은 [docs/examples/cloudflare-email-worker](examples/cloudflare-email-worker/)에 있습니다. 외부 패키지를 쓰지 않습니다.

`wrangler.jsonc`에서 두 값을 바꿉니다.

- `addresses`: 프로브를 받을 주소. 배포할 때 이 주소의 라우팅 규칙이 함께 만들어집니다(wrangler 4.113.0 이상).
- `SENDPLANE_WEBHOOK_URL`: `https://<control 주소>/probe/inbound/sendplane`

```sh
cd docs/examples/cloudflare-email-worker
npx wrangler deploy
npx wrangler secret put SENDPLANE_WEBHOOK_SECRET    # 2.1에서 만든 값
```

대시보드로 하려면 Worker를 만들어 [src/index.js](examples/cloudflare-email-worker/src/index.js)를 붙여 넣고 변수와 시크릿을 등록한 뒤,
**Email Routing > Routing Rules**에서 그 주소의 Action을 *Send to a Worker*로 지정합니다.

Worker가 하는 일은 이렇습니다.

1. 원본 메일에서 헤더만 읽습니다. `message.headers`는 이름이 같은 헤더를 하나로 합치므로 쓰지 않습니다. 판정에는 첫 번째 `Authentication-Results`와 `Received`의 순서가 필요합니다.
2. `X-Sendplane-Probe` 헤더가 없으면 아무것도 전송하지 않고 끝냅니다.
3. 헤더를 JSON으로 만들고 HMAC-SHA256으로 서명해 POST합니다.
4. 실패하면 두 번 더 시도합니다. 그래도 안 되면 오류를 던져 Cloudflare가 임시 실패(4xx)로 응답하게 하고, 보낸 서버가 나중에 다시 보냅니다.

바디와 서명 형식은 [internal/probe/README.md](../internal/probe/README.md#기본-포맷-sendplane)에 있습니다.

### 2.4 프로브 메일박스 등록

```sh
curl -X POST https://sendplane.example.com/api/v1/probe-mailboxes \
  -H "Authorization: Bearer $SENDPLANE_TOKEN" -H "Content-Type: application/json" \
  --data '{
    "name": "cloudflare",
    "kind": "webhook",
    "address": "probe@example.com",
    "authserv_id": "mx.cloudflare.net",
    "enabled": true
  }'
```

`authserv_id`는 `mx.cloudflare.net`이어야 합니다. sendplane은 이 이름이 붙은 인증 결과만 신뢰합니다.

### 2.5 확인

발신자 화면에서 프로브를 실행하고 Worker 로그를 봅니다.

```sh
npx wrangler tail sendplane-probe-inbound
```

| 로그 | 뜻 |
|---|---|
| `delivered: 200 accepted` | 정상. 콘솔에 판정이 나옵니다. |
| `delivered: 200 ignored` | 토큰이 맞지 않거나 프로브 기록이 없습니다. 웹훅이 다른 환경의 sendplane을 가리키는지 확인합니다. |
| `ignored: not a sendplane probe` | 프로브가 아닌 메일입니다. |
| `... failed: 401` | 양쪽 시크릿이 다르거나 서버 시계가 5분 넘게 어긋났습니다. |
| `... failed: 404` | `probe.enabled`가 꺼져 있거나 `webhooks` 설정이 없거나 URL이 틀렸습니다. |
| 로그 없음 | 라우팅 규칙이 없거나 메일이 도착하지 않았습니다. Email Routing의 활동 로그를 봅니다. |

시크릿을 바꿀 때는 `secrets`에 새 값을 추가해 배포하고, Worker의 시크릿을 바꾼 다음, 이전 값을 지웁니다.

### 한계

- Cloudflare가 남기는 `Received` 헤더에는 TLS 사용 여부가 없습니다. 판정에는 영향이 없고 "TLS 여부는 확인할 수 없음"으로 표시됩니다.
- 웹훅은 메일이 스팸함으로 갔는지 알 수 없습니다. 스팸 분류까지 보려면 Gmail 같은 IMAP 프로브 메일박스를 하나 더 등록하세요.
- 웹훅이 오래 실패해 메일이 반송되면 프로브 주소가 Cloudflare suppression 목록에 들어갈 수 있습니다. 복구한 뒤에도 프로브가 도착하지 않으면 목록을 확인하세요.
