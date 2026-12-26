package manager

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"syscall"
	"time"

	"github.com/mdenesfe/wax/internal/cryptoutil"
)

// Webhook delivery policy.
const (
	// A failing delivery is retried for webhookGiveUp after the event was
	// queued (backoff delays are random, so a count alone would not say
	// how long); webhookMaxAttempts is only a safety net.
	webhookGiveUp      = 24 * time.Hour
	webhookMaxAttempts = 50
	webhookTimeout     = 15 * time.Second // per attempt
)

// Sign computes the X-Wax-Signature value for a body.
func Sign(secret, body []byte) string {
	return "sha256=" + hex.EncodeToString(cryptoutil.HMACSHA256(secret, body))
}

// WebhookClient returns the client webhooks are delivered with, for the
// Instagram accounts. allowPrivate is as in Config.
func WebhookClient(allowPrivate bool) *http.Client { return newWebhookClient(allowPrivate) }

// webhookClient does not follow redirects: a webhook must answer at the
// configured URL.
func newWebhookClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: webhookTimeout}
	if !allowPrivate {
		// Checked on the resolved address at connect time, so DNS answers
		// (including rebinding) cannot reach internal services.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			return checkWebhookAddr(address)
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // a proxy would bypass the address check
	transport.DialContext = dialer.DialContext
	return &http.Client{
		Timeout:       webhookTimeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ErrWebhookAddress rejects webhook targets on internal networks.
var ErrWebhookAddress = errors.New("webhook address is not public")

// checkWebhookAddr rejects loopback, private, link-local (including cloud
// metadata at 169.254.169.254), multicast and unspecified addresses.
func checkWebhookAddr(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrWebhookAddress, host)
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || cgnat.Contains(ip) {
		return fmt.Errorf("%w: %s", ErrWebhookAddress, ip)
	}
	return nil
}

// cgnat is the shared address space (RFC 6598), not covered by IsPrivate.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// deliveryLoop delivers this instance's queued webhooks in order.
func (in *Instance) deliveryLoop(ctx context.Context) {
	defer in.m.recoverLoop("webhooks", in.ID)
	for {
		wait, err := in.deliverOne(ctx)
		if err != nil && ctx.Err() == nil {
			in.log.Warn("webhook delivery error", "error", err)
		}
		if wait == 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-in.hookKick:
		case <-time.After(wait):
		}
	}
}

// deliverOne attempts the head of the queue and returns how long to wait
// before the next call (0 = immediately).
func (in *Instance) deliverOne(ctx context.Context) (time.Duration, error) {
	st, tm := in.m.store, in.m.cfg.Timing
	it, due, err := st.NextWebhook(ctx, in.ID)
	if err != nil {
		return tm.WebhookRetry.Min, err
	}
	if it == nil {
		if due != nil {
			return max(time.Until(*due), time.Millisecond), nil
		}
		return tm.Idle, nil
	}
	cfg := in.config()
	if cfg.WebhookURL == "" {
		// Webhook removed meanwhile: drop what is queued.
		return 0, st.MarkWebhook(ctx, it.ID, "dead", time.Now(), "no webhook url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(it.Payload))
	if err != nil {
		return 0, st.MarkWebhook(ctx, it.ID, "dead", time.Now(), err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wax-webhook/1")
	req.Header.Set("X-Wax-Event", it.Event)
	req.Header.Set("X-Wax-Delivery", strconv.FormatInt(it.ID, 10))
	req.Header.Set("X-Wax-Instance", in.Name)
	if len(cfg.WebhookSecret) > 0 {
		req.Header.Set("X-Wax-Signature", Sign(cfg.WebhookSecret, it.Payload))
	}
	start := time.Now()
	resp, err := in.m.hookHTTP.Do(req)
	in.m.met.hookTime.Observe(time.Since(start).Seconds(), in.TenantID)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			in.m.met.hooks.Inc(in.TenantID, in.Name, "ok")
			return 0, st.MarkWebhook(ctx, it.ID, "delivered", time.Now(), "")
		}
		err = fmt.Errorf("http %d", resp.StatusCode)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if it.Attempts+1 >= webhookMaxAttempts || time.Since(it.Created) >= webhookGiveUp {
		in.m.met.hooks.Inc(in.TenantID, in.Name, "dead")
		in.log.Error("webhook delivery given up", "delivery", it.ID, "event", it.Event, "error", err)
		return 0, st.MarkWebhook(ctx, it.ID, "dead", time.Now(), err.Error())
	}
	in.m.met.hooks.Inc(in.TenantID, in.Name, "retry")
	delay := tm.WebhookRetry.Delay(it.Attempts + 1)
	if in.config().WebhookURL != cfg.WebhookURL {
		delay = 0 // the URL changed during the attempt: try the new one now
	}
	if merr := st.MarkWebhook(ctx, it.ID, "pending", time.Now().Add(delay), err.Error()); merr != nil {
		return delay, errors.Join(err, merr)
	}
	return delay, err
}
