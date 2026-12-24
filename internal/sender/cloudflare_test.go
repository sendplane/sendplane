package sender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sendplane/sendplane/host"
	"github.com/sendplane/sendplane/store"
)

const (
	cfAccount = "acc/1"
	cfToken   = "cf-token-good"
)

// cfErrorBody is an error response of the API. code nil is a null code.
func cfErrorBody(code any, message string) string {
	b, _ := json.Marshal(map[string]any{
		"success": false, "messages": []any{}, "result": nil,
		"errors": []any{map[string]any{"code": code, "message": message}},
	})
	return string(b)
}

// cfOKBody is a 200 response with the given result fields.
func cfOKBody(result string) string {
	return `{"success":true,"errors":[],"messages":[],"result":{` + result + `}}`
}

func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// --- encode ----------------------------------------------------------------

func cfEncode(t *testing.T, in messageInput) map[string]any {
	t.Helper()
	out, err := (&cloudflareDriver{}).encode(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if out.messageID != "" {
		t.Errorf("messageID = %q: ours never reaches the wire", out.messageID)
	}
	var got map[string]any
	if err := json.Unmarshal(out.wire, &got); err != nil {
		t.Fatalf("wire is not JSON: %v\n%s", err, out.wire)
	}
	return got
}

func TestCloudflareEncode(t *testing.T) {
	m := testMessage()
	m.FromName, m.Recipient.Name = "예제 뉴스", "김철수"
	m.Headers = map[string]string{HeaderProbe: "run/mac", "X-Empty": " "}
	got := cfEncode(t, messageInput{
		msg: m, rcpt: "user@example.org", messageID: "d1@example.com", attemptNo: 3,
		listUnsubscribe: "https://host.example/u?a=1&b=2", oneClick: true,
	})
	want := map[string]any{
		"from":     map[string]any{"address": "news@example.com", "name": "예제 뉴스"},
		"to":       []any{map[string]any{"address": "user@example.org", "name": "김철수"}},
		"reply_to": map[string]any{"address": "reply@example.com"},
		"subject":  "Hello",
		"html":     "<html><body>hi</body></html>",
		"text":     "hi",
		"headers": map[string]any{
			HeaderSendplaneID:          "t1/d1",
			HeaderAttempt:              "3",
			HeaderProbe:                "run/mac",
			"Precedence":               "bulk",
			"X-Auto-Response-Suppress": "All",
			"List-Unsubscribe":         "<https://host.example/u?a=1&b=2>",
			"List-Unsubscribe-Post":    "List-Unsubscribe=One-Click",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("body =\n%v\nwant\n%v", got, want)
	}

	// Empty parts and optional fields are left out, not sent empty.
	m = testMessage()
	m.Lane = store.LaneTransactional
	m.HTML, m.ReplyTo, m.FromName, m.Recipient.Name = " \n", "", "", ""
	got = cfEncode(t, messageInput{msg: m, rcpt: "user@example.org", attemptNo: 1})
	want = map[string]any{
		"from":    map[string]any{"address": "news@example.com"},
		"to":      []any{map[string]any{"address": "user@example.org"}},
		"subject": "Hello", "text": "hi",
		"headers": map[string]any{HeaderSendplaneID: "t1/d1", HeaderAttempt: "1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("minimal body =\n%v\nwant\n%v", got, want)
	}
}

func TestCloudflareEncodeHeaders(t *testing.T) {
	headers := func(mutate func(*messageInput)) map[string]any {
		t.Helper()
		in := messageInput{msg: testMessage(), rcpt: "user@example.org", attemptNo: 1}
		mutate(&in)
		return cfEncode(t, in)["headers"].(map[string]any)
	}

	// The caller's Precedence replaces ours whatever its case: the API
	// rejects a name that occurs twice.
	h := headers(func(in *messageInput) { in.msg.Headers["precedence"] = "list" })
	if h["precedence"] != "list" || h["Precedence"] != nil {
		t.Errorf("headers = %v, want only the caller's precedence", h)
	}
	h = headers(func(in *messageInput) { in.msg.Headers["X-A"], in.msg.Headers["x-a"] = "1", "2" })
	if (h["X-A"] == nil) == (h["x-a"] == nil) {
		t.Errorf("headers = %v, want one of the two spellings", h)
	}

	for uri, want := range map[string]any{
		"http://host.example/u":        nil,
		"tel:123":                      nil,
		"https://host.example/a b":     nil,
		"":                             nil,
		"mailto:unsub@host.example":    "<mailto:unsub@host.example>",
		"https://host.example/u?x=%20": "<https://host.example/u?x=%20>",
	} {
		h := headers(func(in *messageInput) { in.listUnsubscribe, in.oneClick = uri, true })
		if h["List-Unsubscribe"] != want {
			t.Errorf("%q: List-Unsubscribe = %v, want %v", uri, h["List-Unsubscribe"], want)
		}
		wantPost := want != nil && strings.HasPrefix(uri, "https://")
		if post := h["List-Unsubscribe-Post"] != nil; post != wantPost {
			t.Errorf("%q: List-Unsubscribe-Post present = %v", uri, post)
		}
	}
}

func TestCloudflareEncodeRecipientAndErrors(t *testing.T) {
	// A hook that rewrites the recipient does not redirect the mail, as with
	// the SMTP envelope: suppression was checked for the delivery's address.
	m := testMessage()
	m.Recipient.Email = "elsewhere@example.net"
	got := cfEncode(t, messageInput{msg: m, rcpt: "user@example.org", attemptNo: 1})
	if to := got["to"].([]any)[0].(map[string]any)["address"]; to != "user@example.org" {
		t.Errorf("to = %v, want the delivery's address", to)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*host.OutboundMessage)
		want   error // nil: any error
	}{
		{"no body", func(m *host.OutboundMessage) { m.HTML, m.Text = "", " " }, ErrNoBody},
		{"injected subject", func(m *host.OutboundMessage) { m.Subject = "a\r\nBcc: x@y" }, ErrHeaderInjection},
		{"disallowed header", func(m *host.OutboundMessage) { m.Headers["Bcc"] = "x@y" }, ErrHeaderNotAllowed},
		{"non-ASCII address", func(m *host.OutboundMessage) { m.From = "뉴스@example.com" }, nil},
	} {
		m := testMessage()
		tc.mutate(m)
		_, err := (&cloudflareDriver{}).encode(messageInput{msg: m, rcpt: "user@example.org"})
		if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// --- one exchange ----------------------------------------------------------

// cfExchange sends one message to a server that answers with h.
func cfExchange(t *testing.T, h http.HandlerFunc) (receipt, Failure) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	d := newCloudflareDriver(srv.URL, 5*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer d.close()
	s, err := d.open(context.Background(), &store.Transport{ID: "tr", AccountID: cfAccount}, cfToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	rcv, err := s.send(context.Background(), envelope{rcpt: "User@example.org"}, []byte(`{}`))
	f := Classify(err)
	s.release(f)
	return rcv, f
}

func TestCloudflareClassification(t *testing.T) {
	const p = "email.sending.error."
	cases := []struct {
		name   string
		status int
		body   string
		class  store.ErrorClass
		rule   string
	}{
		{"schema", 400, cfErrorBody(10001, p+"invalid_request_schema"), store.ErrorClassPermanent, "cloudflare.invalid_request_schema"},
		{"too big", 400, cfErrorBody(10200, p+"email.too_big"), store.ErrorClassPermanent, "cloudflare.email.too_big"},
		{"suppressed", 400, cfErrorBody(10205, p+"email.recipient_suppressed"), store.ErrorClassPolicy, "cloudflare.email.recipient_suppressed"},
		{"malformed token", 400, cfErrorBody(6003, "Invalid request headers"), store.ErrorClassAuth, "cloudflare.invalid_request_headers"},
		{"unauthorized", 401, cfErrorBody(10101, p+"authentication.unauthorized"), store.ErrorClassAuth, "cloudflare.authentication.unauthorized"},
		{"front end 401", 401, cfErrorBody(1000, "Invalid API Token"), store.ErrorClassAuth, "cloudflare.http.auth"},
		{"forbidden", 403, cfErrorBody(10102, p+"authentication.forbidden"), store.ErrorClassAuth, "cloudflare.authentication.forbidden"},
		{"not entitled", 403, cfErrorBody(10105, p+"authentication.not_entitled"), store.ErrorClassAuth, "cloudflare.authentication.not_entitled"},
		{"sending disabled", 403, cfErrorBody(10203, p+"email.sending_disabled"), store.ErrorClassAuth, "cloudflare.email.sending_disabled"},
		{"sender not configured", 403, cfErrorBody(10204, p+"email.sender_not_configured"), store.ErrorClassPolicy, "cloudflare.email.sender_not_configured"},
		{"by message, null code", 403, cfErrorBody(nil, p+"email.sender_not_configured"), store.ErrorClassPolicy, "cloudflare.email.sender_not_configured"},
		{"by code, other message", 403, cfErrorBody(10208, "upgrade your plan"), store.ErrorClassPolicy, "cloudflare.email.recipient_plan_restricted"},
		{"suspended", 403, cfErrorBody(10207, p+"email.account_suspended"), store.ErrorClassAuth, "cloudflare.email.account_suspended"},
		// The same number means something else at another status.
		{"front end 403", 403, cfErrorBody(10001, "Unable to authenticate request"), store.ErrorClassAuth, "cloudflare.http.auth"},
		{"not found", 404, cfErrorBody(10000, p+"not_found"), store.ErrorClassAuth, "cloudflare.not_found"},
		{"not ready", 409, cfErrorBody(10206, p+"email.sending_not_ready"), store.ErrorClassTransient, "cloudflare.email.sending_not_ready"},
		{"throttled", 429, cfErrorBody(10004, p+"throttled"), store.ErrorClassRateLimited, "cloudflare.throttled"},
		{"bare 429", 429, "slow down", store.ErrorClassRateLimited, "cloudflare.http.429"},
		{"internal", 500, cfErrorBody(10002, p+"internal_server"), store.ErrorClassTransient, "cloudflare.internal_server"},
		{"upstream", 503, cfErrorBody(10100, p+"authentication.upstream"), store.ErrorClassTransient, "cloudflare.authentication.upstream"},
		{"html 502", 502, "<html>bad gateway</html>", store.ErrorClassTransient, "cloudflare.http.other"},
		{"unknown 4xx", 422, cfErrorBody(1, "no"), store.ErrorClassPermanent, "cloudflare.http.4xx"},
		{"refused with a 200", 200, cfErrorBody(10004, p+"throttled"), store.ErrorClassRateLimited, "cloudflare.throttled"},
		{"refused with a 200, unknown", 200, cfErrorBody(nil, "?"), store.ErrorClassTransient, "cloudflare.http.other"},

		{"delivered", 200, cfOKBody(`"message_id":"<x@example.com>","delivered":["user@example.org"]`), store.ErrorClassNone, ""},
		{"queued", 200, cfOKBody(`"message_id":"<x@example.com>","queued":["user@example.org"]`), store.ErrorClassNone, ""},
		{"in no list", 200, cfOKBody(`"message_id":"<x@example.com>"`), store.ErrorClassNone, ""},
		{"somebody else bounced", 200, cfOKBody(`"message_id":"x@example.com","permanent_bounces":["o@example.org"]`), store.ErrorClassNone, ""},
		{"bounced", 200, cfOKBody(`"permanent_bounces":["user@EXAMPLE.org"]`), store.ErrorClassPermanent, "cloudflare.result.permanent_bounce"},
		{"on the suppression list", 200, cfOKBody(`"suppressed_recipients":["user@example.org"]`), store.ErrorClassPolicy, "cloudflare.result.suppressed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rcv, f := cfExchange(t, func(w http.ResponseWriter, _ *http.Request) { reply(w, tc.status, tc.body) })
			if f.Class != tc.class || f.Rule != tc.rule {
				t.Errorf("class %s rule %q (%s), want %s %q", f.Class, f.Rule, f.Message, tc.class, tc.rule)
			}
			if f.Code != 0 {
				t.Errorf("Code = %d, want 0: it is stored as smtp_code", f.Code)
			}
			if tc.class == store.ErrorClassNone && rcv.messageID != "x@example.com" {
				t.Errorf("messageID = %q", rcv.messageID)
			}
		})
	}
}

func TestCloudflareFailureMessage(t *testing.T) {
	_, f := cfExchange(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 429, cfErrorBody(10004, "email.sending.error.throttled"))
	})
	if want := "cloudflare: http 429: 10004 email.sending.error.throttled"; f.Message != want {
		t.Errorf("message = %q, want %q", f.Message, want)
	}
	_, f = cfExchange(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 400, cfErrorBody(10205, "email.sending.error.email.recipient_suppressed"))
	})
	if !strings.Contains(f.Message, "suppression list") {
		t.Errorf("message = %q, want it to name the suppression list", f.Message)
	}
	// The token and NUL never get into a stored text.
	_, f = cfExchange(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 401, cfErrorBody(1000, "bad header\x00 "+r.Header.Get("Authorization")))
	})
	if strings.Contains(f.Message, cfToken) || strings.Contains(f.Message, "\x00") || !strings.Contains(f.Message, "[token]") {
		t.Errorf("message = %q", f.Message)
	}
}

