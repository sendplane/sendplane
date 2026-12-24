package store

import (
	"context"
	"time"
)

// TLSMode is how a transport negotiates TLS.
type TLSMode string

const (
	TLSNone     TLSMode = "none"
	TLSSTARTTLS TLSMode = "starttls"
	TLSImplicit TLSMode = "tls"
)

// TransportKind is the protocol a transport hands mail over with (ADR-0020).
type TransportKind string

const (
	// TransportSMTP is an SMTP relay or MX. It is the default: a row written
	// before the kind existed has an empty kind and is one of these.
	TransportSMTP TransportKind = "smtp"
	// TransportCloudflare is the Cloudflare Email Service REST API.
	TransportCloudflare TransportKind = "cloudflare"
)

// Normalized maps the empty kind to TransportSMTP.
func (k TransportKind) Normalized() TransportKind {
	if k == "" {
		return TransportSMTP
	}
	return k
}

// Valid reports whether k is a kind this version knows. Empty is valid.
func (k TransportKind) Valid() bool {
	switch k.Normalized() {
	case TransportSMTP, TransportCloudflare:
		return true
	}
	return false
}

// Transport is an account mail is handed over to: an SMTP relay or a provider
// API, depending on Kind.
type Transport struct {
	ID       string
	TenantID string
	Name     string

	// Kind selects which of the fields below mean anything. It does not change
	// after creation: the stored credential belongs to the kind it was entered
	// for, and must never be presented to another service.
	Kind TransportKind

	// Host, Port, TLS and Username are SMTP only.
	Host     string
	Port     int
	TLS      TLSMode
	Username string
	// AccountID is the provider account the API is called for. Cloudflare only.
	AccountID string
	// Password is the SMTP password, or the API token of an API kind. It is
	// encrypted at rest by the host's SecretCipher.
	Password []byte

	// MaxConns is the connection pool size per sender replica: open SMTP
	// connections, or concurrent requests to a provider API.
	MaxConns int
	// RatePerSecond is the cluster-wide target rate, divided across active
	// sender replicas (architecture 8.2). Zero means unlimited.
	RatePerSecond float64
	// DomainRatePerSecond caps the rate towards specific recipient domains,
	// keyed by the recipient domain ("gmail.com").
	DomainRatePerSecond map[string]float64

	// Shared is true for a virtual platform entity resolved from configuration
	// rather than read from a row, and for the system tenant's state shadow row
	// of one (store/platform.go). Nothing tenant-facing may write it: it is set
	// by the platform overlay, and a tenant's own row always has it false.
	Shared bool

	Status          TransportStatus
	StatusReason    string
	StatusChangedAt time.Time
	// StatusUntil is when the current non-healthy status stops being trusted.
	// A sender writes it whenever it sets cooldown or unhealthy, and treats a
	// StatusUntil in the past as "probe this transport again" no matter what
	// its own in-memory circuit says. Without it a replica that restarts, or
	// one that never saw the failure, would either route through a transport
	// the cluster knows is broken or skip one forever because a dead replica
	// wrote unhealthy and never came back to clear it (architecture 8.3).
	// Zero means "until something changes it".
	StatusUntil time.Time

	Version   int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

type TransportRepo interface {
	Create(ctx context.Context, t *Transport) error
	Get(ctx context.Context, id string) (*Transport, error)
	Update(ctx context.Context, t *Transport) error
	Delete(ctx context.Context, id string) error
	List(ctx context.Context, p Page) (Result[Transport], error)
}
