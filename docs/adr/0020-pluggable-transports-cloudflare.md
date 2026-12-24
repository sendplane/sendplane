# ADR-0020: 발송 드라이버 추상화와 Cloudflare Email Service transport

- 상태: accepted
- 날짜: 2026-12-24
- 관련: [ADR-0003](0003-delivery-attempt-model.md) (에러 분류), [ADR-0008](0008-bounce-and-suppression.md) (바운스 상관관계),
  [ADR-0016](0016-probe-inbound-webhook.md) (inbound webhook), [ADR-0017](0017-platform-resources-from-config.md) (플랫폼 자원),
  [architecture.md §8 · §10](../architecture.md), [사용 가이드](../cloudflare.md)

## 맥락

`Transport` 는 SMTP 계정 하나였고, sender는 커넥션 풀을 직접 불렀습니다. Cloudflare Email Service로 보내려면
SMTP가 아니라 HTTP API(`POST /accounts/{account_id}/email/sending/send`)를 불러야 합니다.

두 경로는 메일을 넘기는 방식만 다른 것이 아닙니다. Cloudflare는 아래 헤더를 **자기가 정하고, 요청에 들어 있으면 요청 전체를 거부합니다.**

| sendplane이 하던 일 | SMTP | Cloudflare |
|---|---|---|
| `Return-Path` (VERP) | 우리가 정함 | Cloudflare의 바운스 처리기로 고정 |
| `Message-ID` | `{deliveryID}@{domain}` | Cloudflare가 생성, 응답의 `message_id` 로 알려 줌 |
| DKIM 서명 | 설정 시 우리가 서명 | Cloudflare가 서명(`cf-bounce` 선택자) |
| 임의 헤더 | 우리 허용 목록 | Cloudflare 허용 목록 + `X-*` |

## 결정

1. **`store.Transport.Kind`** (`smtp` | `cloudflare`, 빈 값 = `smtp`)를 추가합니다. Cloudflare는 `AccountID` 와
   API 토큰만 씁니다. 토큰은 기존 `Password` 컬럼에 저장합니다. 이미 행에 묶어 암호화되고(ADR-0019),
   응답에서 가려지고, `secrets rewrap` 대상이기 때문입니다.
2. **다른 kind의 필드는 422로 거부합니다.** 무시하면 아무도 접속하지 않는 호스트가 행에 남습니다(ADR-0016과 같은 규칙).
3. **`kind` 는 생성 후 바꿀 수 없습니다.** 저장된 자격증명은 한 서비스에 쓰려고 입력한 값입니다. kind를 바꿀 수 있으면
   SMTP 비밀번호가 Cloudflare로, API 토큰이 임의의 SMTP 호스트로 전송될 수 있습니다.
4. **sender는 드라이버 인터페이스만 봅니다**(`internal/sender`). 드라이버는 메시지를 자기 와이어 포맷으로 만들고
   (SMTP는 MIME, Cloudflare는 JSON), 용량을 잡고, 보내고, 실패를 기존 다섯 가지 `ErrorClass` 로 분류합니다.
   재시도, 속도 제한, 서킷, 비밀 값 제거는 드라이버 밖에 한 번만 있습니다.
5. **구조화된 `/send` 를 쓰고 `/send_raw` 는 쓰지 않습니다.**
6. **API 주소는 설정으로 노출하지 않습니다.** 테넌트가 바꿀 수 있는 주소는 토큰이 새는 통로입니다.
7. **모르는 kind를 만난 sender는 실패시키지 않고 재대기열에 넣습니다.** 이후 kind가 더 추가될 때의 롤링 업데이트를 위한 것입니다.

### 에러 분류

| Cloudflare 응답 | `ErrorClass` | 이유 |
|---|---|---|
| 200 + `delivered` / `queued` | 성공 | Cloudflare가 책임을 넘겨받음. SMTP 250과 같은 의미 |
| 200 + `permanent_bounces` | permanent | |
| 200 + `suppressed_recipients`, 400 `10205` | policy | Cloudflare suppression 목록에 있는 주소 |
| 429 (속도 제한, 일일 한도) | rate_limited | 버킷을 줄이고 재시도 |
| 401, 403 (`10102` `10105` `10203` `10207` 과 표에 없는 코드), 404, 400 `6003` | auth | 토큰·계정 문제. delivery는 `queued` 유지, transport `unhealthy` |
| 403 `10204` `10208` | policy | From 도메인 미등록, 플랜상 보낼 수 없는 수신자 |
| 408, 409, 5xx, 네트워크 | transient | |
| 그 밖의 4xx | permanent | |