// An accepted message is sent, whatever is wrong with the answer.
func TestCloudflareUnreadableSuccessIsSent(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"garbage":      func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, "<html>ok</html>") },
		"empty":        func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, "") },
		"other object": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, "{}") },
		"too long": func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 200, cfOKBody(`"message_id":"`+strings.Repeat("a", cloudflareMaxResponse)+`"`))
		},
		"cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			reply(w, 200, `{"success":tr`)
		},
	} {
		rcv, f := cfExchange(t, h)
		if f.Class != store.ErrorClassNone || rcv.messageID != "" {
			t.Errorf("%s: class %s (%s), message id %q; want sent without one", name, f.Class, f.Message, rcv.messageID)
		}
	}
	// A field of an unexpected type does not hide the others.
	rcv, f := cfExchange(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, cfOKBody(`"permanent_bounces":[{"a":1}],"message_id":"<x@example.com>"`))
	})
	if f.Class != store.ErrorClassNone || rcv.messageID != "x@example.com" {
		t.Errorf("odd field: class %s, message id %q", f.Class, rcv.messageID)
	}
}

func TestCloudflareTransportFaults(t *testing.T) {
	// A redirect is not followed: it would carry the token along.
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer other.Close()
	_, f := cfExchange(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if followed.Load() || f.Class != store.ErrorClassTransient {
		t.Errorf("redirect: followed %v, class %s", followed.Load(), f.Class)
	}

	// A connection that dies is a network failure, and the text does not
	// repeat the URL with the account in it.
	_, f = cfExchange(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	if f.Class != store.ErrorClassTransient || f.Rule != "transient.connection" || strings.Contains(f.Message, "accounts") {
		t.Errorf("dropped connection: %s %s %q", f.Class, f.Rule, f.Message)
	}

	// An unusable credential is the transport's fault and asks nobody.
	d := newCloudflareDriver("http://127.0.0.1:1", time.Second, slog.Default())
	defer d.close()
	for _, tc := range []struct{ account, token string }{{"", cfToken}, {cfAccount, " \n"}, {cfAccount, "a\nb"}} {
		_, err := d.open(context.Background(), &store.Transport{ID: "tr", AccountID: tc.account}, tc.token)
		if f := Classify(err); f.Class != store.ErrorClassAuth {
			t.Errorf("account %q token %q: class %s (%v)", tc.account, tc.token, f.Class, err)
		}
	}
}

func TestSlots(t *testing.T) {
	ctx := context.Background()
	short := func() context.Context {
		c, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		t.Cleanup(cancel)
		return c
	}
	var s slots
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.acquire(ctx, 1, 1))
	if err := s.acquire(short(), 1, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("over the limit: %v", err)
	}
	// A newer row raises the limit, an older one does not lower it again.
	must(s.acquire(ctx, 2, 2))
	if err := s.acquire(short(), 9, 1); err == nil {
		t.Fatal("a stale row changed the limit")
	}
	// Lowered to one: both have to be given back before there is room.
	if err := s.acquire(short(), 1, 3); err == nil {
		t.Fatal("acquired over the lowered limit")
	}
	s.release()
	if err := s.acquire(short(), 1, 3); err == nil {
		t.Fatal("acquired while the older session still holds the only slot")
	}
	s.release()
	must(s.acquire(ctx, 1, 3))
	s.release()
	if s.inUse != 0 || len(s.waiting) != 0 {
		t.Fatalf("leaked: in use %d, waiting %d", s.inUse, len(s.waiting))
	}
}

// --- through the Sender ----------------------------------------------------

type cfRequest struct {
	path, method string
	header       http.Header
	body         cloudflareMessage
}

// cfServer is a stand-in for the API that records what it was sent.
type cfServer struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []cfRequest
}

