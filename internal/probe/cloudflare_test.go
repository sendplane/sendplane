package probe

import (
	"strings"
	"testing"
	"time"

	"github.com/sendplane/sendplane/store"
)

// cloudflareHeaders is the header block Cloudflare Email Routing hands to an
// Email Worker, with the names replaced. Its Received header has no "with"
// clause: Cloudflare does not record the protocol of the hop at all.
func cloudflareHeaders(received string) Headers {
	return HeadersFromMap(map[string][]string{
		"authentication-results": {
			"mx.cloudflare.net; dkim=pass header.d=example.com header.s=sp1 header.b=AJYeafyw; " +
				"dmarc=pass header.from=example.com policy.dmarc=reject; " +
				"spf=pass (mx.cloudflare.net: domain of b@example.com designates 203.0.113.7 as permitted sender) " +
				"smtp.helo=mail.example.com smtp.mailfrom=b@example.com; arc=none smtp.remote-ip=203.0.113.7",
		},
		"received": {received},
	})
}

func TestVerdictOfMailReceivedByCloudflare(t *testing.T) {
	const tail = "by cloudflare-email.net (cloudflare) id spFzul9PdGbB for <probe@example.net>; " +
		"Sat, 26 Sep 2026 14:44:33 +0000"
	box := &store.ProbeMailbox{Kind: store.ProbeMailboxWebhook, AuthServID: "mx.cloudflare.net"}

	for _, tc := range []struct {
		name, received string
		want           store.HealthStatus
		reason         string
	}{
		{
			name:     "no protocol recorded is unknown, not plaintext",
			received: "from mail.example.com (203.0.113.7) " + tail,
			want:     store.HealthGreen, reason: "TLS 여부",
		}, {
			name:     "a plaintext protocol is still a downgrade",
			received: "from mail.example.com (203.0.113.7) with ESMTP " + tail,
			want:     store.HealthYellow, reason: "TLS 없이",
		}, {
			name:     "a TLS protocol is TLS",
			received: "from mail.example.com (203.0.113.7) with ESMTPS " + tail,
			want:     store.HealthGreen, reason: "pass, TLS",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := Observe(Evidence{Mailbox: box, Headers: cloudflareHeaders(tc.received)}, time.Now())
			got, reason := Verdict(obs)
			if got != tc.want || !strings.Contains(reason, tc.reason) {
				t.Errorf("Verdict = %v %q, want %v containing %q", got, reason, tc.want, tc.reason)
			}
		})
	}
}
