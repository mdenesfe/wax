package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// InstagramAccount is a signed-in Instagram session of a tenant.
type InstagramAccount struct {
	TenantID  string
	ID        string // Instagram's numeric account id
	Username  string
	UserAgent string
	Cookies   map[string]string
	Hook      InstagramHook
	// DeliveredUntil is the time of the newest message queued for the webhook.
	DeliveredUntil time.Time
}

// InstagramHook is where an account's events go. Name is the caller's label
// for the account, sent as the envelope's instance.
type InstagramHook struct {
	Name   string
	URL    string
	Secret []byte
}

func instagramAD(tenantID, id string) string {
	return adFor("wax_instagram_accounts", "cookies", tenantID, id)
}

func instagramHookAD(tenantID, id string) string {
	return adFor("wax_instagram_accounts", "webhook_secret", tenantID, id)
}

// sealSecret seals a webhook secret; an empty one is stored as NULL.
func (s *Store) sealSecret(secret []byte, ad string) []byte {
	if len(secret) == 0 {
		return nil
	}
	return s.sealer.seal(secret, ad)
}

// SaveInstagramAccount stores an account, replacing the session of one that
// is stored already. New accounts count towards the tenant's instance quota,
// together with its WhatsApp instances. A stored account keeps its webhook
// unless a.Hook names one.
func (s *Store) SaveInstagramAccount(ctx context.Context, a InstagramAccount) error {
	cookies, err := json.Marshal(a.Cookies)
	if err != nil {
		return fmt.Errorf("store: save instagram account: %w", err)
	}
	err = s.InTx(ctx, func(tx *Store) error {
		var quota, others int
		err := tx.db.QueryRow(ctx, `SELECT max_instances FROM wax_tenants WHERE id = $1 FOR UPDATE`, a.TenantID).Scan(&quota)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if quota > 0 {
			var known bool
			if err := tx.db.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM wax_instances WHERE tenant_id = $1) +
				(SELECT count(*) FROM wax_instagram_accounts WHERE tenant_id = $1),
				EXISTS (SELECT 1 FROM wax_instagram_accounts WHERE tenant_id = $1 AND id = $2)`,
				a.TenantID, a.ID).Scan(&others, &known); err != nil {
				return err
			}
			if !known && others >= quota {
				return ErrQuotaExceeded
			}
		}
		_, err = tx.db.Exec(ctx, `INSERT INTO wax_instagram_accounts (tenant_id, id, username, user_agent, cookies, name, webhook_url, webhook_secret)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, id) DO UPDATE
				SET username = excluded.username, user_agent = excluded.user_agent, cookies = excluded.cookies,
					name = CASE WHEN excluded.webhook_url = '' THEN wax_instagram_accounts.name ELSE excluded.name END,
					webhook_secret = CASE WHEN excluded.webhook_url = '' THEN wax_instagram_accounts.webhook_secret ELSE excluded.webhook_secret END,
					webhook_url = CASE WHEN excluded.webhook_url = '' THEN wax_instagram_accounts.webhook_url ELSE excluded.webhook_url END`,
			a.TenantID, a.ID, a.Username, a.UserAgent, s.sealer.seal(cookies, instagramAD(a.TenantID, a.ID)),
			a.Hook.Name, a.Hook.URL, s.sealSecret(a.Hook.Secret, instagramHookAD(a.TenantID, a.ID)))
		return err
	})
	if err != nil {
		return fmt.Errorf("store: save instagram account: %w", err)
	}
	return nil
}

// UpdateInstagramCookies stores renewed cookies. It does nothing if the
// account was removed meanwhile.
func (s *Store) UpdateInstagramCookies(ctx context.Context, tenantID, id string, cookies map[string]string) error {
	b, err := json.Marshal(cookies)
	if err != nil {
		return fmt.Errorf("store: update instagram cookies: %w", err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE wax_instagram_accounts SET cookies = $3 WHERE tenant_id = $1 AND id = $2`,
		tenantID, id, s.sealer.seal(b, instagramAD(tenantID, id))); err != nil {
		return fmt.Errorf("store: update instagram cookies: %w", err)
	}
	return nil
}

const instagramColumns = `tenant_id, id, username, user_agent, cookies, name, webhook_url, webhook_secret, delivered_until`

func (s *Store) scanInstagramAccount(r pgx.CollectableRow) (InstagramAccount, error) {
	var a InstagramAccount
	var sealed, secret []byte
	if err := r.Scan(&a.TenantID, &a.ID, &a.Username, &a.UserAgent, &sealed, &a.Hook.Name, &a.Hook.URL, &secret, &a.DeliveredUntil); err != nil {
		return a, err
	}
	b, err := s.sealer.open(sealed, instagramAD(a.TenantID, a.ID))
	if err != nil {
		return a, err
	}
	if secret != nil {
		if a.Hook.Secret, err = s.sealer.open(secret, instagramHookAD(a.TenantID, a.ID)); err != nil {
			return a, err
		}
	}
	return a, json.Unmarshal(b, &a.Cookies)
}