func (s *cfServer) requests() []cfRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]cfRequest(nil), s.reqs...)
}

func newCFServer(t *testing.T, h http.HandlerFunc) *cfServer {
	t.Helper()
	s := &cfServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := cfRequest{path: r.URL.EscapedPath(), method: r.Method, header: r.Header.Clone()}
		if err := json.NewDecoder(r.Body).Decode(&req.body); err != nil {
			t.Errorf("request body: %v", err)
		}
		s.mu.Lock()
		s.reqs = append(s.reqs, req)
		s.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// updateTransport edits the fixture's transport, retrying when the sender
// wrote a status in between.
func (f *fixture) updateTransport(mutate func(*store.Transport)) {
	f.t.Helper()
	var err error
	for i := 0; i < 20; i++ {
		tr := f.transport()
		mutate(tr)
		if err = f.st.Transports().Update(context.Background(), tr); err == nil {
			return
		}
	}
	f.t.Fatalf("updating the transport: %v", err)
}

func (f *fixture) transport() *store.Transport {
	f.t.Helper()
	tr, err := f.st.Transports().Get(context.Background(), f.transportID)
	if err != nil {
		f.t.Fatal(err)
	}
	return tr
}

func (f *fixture) useCloudflare() {
	f.t.Helper()
	f.updateTransport(func(tr *store.Transport) {
		tr.Kind = store.TransportCloudflare
		tr.Host, tr.Port, tr.TLS = "", 0, ""
		tr.AccountID, tr.Password = cfAccount, []byte(cfToken)
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestCloudflareDeliveryIsSent(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.useCloudflare()
	srv := newCFServer(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, cfOKBody(`"message_id":"<provider-1@example.com>","queued":["single@example.org"]`))
	})
	id := f.insertOne(nil)
	stop := f.runSenders(1, func(c *Config) { c.cloudflareBaseURL = srv.URL })
	ok := f.waitTerminal([]string{id}, 20*time.Second)
	stop()

	d := f.get(id)
	if !ok || d.Status != store.DeliverySent || d.AttemptCount != 0 || d.LastSMTPCode != 0 {
		t.Fatalf("delivery = %s, attempts %d, code %d, %q", d.Status, d.AttemptCount, d.LastSMTPCode, d.LastError)
	}
	if d.MessageID != "provider-1@example.com" {
		t.Errorf("MessageID = %q, want the provider's", d.MessageID)
	}
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.method != "POST" || r.path != "/accounts/acc%2F1/email/sending/send" {
		t.Errorf("request = %s %s", r.method, r.path)
	}
	if got := r.header.Get("Authorization"); got != "Bearer "+cfToken {
		t.Errorf("Authorization = %q", got)
	}
	if got := r.header.Get("User-Agent"); got != "sendplane" {
		t.Errorf("User-Agent = %q", got)
	}
	if r.body.To[0].Address != d.Email || r.body.From.Address != "news@example.com" || r.body.Subject != "Hello Single" {
		t.Errorf("body = %+v", r.body)
	}
	if !strings.Contains(r.body.HTML, "/t/o/") || !strings.Contains(r.body.Headers["List-Unsubscribe"], "/t/u/") {
		t.Errorf("tracking or unsubscribe is missing: %+v", r.body)
	}
	if n := len(f.chaos.Messages()); n != 0 {
		t.Errorf("the SMTP relay saw %d messages", n)
	}
}

func TestCloudflareDeliveryOutcomes(t *testing.T) {
	throttled := cfErrorBody(10004, "email.sending.error.throttled")
	for _, tc := range []struct {
		name     string
		first    func(w http.ResponseWriter, rcpt string)
		status   store.DeliveryStatus
		class    store.ErrorClass
		attempts int
		requests int
	}{
		{"429 then accepted", func(w http.ResponseWriter, _ string) { reply(w, 429, throttled) },
			store.DeliverySent, store.ErrorClassNone, 1, 2},
		{"bounced on a 200", func(w http.ResponseWriter, rcpt string) {
			reply(w, 200, cfOKBody(`"message_id":"<x@y>","permanent_bounces":["`+strings.ToUpper(rcpt)+`"]`))
		}, store.DeliveryFailed, store.ErrorClassPermanent, 0, 1},
		{"garbage on a 200", func(w http.ResponseWriter, _ string) { reply(w, 200, "garbage") },
			store.DeliverySent, store.ErrorClassNone, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.useCloudflare()
			id := f.insertOne(nil)
			rcpt := f.get(id).Email
			var n atomic.Int32
			srv := newCFServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if n.Add(1) == 1 {
					tc.first(w, rcpt)
					return
				}
				reply(w, 200, cfOKBody(""))
			})
			stop := f.runSenders(1, func(c *Config) { c.cloudflareBaseURL = srv.URL })
			ok := f.waitTerminal([]string{id}, 20*time.Second)
			stop()
			d := f.get(id)
			if !ok || d.Status != tc.status || d.LastErrorClass != tc.class || d.AttemptCount != tc.attempts {
				t.Errorf("delivery = %s %s attempts %d (%s), want %s %s %d",
					d.Status, d.LastErrorClass, d.AttemptCount, d.LastError, tc.status, tc.class, tc.attempts)
			}
			if got := len(srv.requests()); got != tc.requests {
				t.Errorf("%d requests, want %d", got, tc.requests)
			}
			if d.LastSMTPCode != 0 {
				t.Errorf("smtp code = %d", d.LastSMTPCode)
			}
		})
	}
}

