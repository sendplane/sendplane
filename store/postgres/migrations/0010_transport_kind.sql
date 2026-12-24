-- Transport protocol (store.TransportKind, ADR-0020).
--
-- A transport is either an SMTP relay or a provider API. Both need the same
-- row - name, credential, limits, circuit state - and differ only in how mail
-- is handed over.
--
--   kind: '' (the pre-0010 rows) and 'smtp' are the same thing; 'cloudflare'
--   leaves host/port/tls/username empty, which the API refuses to let a caller
--   set, and keeps its API token in password.
--   account_id: the provider account the API is called for; '' for smtp.
--
-- No backfill: TransportKind.Normalized() reads '' as smtp, so a rewrite of
-- every existing row would only be churn.

ALTER TABLE transport
  ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS account_id text NOT NULL DEFAULT '';
