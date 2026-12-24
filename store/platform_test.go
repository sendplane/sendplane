package store

import (
	"strings"
	"testing"
)

func TestPlatformTransportKindValidation(t *testing.T) {
	const account = "0123456789abcdef0123456789abcdef"
	smtp := PlatformTransport{ID: "a", Name: "a", Host: "h", Port: 25}
	cf := PlatformTransport{
		ID: "a", Name: "a", Kind: TransportCloudflare, AccountID: account, Password: "token",
	}
	for _, tc := range []struct {
		name string
		base PlatformTransport
		edit func(*PlatformTransport)
		want string // "" means valid
	}{
		{"smtp", smtp, func(*PlatformTransport) {}, ""},
		{"cloudflare", cf, func(*PlatformTransport) {}, ""},
		{"unknown kind", smtp, func(v *PlatformTransport) { v.Kind = "ses" }, "kind"},
		{"smtp without host", smtp, func(v *PlatformTransport) { v.Host = "" }, "host"},
		{"smtp without port", smtp, func(v *PlatformTransport) { v.Port = 0 }, "port"},
		{"smtp with account_id", smtp, func(v *PlatformTransport) { v.AccountID = account }, "account_id"},
		{"uppercase account_id", cf, func(v *PlatformTransport) { v.AccountID = strings.ToUpper(account) }, "account_id"},
		{"no token", cf, func(v *PlatformTransport) { v.Password = "" }, "password"},
		{"cloudflare with host", cf, func(v *PlatformTransport) { v.Host = "h" }, "host is not allowed"},
		{"cloudflare with port", cf, func(v *PlatformTransport) { v.Port = 25 }, "port is not allowed"},
		{"cloudflare with tls", cf, func(v *PlatformTransport) { v.TLS = TLSSTARTTLS }, "tls is not allowed"},
		{"cloudflare with username", cf, func(v *PlatformTransport) { v.Username = "u" }, "username is not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.base
			tc.edit(&v)
			err := PlatformCatalog{Transports: []PlatformTransport{v}}.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Validate: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("Validate = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