// The API has no probe, so the whole recovery of a bad token rests on
// StatusUntil: while the token is bad one window lets a delivery or so
// through, and once it is fixed the next one goes out and clears the status.
func TestCloudflareRecoversFromABadToken(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.useCloudflare()
	f.updateTransport(func(tr *store.Transport) { tr.Password = []byte("cf-token-bad") })
	srv := newCFServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+cfToken {
			reply(w, 401, cfErrorBody(10101, "email.sending.error.authentication.unauthorized"))
			return
		}
		reply(w, 200, cfOKBody(`"message_id":"<x@example.com>"`))
	})
	ids := f.insert(5)
	const window = 200 * time.Millisecond
	stop := f.runSenders(1, func(c *Config) {
		c.cloudflareBaseURL = srv.URL
		c.Lanes = map[store.Lane]int{store.LaneBulk: 1}
		c.TransportFailThreshold = 2
		c.TransportProbeInterval = window
		c.AuthRetryAfter = 5 * time.Millisecond
		c.CampaignRefresh = 10 * time.Millisecond // also the probe tick
		c.TenantCacheTTL = 10 * time.Millisecond
	})
	defer stop()
	eventually(t, "transport unhealthy", func() bool { return f.transport().Status == store.TransportUnhealthy })

	// Over the next windows the transport is never called recovered, and the
	// queue is not thrown at an API that refuses it. Without a new window per
	// failed try this would be a request every few milliseconds.
	before, start := len(srv.requests()), time.Now()
	for time.Since(start) < 5*window {
		if st := f.transport().Status; st != store.TransportUnhealthy {
			t.Fatalf("status = %s while the token is still bad", st)
		}
		time.Sleep(2 * time.Millisecond)
	}
	tried := len(srv.requests()) - before
	if tried == 0 {
		t.Error("no delivery was let through as a probe")
	}
	if tried > 12 {
		t.Errorf("%d requests in 5 windows, want about one each", tried)
	}
	for _, id := range ids {
		if d := f.get(id); d.Status != store.DeliveryQueued && d.Status != store.DeliveryLeased || d.AttemptCount != 0 {
			t.Errorf("delivery = %s, attempts %d; want queued and none consumed", d.Status, d.AttemptCount)
		}
	}

	f.updateTransport(func(tr *store.Transport) { tr.Password = []byte(cfToken) })
	if !f.waitTerminal(ids, 20*time.Second) {
		t.Fatal("the deliveries were not sent after the token was fixed")
	}
	stop()
	for _, id := range ids {
		if d := f.get(id); d.Status != store.DeliverySent || d.AttemptCount != 0 {
			t.Errorf("delivery = %s, attempts %d (%s)", d.Status, d.AttemptCount, d.LastError)
		}
	}
	if tr := f.transport(); tr.Status != store.TransportHealthy || !tr.StatusUntil.IsZero() {
		t.Errorf("transport = %s until %v, want healthy", tr.Status, tr.StatusUntil)
	}
}

