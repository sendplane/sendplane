package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/sendplane/sendplane/store"
)

const cfAccount = "0123456789abcdef0123456789abcdef"

func cfInput() TransportInput {
	return TransportInput{
		Name: "cf", Kind: ptr(TransportKindCloudflare),
		AccountId: ptr(cfAccount), Password: ptr("cf-token-do-not-leak"),
	}
}

func smtpInput() TransportInput {
	return TransportInput{Name: "relay", Host: ptr("smtp.example.com"), Port: ptr(int32(587))}
}

func TestCreateTransportKindRules(t *testing.T) {
	cases := []struct {
		name string
		base func() TransportInput
		edit func(*TransportInput)
		want string
	}{
		{"unknown kind", smtpInput, func(in *TransportInput) { in.Kind = ptr(TransportKind("ses")) }, "kind"},
		{"smtp without host", smtpInput, func(in *TransportInput) { in.Host = nil }, "host"},
		{"smtp without port", smtpInput, func(in *TransportInput) { in.Port = nil }, "port"},
		{"smtp with account_id", smtpInput, func(in *TransportInput) { in.AccountId = ptr(cfAccount) }, "account_id"},
		{"cloudflare without account_id", cfInput, func(in *TransportInput) { in.AccountId = nil }, "account_id"},
		{"cloudflare with a bad account_id", cfInput, func(in *TransportInput) { in.AccountId = ptr("../zones") }, "account_id"},
		{"cloudflare without password", cfInput, func(in *TransportInput) { in.Password = nil }, "password"},
		{"cloudflare with an empty password", cfInput, func(in *TransportInput) { in.Password = ptr("") }, "password"},
		{"cloudflare with host", cfInput, func(in *TransportInput) { in.Host = ptr("smtp.example.com") }, "host"},
		{"cloudflare with port", cfInput, func(in *TransportInput) { in.Port = ptr(int32(587)) }, "port"},
		{"cloudflare with tls", cfInput, func(in *TransportInput) { in.Tls = ptr(TLSMode(store.TLSSTARTTLS)) }, "tls"},
		{"cloudflare with username", cfInput, func(in *TransportInput) { in.Username = ptr("u") }, "username"},
	}
	e := newEnv(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.base()
			tc.edit(&in)
			got := decodeError(t, e.do(http.MethodPost, "/api/v1/transports", in),
				http.StatusUnprocessableEntity, ErrorCodeValidationFailed)
			if !strings.Contains(got.Message, tc.want) {
				t.Fatalf("message = %q, want it to name %q", got.Message, tc.want)
			}
		})
	}
}

func TestCloudflareTransportRoundTrip(t *testing.T) {
	e := newEnv(t)
	created := decodeInto[Transport](t, e.do(http.MethodPost, "/api/v1/transports", cfInput()),
		http.StatusCreated)
	path := "/api/v1/transports/" + created.Id

	w := e.do(http.MethodGet, path, nil)
	body := w.Body.String()
	for _, absent := range []string{"cf-token-do-not-leak", `"host"`, `"port"`, `"tls"`, `"username"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("GET body contains %s: %s", absent, body)
		}
	}
	got := decodeInto[Transport](t, w, http.StatusOK)
	if got.Kind != TransportKindCloudflare || deref(got.AccountId) != cfAccount || !deref(got.HasPassword) {
		t.Fatalf("got = %+v", got)
	}
	before, err := e.st.Transports().Get(t.Context(), created.Id)
	if err != nil {
		t.Fatalf("store get: %v", err)
	}

	// An update may omit both the kind and the token.
	update := TransportUpdate{Name: "cf-2", AccountId: ptr(cfAccount), Version: *got.Version}
	updated := decodeInto[Transport](t, e.do(http.MethodPut, path, update), http.StatusOK)
	if updated.Kind != TransportKindCloudflare || updated.Name != "cf-2" {
		t.Fatalf("updated = %+v", updated)
	}
	after, _ := e.st.Transports().Get(t.Context(), created.Id)
	if after.Kind != store.TransportCloudflare || string(after.Password) != string(before.Password) {
		t.Fatalf("stored = %+v", after)
	}

	update.Version = *updated.Version
	update.Password = ptr("")
	decodeError(t, e.do(http.MethodPut, path, update),
		http.StatusUnprocessableEntity, ErrorCodeValidationFailed)

	// Repeating the kind is fine; changing it is not, even with a full set of
	// the other kind's fields.
	update.Password, update.Kind = nil, ptr(TransportKindCloudflare)
	updated = decodeInto[Transport](t, e.do(http.MethodPut, path, update), http.StatusOK)
	decodeError(t, e.do(http.MethodPut, path, TransportUpdate{
		Name: "cf-3", Kind: ptr(TransportKindSMTP), Version: *updated.Version,
		Host: ptr("smtp.example.com"), Port: ptr(int32(587)),
	}), http.StatusUnprocessableEntity, ErrorCodeValidationFailed)
}

// A row stored before the kind existed is smtp: it reads as such and cannot be
// turned into something that would send its password elsewhere.
func TestTransportWithoutAStoredKindIsSMTP(t *testing.T) {
	e := newEnv(t)
	old := &store.Transport{Name: "old", Host: "smtp.example.com", Port: 25}
	if err := e.st.Transports().Create(t.Context(), old); err != nil {
		t.Fatalf("store create: %v", err)
	}
	path := "/api/v1/transports/" + old.ID
	got := decodeInto[Transport](t, e.do(http.MethodGet, path, nil), http.StatusOK)
	if got.Kind != TransportKindSMTP || got.AccountId != nil {
		t.Fatalf("got = %+v", got)
	}
	decodeError(t, e.do(http.MethodPut, path, TransportUpdate{
		Name: "old", Kind: ptr(TransportKindCloudflare), AccountId: ptr(cfAccount),
		Password: ptr("token"), Version: *got.Version,
	}), http.StatusUnprocessableEntity, ErrorCodeValidationFailed)
}
