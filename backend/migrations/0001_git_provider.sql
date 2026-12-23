-- 0001_git_provider.sql
-- The Gitea/Forgejo provider's own state: the access-token identities Paca
-- connects with (tokens and webhook secrets encrypted) and the setup sessions
-- that tie a token-form round trip together.
-- Run with search_path = plugin_data_com_paca_gitea, public.

CREATE TABLE IF NOT EXISTS gitea_identities (
    id                 UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    host               TEXT        NOT NULL,
    user_id            BIGINT      NOT NULL DEFAULT 0,
    username           TEXT        NOT NULL,
    display_name       TEXT        NOT NULL DEFAULT '',
    token_enc          TEXT        NOT NULL,
    read_token_enc     TEXT        NOT NULL DEFAULT '',
    webhook_secret_enc TEXT        NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One row per identity-setup attempt. state is the single-use nonce core echoes
-- back when the token form is submitted.
CREATE TABLE IF NOT EXISTS gitea_setup_sessions (
    state        TEXT        PRIMARY KEY,
    host         TEXT        NOT NULL,
    completed_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