// A sender that starts after the status was written has a clean circuit of its
// own, and still has to clear the stored one.
func TestCloudflareRestartedSenderClearsTheStatus(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.useCloudflare()
	f.updateTransport(func(tr *store.Transport) {
		tr.Status, tr.StatusReason = store.TransportUnhealthy, "401"
		tr.StatusUntil = time.Now().Add(-time.Second)
	})
	srv := newCFServer(t, func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, cfOKBody("")) })
	id := f.insertOne(nil)
	stop := f.runSenders(1, func(c *Config) { c.cloudflareBaseURL = srv.URL })
	ok := f.waitTerminal([]string{id}, 20*time.Second)
	stop()
	if !ok || f.get(id).Status != store.DeliverySent {
		t.Fatalf("delivery = %s", f.get(id).Status)
	}
	if tr := f.transport(); tr.Status != store.TransportHealthy {
		t.Errorf("transport = %s, want healthy", tr.Status)
	}
}

func TestCloudflareSensitiveErrorIsRedacted(t *testing.T) {
	f := newSensitiveFixture(t, fixtureOptions{})
	f.useCloudflare()
	f.updateTransport(func(tr *store.Transport) {
		tr.Password = f.cipher.seal(t, cfToken, store.TransportPasswordContext(tr))
	})
	srv := newCFServer(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 400, cfErrorBody(10202, "email.sending.error.email.invalid: Your code is "+otpCode))
	})
	id := f.insertSensitive(f.version(""), nil)
	f.run([]string{id}, func(c *Config) { c.cloudflareBaseURL = srv.URL })

	d := f.get(id)
	if d.Status != store.DeliveryFailed || !strings.Contains(d.LastError, redactedSecret) {
		t.Errorf("delivery = %s %q, want failed with the secret redacted", d.Status, d.LastError)
	}
	stored := d.LastError
	for _, a := range f.attempts(id) {
		stored += "\n" + a.Error
	}
	if all := stored + f.logs.String(); strings.Contains(all, otpCode) || strings.Contains(all, cfToken) {
		t.Errorf("a secret was stored or logged:\n%s", all)
	}
	if reqs := srv.requests(); len(reqs) != 1 || !strings.Contains(reqs[0].body.HTML, otpCode) {
		t.Errorf("requests = %+v, want one carrying the code", reqs)
	}
}

