-- Instagram accounts, signed in through the admin interface. The cookies
-- are the session itself, so they are sealed like the other secrets.
CREATE TABLE wax_instagram_accounts (
    tenant_id  TEXT        NOT NULL REFERENCES wax_tenants (id),
    id         TEXT        NOT NULL,           -- Instagram's numeric account id
    username   TEXT        NOT NULL,
    user_agent TEXT        NOT NULL,           -- of the browser that signed in
    cookies    BYTEA       NOT NULL,           -- sealed JSON object
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);
