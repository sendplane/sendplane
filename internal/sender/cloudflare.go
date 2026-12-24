package sender

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sendplane/sendplane/store"
)

const (
	cloudflareBaseURL = "https://api.cloudflare.com/client/v4"
	// cloudflareMaxConns is the concurrency of a transport that configures
	// none, the same as the SMTP pool's.
	cloudflareMaxConns = 4
	// cloudflareSendTimeout applies when Config.SendTimeout is not set.
	cloudflareSendTimeout = 2 * time.Minute
	// cloudflareMaxResponse caps how much of a response is read. The answer to
	// a send for one recipient is a few hundred bytes, and what an error says
	// is stored with the delivery, so there is no reason to accept more.
	cloudflareMaxResponse = 64 << 10
)

// cloudflareDriver is the driver of store.TransportCloudflare: the Email
// Service REST API (ADR-0020).
//
// Cloudflare builds the MIME message itself and controls Return-Path,
// Message-ID, Date and the DKIM signature: naming any of them in the request
// rejects it. So the VERP return path, our Message-ID and the sending domain's
// DKIM key do not apply here, and a bounce is correlated by X-Sendplane-ID or
// by the Message-ID that Cloudflare returns.
//
// It has no probe (prober): the API offers no call that proves a token can
// send without sending.
type cloudflareDriver struct {
	baseURL string
	timeout time.Duration
	client  *http.Client
	log     *slog.Logger

	mu sync.Mutex
	// slots bounds the concurrent requests per transport ID.
	slots map[string]*slots
}

func newCloudflareDriver(baseURL string, timeout time.Duration, log *slog.Logger) *cloudflareDriver {
	if baseURL == "" {
		baseURL = cloudflareBaseURL
	}
	if timeout <= 0 {
		timeout = cloudflareSendTimeout
	}
	// Not http.DefaultTransport: the process belongs to the host, which may
	// have wrapped it, and close must not touch its idle connections.
	rt := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		// The default of two would reconnect all the time, because every
		// request goes to the same host.
		MaxIdleConnsPerHost: 32,
	}
	return &cloudflareDriver{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		timeout: timeout,
		client: &http.Client{
			Transport: rt,
			// A redirect is an answer, not an instruction: following it could
			// take the bearer token and the message somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log:   log,
		slots: map[string]*slots{},
	}
}

// --- the request ---------------------------------------------------------

type cloudflareAddress struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

// cloudflareMessage is the request body. The API rejects unknown fields.
type cloudflareMessage struct {
	From    cloudflareAddress   `json:"from"`
	To      []cloudflareAddress `json:"to"`
	ReplyTo *cloudflareAddress  `json:"reply_to,omitempty"`
	Subject string              `json:"subject"`
	HTML    string              `json:"html,omitempty"`
	Text    string              `json:"text,omitempty"`
	Headers map[string]string   `json:"headers"`
}

func (d *cloudflareDriver) encode(in messageInput) (encoded, error) {
	m := in.msg
	if err := checkSendable(m); err != nil {
		return encoded{}, err
	}
	from, err := cloudflareAddressOf("from", m.From, m.FromName)
	if err != nil {
		return encoded{}, err
	}
	to, err := cloudflareAddressOf("to", in.rcpt, m.Recipient.Name)
	if err != nil {
		return encoded{}, err
	}
	body := cloudflareMessage{
		From: from, To: []cloudflareAddress{to},
		Subject: m.Subject, Headers: cloudflareHeaders(in),
	}
	if m.ReplyTo != "" {
		replyTo, err := cloudflareAddressOf("reply-to", m.ReplyTo, "")
		if err != nil {
			return encoded{}, err
		}
		body.ReplyTo = &replyTo
	}
	// A part that is only whitespace is no part, as in the MIME form.
	if strings.TrimSpace(m.HTML) != "" {
		body.HTML = m.HTML
	}
	if strings.TrimSpace(m.Text) != "" {
		body.Text = m.Text
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// The default escapes every "<" of the HTML part into six bytes.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		return encoded{}, fmt.Errorf("sender: cloudflare message: %w", err)
	}
	return encoded{wire: buf.Bytes()}, nil
}