func TestCloudflareConcurrencyIsBounded(t *testing.T) {
	f := newFixture(t, fixtureOptions{maxConns: 2})
	f.useCloudflare()
	var now, peak atomic.Int32
	srv := newCFServer(t, func(w http.ResponseWriter, _ *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		reply(w, 200, cfOKBody(""))
	})
	ids := f.insert(20)
	stop := f.runSenders(1, func(c *Config) { c.cloudflareBaseURL = srv.URL })
	ok := f.waitTerminal(ids, 20*time.Second)
	stop()
	if !ok {
		t.Fatal("deliveries did not finish")
	}
	if p := peak.Load(); p != 2 {
		t.Errorf("peak concurrency = %d with 8 workers, want MaxConns = 2", p)
	}
}

// Stopping the sender does not abandon a request: the message may already be
// accepted, and the retry would deliver it twice.
func TestCloudflareShutdownFinishesTheRequest(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.useCloudflare()
	started := make(chan struct{}, 1)
	srv := newCFServer(t, func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		time.Sleep(50 * time.Millisecond)
		reply(w, 200, cfOKBody(`"message_id":"<x@example.com>"`))
	})
	id := f.insertOne(nil)
	stop := f.runSenders(1, func(c *Config) { c.cloudflareBaseURL = srv.URL })
	<-started
	stop()
	if d := f.get(id); d.Status != store.DeliverySent || d.MessageID != "x@example.com" {
		t.Errorf("delivery = %s %q (%s), want sent", d.Status, d.MessageID, d.LastError)
	}
}

// An older replica that meets a newer transport kind leaves the delivery for
// a replica that can send it.
func TestUnknownTransportKindStaysQueued(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.updateTransport(func(tr *store.Transport) { tr.Kind = "carrier-pigeon" })
	id := f.insertOne(nil)
	stop := f.runSenders(1, func(c *Config) {
		c.Hooks.BeforeSend = func(context.Context, *host.OutboundMessage) error {
			return fmt.Errorf("the message must not get this far")
		}
	})
	eventually(t, "the delivery to be requeued", func() bool { return f.get(id).LastError != "" })
	stop()
	d := f.get(id)
	if d.Status != store.DeliveryQueued || d.AttemptCount != 0 || !strings.Contains(d.LastError, "carrier-pigeon") {
		t.Errorf("delivery = %s, attempts %d, %q; want queued", d.Status, d.AttemptCount, d.LastError)
	}
	if !d.NextAttemptAt.After(time.Now()) {
		t.Errorf("NextAttemptAt = %v, want later", d.NextAttemptAt)
	}
}