`10204`(발신 도메인 미등록)를 auth로 두지 않은 이유: 공유 transport(ADR-0017)에서 테넌트 하나의 도메인 설정 실수가
릴레이 전체를 `unhealthy` 로 만들게 됩니다.

`6003` 은 발송 API 문서가 아니라 Cloudflare 공통 API의 코드로, 형식이 잘못된 인증 헤더에 400과 함께 온다고 알려져 있습니다.
일반 400으로 두면 잘못 붙여 넣은 토큰 하나로 대기 중인 메일이 모두 영구 실패합니다. 실제 계정으로 확인하지는 않았습니다.

본문을 읽을 수 없는 200은 **성공**으로 기록합니다. 이미 접수된 메일이라 다시 보내면 중복입니다.

## 기각한 대안

- **`/send_raw` 에 기존 MIME을 그대로 전달.** 코드는 가장 적게 바뀝니다. 하지만 우리 MIME에는 `Message-ID` 와
  `DKIM-Signature` 가 들어 있고, 문서는 이 엔드포인트가 그 헤더를 거부하는지 덮어쓰는지 말하지 않습니다.
- **Cloudflare의 SMTP 제출 사용.** 코드 변경은 거의 없지만 `Return-Path` 와 `Message-ID` 제약은 같고,
  바운스·suppression 결과를 구조화된 값으로 받지 못합니다.
- **`cloudflare-go` SDK.** 엔드포인트 하나를 부르려고 큰 의존성을 들이는 셈입니다. `net/http` 로 충분합니다.
- **`transport` 와 별도의 새 엔티티.** sender, 속도 제한, 서킷, 공유 자원, 콘솔이 모두 transport를 참조합니다.
  다른 것은 연결 방식뿐입니다.

## 결과

- 드라이버를 추가하려면 kind 상수, 인터페이스 구현, 필드 검증이 필요합니다.
- **접수 후에 생긴 바운스와 스팸 신고는 sendplane에 들어오지 않습니다.** DSN이 Cloudflare로 가기 때문에
  ADR-0008의 세 가지 상관관계가 모두 성립하지 않습니다. 해당 delivery는 `sent` 로 남습니다.
  Cloudflare가 그 주소를 자기 suppression 목록에 넣으므로 다음 발송은 `10205` 로 실패합니다.
- `unhealthy` 가 된 Cloudflare transport는 60초 간격의 접속 프로브로 확인하지 않습니다. 메일을 보내지 않고 토큰만
  확인할 방법이 문서에 없습니다. `StatusUntil` 이 지나면 다음 delivery가 확인 역할을 합니다(§8.3).
  또 실패하면 `StatusUntil` 을 새로 밀고, 성공하면 저장된 `unhealthy` 를 지웁니다.
- 이미 시작한 API 요청은 sender가 종료 중이어도 끝까지 기다립니다(최대 `SendTimeout`). 끊으면 접수된 메일의 응답을 잃어 중복 발송이 됩니다.
- 이 버전으로 sender를 모두 올린 **뒤에** Cloudflare transport를 만들어야 합니다. 이전 버전은 `kind` 를 모르고
  빈 호스트로 SMTP 접속을 시도합니다.

### 재검토 조건

Cloudflare는 바운스·신고 이벤트를 Queues로 발행합니다(`cf.email.sending.message.bounced` 등). sendplane의 식별자는
들어 있지 않고 `messageId` 만 있어서, 받으려면 `message_id` 로 delivery를 찾는 인덱스와 `Provider` 조회 메서드가
세 스토어 모두에 필요합니다. 문서의 이벤트 예시는 `messageId` 형식이 API 응답의 `message_id` 와 다르고,
발행 대상도 "verified destination addresses" 로 적혀 있습니다. 실제 계정에서 이 두 가지를 확인한 뒤에
바운스 어댑터(로드맵 후순위)로 추가합니다.