// InstagramAccounts returns the accounts of all tenants.
func (s *Store) InstagramAccounts(ctx context.Context) ([]InstagramAccount, error) {
	rows, err := s.db.Query(ctx, `SELECT `+instagramColumns+` FROM wax_instagram_accounts ORDER BY tenant_id, created_at`)
	if err != nil {
		return nil, fmt.Errorf("store: instagram accounts: %w", err)
	}
	return pgx.CollectRows(rows, s.scanInstagramAccount)
}

// InstagramAccount returns one account.
func (s *Store) InstagramAccount(ctx context.Context, tenantID, id string) (InstagramAccount, error) {
	rows, err := s.db.Query(ctx, `SELECT `+instagramColumns+` FROM wax_instagram_accounts WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return InstagramAccount{}, fmt.Errorf("store: instagram account: %w", err)
	}
	a, err := pgx.CollectExactlyOneRow(rows, s.scanInstagramAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// SetInstagramHook changes where an account's events go. Messages from now
// on are delivered: what came before is in the API's listings.
func (s *Store) SetInstagramHook(ctx context.Context, tenantID, id string, h InstagramHook) error {
	tag, err := s.db.Exec(ctx, `UPDATE wax_instagram_accounts SET name = $3, webhook_url = $4, webhook_secret = $5,
			delivered_until = CASE WHEN webhook_url = $4 THEN delivered_until ELSE now() END
		WHERE tenant_id = $1 AND id = $2`,
		tenantID, id, h.Name, h.URL, s.sealSecret(h.Secret, instagramHookAD(tenantID, id)))
	if err != nil {
		return fmt.Errorf("store: set instagram webhook: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

const instagramHookTable = "wax_instagram_webhooks"

func instagramPayloadAD(tenantID, account string, id int64) string {
	return adFor(instagramHookTable, "payload", tenantID, account, id)
}

// EnqueueInstagramWebhook stores an event of an account for delivery. A
// message event passes its time as until, which moves the account's
// delivered_until forward.
func (s *Store) EnqueueInstagramWebhook(ctx context.Context, tenantID, account, event string, payload []byte, until time.Time) error {
	err := s.InTx(ctx, func(tx *Store) error {
		var id int64
		if err := tx.db.QueryRow(ctx, `INSERT INTO wax_instagram_webhooks (tenant_id, account_id, event, payload) VALUES ($1, $2, $3, '') RETURNING id`,
			tenantID, account, event).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.db.Exec(ctx, `UPDATE wax_instagram_webhooks SET payload = $2 WHERE id = $1`, id,
			tx.sealer.seal(payload, instagramPayloadAD(tenantID, account, id))); err != nil {
			return err
		}
		if until.IsZero() {
			return nil
		}
		_, err := tx.db.Exec(ctx, `UPDATE wax_instagram_accounts SET delivered_until = GREATEST(delivered_until, $3)
			WHERE tenant_id = $1 AND id = $2`, tenantID, account, until)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: enqueue instagram webhook: %w", err)
	}
	return nil
}

// NextInstagramWebhook returns the oldest pending delivery of an account if
// it is due, or when the next one is. Deliveries are in order, as those of
// instances.
func (s *Store) NextInstagramWebhook(ctx context.Context, tenantID, account string) (*WebhookItem, *time.Time, error) {
	var it WebhookItem
	var enc []byte
	var due time.Time
	err := s.db.QueryRow(ctx, `SELECT id, event, payload, attempts, created_at, next_attempt_at FROM wax_instagram_webhooks
		WHERE tenant_id = $1 AND account_id = $2 AND status = 'pending' ORDER BY id LIMIT 1`, tenantID, account).
		Scan(&it.ID, &it.Event, &enc, &it.Attempts, &it.Created, &due)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("store: next instagram webhook: %w", err)
	}
	if due.After(time.Now()) {
		return nil, &due, nil
	}
	it.Instance = account
	if it.Payload, err = s.sealer.open(enc, instagramPayloadAD(tenantID, account, it.ID)); err != nil {
		return nil, nil, err
	}
	return &it, nil, nil
}

// MarkInstagramWebhook records a delivery result, as MarkWebhook.
func (s *Store) MarkInstagramWebhook(ctx context.Context, id int64, status string, next time.Time, reason string) error {
	_, err := s.db.Exec(ctx, `UPDATE wax_instagram_webhooks SET status = $2, attempts = attempts + 1, next_attempt_at = $3, last_error = $4
		WHERE id = $1 AND status = 'pending'`, id, status, next, reason)
	return err
}

// DeleteInstagramAccount removes an account and its session.
func (s *Store) DeleteInstagramAccount(ctx context.Context, tenantID, id string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM wax_instagram_accounts WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return fmt.Errorf("store: delete instagram account: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
