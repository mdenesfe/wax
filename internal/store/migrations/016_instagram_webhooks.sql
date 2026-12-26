-- Instagram accounts deliver their messages to a webhook, as instances do.
-- name is the caller's label for the account, sent as the envelope's
-- instance; delivered_until is the time of the newest message queued, so a
-- reconnect can queue what arrived while the account was away.
ALTER TABLE wax_instagram_accounts
    ADD COLUMN name            TEXT        NOT NULL DEFAULT '',
    ADD COLUMN webhook_url     TEXT        NOT NULL DEFAULT '',
    ADD COLUMN webhook_secret  BYTEA,                -- sealed
    ADD COLUMN delivered_until TIMESTAMPTZ NOT NULL DEFAULT now();

-- Deliveries of the accounts' events, written before any attempt.
CREATE TABLE wax_instagram_webhooks (
    id              BIGSERIAL   PRIMARY KEY,
    tenant_id       TEXT        NOT NULL,
    account_id      TEXT        NOT NULL,
    event           TEXT        NOT NULL,
    payload         BYTEA       NOT NULL, -- sealed JSON body
    status          TEXT        NOT NULL DEFAULT 'pending', -- pending | delivered | dead
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error      TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, account_id) REFERENCES wax_instagram_accounts (tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX wax_instagram_webhooks_due ON wax_instagram_webhooks (tenant_id, account_id, id) WHERE status = 'pending';