// cloudflareAddressOf splits an address into the two fields of the API. The
// MIME form accepts `Name <addr>` in an address field, so this does too; an
// explicit name wins. The name is sent as UTF-8, the address has to be ASCII.
func cloudflareAddressOf(field, addr, name string) (cloudflareAddress, error) {
	a, err := mail.ParseAddress(addr)
	if err != nil {
		return cloudflareAddress{}, fmt.Errorf("sender: %s: %w", field, err)
	}
	if strings.ContainsFunc(a.Address, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return cloudflareAddress{}, fmt.Errorf("sender: %s: cloudflare accepts ASCII addresses only: %q", field, a.Address)
	}
	if name == "" {
		name = a.Name
	}
	return cloudflareAddress{Address: a.Address, Name: name}, nil
}

// cloudflareHeaders is the header set of the MIME form minus what Cloudflare
// controls. One header it does not accept rejects the whole message, so
// anything that would (an empty value, a name twice in different case, an
// unusable List-Unsubscribe) is left out rather than losing the mail.
func cloudflareHeaders(in messageInput) map[string]string {
	m := in.msg
	h := map[string]string{
		HeaderSendplaneID: m.TenantID + "/" + m.DeliveryID,
		HeaderAttempt:     strconv.Itoa(in.attemptNo),
	}
	if m.Lane == store.LaneBulk {
		// What go-mail's SetBulk writes.
		h["Precedence"] = "bulk"
		h["X-Auto-Response-Suppress"] = "All"
	}
	if uri := in.listUnsubscribe; cloudflareUnsubscribeURI(uri) {
		h["List-Unsubscribe"] = "<" + uri + ">"
		if in.oneClick && strings.HasPrefix(uri, "https://") {
			h["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
		}
	}

	names := make([]string, 0, len(m.Headers))
	for name := range m.Headers {
		names = append(names, name)
	}
	sort.Strings(names) // so that of two spellings the same one always wins
	for _, name := range names {
		value := m.Headers[name]
		if strings.TrimSpace(value) == "" {
			continue
		}
		for existing := range h {
			if strings.EqualFold(existing, name) {
				delete(h, existing)
			}
		}
		h[name] = value
	}
	return h
}

// cloudflareUnsubscribeURI reports whether the API accepts a URI in
// List-Unsubscribe: https or mailto. The link in the body is not affected.
func cloudflareUnsubscribeURI(uri string) bool {
	if uri == "" || strings.ContainsFunc(uri, func(r rune) bool {
		return r <= 0x20 || r > 0x7e || r == '<' || r == '>'
	}) {
		return false
	}
	return strings.HasPrefix(uri, "https://") || strings.HasPrefix(uri, "mailto:")
}

// --- capacity ------------------------------------------------------------

func (d *cloudflareDriver) open(ctx context.Context, tr *store.Transport, secret string) (session, error) {
	// A pasted token often ends in a newline.
	token := strings.TrimSpace(secret)
	// Without a usable credential there is nothing to ask the API, and its
	// answer could be a 400, which would fail the delivery for a mistake in
	// the transport.
	if tr.AccountID == "" || token == "" ||
		strings.ContainsFunc(token, func(r rune) bool { return r <= 0x20 || r > 0x7e }) {
		return nil, &classifiedError{Failure{
			Class: store.ErrorClassAuth, Rule: "cloudflare.config",
			Message: "cloudflare: the account ID or API token is missing or malformed",
		}}
	}
	d.mu.Lock()
	sl, ok := d.slots[tr.ID]
	if !ok {
		sl = &slots{}
		d.slots[tr.ID] = sl
	}
	d.mu.Unlock()

	limit := tr.MaxConns
	if limit <= 0 {
		limit = cloudflareMaxConns
	}
	if err := sl.acquire(ctx, limit, tr.Version); err != nil {
		return nil, err
	}
	return &cloudflareSession{d: d, slots: sl, transportID: tr.ID, accountID: tr.AccountID, token: token}, nil
}

// closeTransport has nothing to drop: the credential travels with each
// request, so an open HTTP connection is not tied to a transport.
func (d *cloudflareDriver) closeTransport(string) {}

func (d *cloudflareDriver) close() { d.client.CloseIdleConnections() }

// slots is a counting semaphore whose limit follows the transport row, so an
// edited MaxConns applies without a restart. After the limit was lowered,
// sessions over it finish and nothing new starts until they have.
type slots struct {
	mu sync.Mutex
	// version is the transport row version limit was read from.
	version int64
	limit   int
	inUse   int
	waiting []chan struct{}
}

// acquire takes a slot, first come first served. limit is taken from the
// newest row seen: replicas of the row in different caches can be older.
func (s *slots) acquire(ctx context.Context, limit int, version int64) error {
	s.mu.Lock()
	if s.limit == 0 || version > s.version {
		s.limit, s.version = limit, version
	}
	ready := make(chan struct{})
	s.waiting = append(s.waiting, ready)
	s.grant()
	s.mu.Unlock()

	select {
	case <-ready:
		return nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, w := range s.waiting {
		if w == ready {
			s.waiting = append(s.waiting[:i], s.waiting[i+1:]...)
			return ctx.Err()
		}
	}
	// Granted at the same moment: pass the slot on.
	s.inUse--
	s.grant()
	return ctx.Err()
}

func (s *slots) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inUse--
	s.grant()
}

// grant wakes waiters while there is room. s.mu is held.
func (s *slots) grant() {
	for len(s.waiting) > 0 && s.inUse < s.limit {
		s.inUse++
		close(s.waiting[0])
		s.waiting = s.waiting[1:]
	}
}

// --- the exchange --------------------------------------------------------

type cloudflareSession struct {
	d           *cloudflareDriver
	slots       *slots
	transportID string
	accountID   string
	token       string
}

func (s *cloudflareSession) release(Failure) { s.slots.release() }

func (s *cloudflareSession) send(ctx context.Context, env envelope, wire []byte) (receipt, error) {
	// Like an SMTP transaction, a request that has started is finished even
	// while the sender shuts down. Cancelling it would not take the message
	// back, it would only lose the answer, and the retry would send it twice.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.d.timeout)
	defer cancel()

	u := s.d.baseURL + "/accounts/" + url.PathEscape(s.accountID) + "/email/sending/send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(wire))
	if err != nil {
		return receipt{}, fmt.Errorf("cloudflare: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sendplane")

	resp, err := s.d.client.Do(req)
	if err != nil {
		// Only the cause: the text of a url.Error repeats the URL, and with it
		// the account ID, into every delivery's error.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return receipt{}, fmt.Errorf("cloudflare: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, cloudflareMaxResponse))

	// Decoding is best effort: encoding/json fills in what fits even when one
	// field has an unexpected type, and nothing when the body is not JSON.
	var r cloudflareResponse
	err = errors.Join(readErr, json.Unmarshal(body, &r))

	if resp.StatusCode < 200 || resp.StatusCode > 299 || r.Success != nil && !*r.Success {
		return receipt{}, s.refused(cloudflareFailure(resp.StatusCode, r.Errors))
	}
	if r.Success == nil || err != nil {
		// Accepted, but the answer is unreadable. Sending again to get a
		// better one would deliver the message twice.
		s.d.log.Warn("sendplane: cloudflare accepted a message with an unreadable response",
			"delivery", env.deliveryID, "transport", s.transportID, "status", resp.StatusCode, "err", err)
	}
	switch {
	case containsAddress(r.Result.PermanentBounces, env.rcpt):
		return receipt{}, s.refused(Failure{
			Class: store.ErrorClassPermanent, Rule: "cloudflare.result.permanent_bounce",
			Message: "cloudflare: the recipient permanently bounced",
		})
	case containsAddress(r.Result.SuppressedRecipients, env.rcpt):
		return receipt{}, s.refused(Failure{
			Class: store.ErrorClassPolicy, Rule: "cloudflare.result.suppressed",
			Message: "cloudflare: " + cloudflareSuppressedNote,
		})
	}
	return receipt{messageID: strings.Trim(strings.TrimSpace(storable(r.Result.MessageID)), "<>")}, nil
}

// refused makes a classified failure an error. The token is removed first: the
// text is stored and logged, and it quotes what somebody else's service said.
func (s *cloudflareSession) refused(f Failure) error {
	f.Message = strings.ReplaceAll(storable(f.Message), s.token, "[token]")
	return &classifiedError{f}
}

// storable drops NUL, which JSON can carry and a PostgreSQL text column
// refuses: one such answer would fail the commit of a whole result batch.
func storable(s string) string { return strings.ReplaceAll(s, "\x00", "") }

func containsAddress(list []string, addr string) bool {
	for _, a := range list {
		if strings.EqualFold(strings.TrimSpace(a), addr) {
			return true
		}
	}
	return false
}

// --- the response --------------------------------------------------------

type cloudflareResponse struct {
	// Success is a pointer so that a body without it (not the API's answer)
	// is not mistaken for a refusal.
	Success *bool             `json:"success"`
	Errors  []cloudflareError `json:"errors"`
	Result  struct {
		MessageID            string   `json:"message_id"`
		PermanentBounces     []string `json:"permanent_bounces"`
		SuppressedRecipients []string `json:"suppressed_recipients"`
	} `json:"result"`
}

// cloudflareError is one entry of `errors`. Code may be null, which is 0 here.
type cloudflareError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const cloudflareSuppressedNote = "the address is on Cloudflare's suppression list"

// cloudflareRule is one documented error of the send endpoint.
type cloudflareRule struct {
	status int
	code   int
	// name is the error message without its "email.sending.error." prefix.
	name  string
	class store.ErrorClass
}

// cloudflareRules maps the documented errors to classes. What it does not list
// is classified by HTTP status.
//
// The line between auth and policy is who has to fix it. auth takes the
// transport out of rotation for everybody who uses it, so it is only for the
// account and its token. sender_not_configured and recipient_plan_restricted
// are about one From domain or one recipient: with auth, one tenant's domain
// would stop a shared transport for all of them.
var cloudflareRules = []cloudflareRule{
	{400, 10001, "invalid_request_schema", store.ErrorClassPermanent},
	{400, 10200, "email.too_big", store.ErrorClassPermanent},
	{400, 10201, "email.no_content_length", store.ErrorClassPermanent},
	{400, 10202, "email.invalid", store.ErrorClassPermanent},
	{400, 10205, "email.recipient_suppressed", store.ErrorClassPolicy},
	{401, 10101, "authentication.unauthorized", store.ErrorClassAuth},
	{401, 10103, "authentication.bad_token_type", store.ErrorClassAuth},
	{403, 10102, "authentication.forbidden", store.ErrorClassAuth},
	{403, 10105, "authentication.not_entitled", store.ErrorClassAuth},
	{403, 10203, "email.sending_disabled", store.ErrorClassAuth},
	{403, 10204, "email.sender_not_configured", store.ErrorClassPolicy},
	{403, 10207, "email.account_suspended", store.ErrorClassAuth},
	{403, 10208, "email.recipient_plan_restricted", store.ErrorClassPolicy},
	{404, 10000, "not_found", store.ErrorClassAuth},
	{409, 10206, "email.sending_not_ready", store.ErrorClassTransient},
	{429, 10004, "throttled", store.ErrorClassRateLimited},
	{500, 10002, "internal_server", store.ErrorClassTransient},
	{503, 10100, "authentication.upstream", store.ErrorClassTransient},
	// Not an error of the send endpoint but of the API in front of it: a
	// malformed credential header. It comes as a 400, which would otherwise
	// fail every delivery sent with a mistyped token.
	{400, 6003, "invalid_request_headers", store.ErrorClassAuth},
}

// match compares the name, or the number together with the status: the API in
// front of the send endpoint uses the same numbers for other errors. A 200
// with success:false has no status to compare.
func (r cloudflareRule) match(status int, e cloudflareError) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(e.Message), " ")
	name = strings.TrimPrefix(strings.TrimSuffix(name, ":"), "email.sending.error.")
	if name == r.name {
		return true
	}
	return e.Code == r.code && (status == r.status || status/100 == 2)
}

// cloudflareFailure classifies a refused request.
func cloudflareFailure(status int, errs []cloudflareError) Failure {
	f := Failure{}
	var said []string
	for _, e := range errs {
		text := strings.TrimSpace(e.Message)
		if e.Code != 0 {
			text = strings.TrimSpace(strconv.Itoa(e.Code) + " " + text)
		}
		for _, r := range cloudflareRules {
			if !r.match(status, e) {
				continue
			}
			if f.Rule == "" {
				f.Class, f.Rule = r.class, "cloudflare."+r.name
			}
			if r.code == 10205 {
				text += " (" + cloudflareSuppressedNote + ")"
			}
			break
		}
		if text != "" {
			said = append(said, text)
		}
	}
	if f.Rule == "" {
		f.Class, f.Rule = cloudflareStatusClass(status)
	}
	f.Message = "cloudflare: http " + strconv.Itoa(status)
	if len(said) > 0 {
		f.Message += ": " + strings.Join(said, "; ")
	}
	return f
}

func cloudflareStatusClass(status int) (store.ErrorClass, string) {
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden,
		status == http.StatusNotFound: // a wrong account ID
		return store.ErrorClassAuth, "cloudflare.http.auth"
	case status == http.StatusTooManyRequests:
		return store.ErrorClassRateLimited, "cloudflare.http.429"
	case status == http.StatusConflict, status == http.StatusRequestTimeout:
		return store.ErrorClassTransient, "cloudflare.http.retry"
	case status >= 400 && status < 500:
		return store.ErrorClassPermanent, "cloudflare.http.4xx"
	default:
		// 5xx, a redirect, or success:false without an error anybody knows.
		return store.ErrorClassTransient, "cloudflare.http.other"
	}
}
