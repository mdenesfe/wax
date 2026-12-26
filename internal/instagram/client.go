// Package instagram speaks the protocol of Instagram's web client for direct
// messages: it loads the inbox page with a signed-in session's cookies,
// queries the inbox and sends over GraphQL, and receives messages over the
// realtime gateway. See docs/instagram/README.md.
package instagram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mdenesfe/wax/internal/backoff"
)

// Ids of the persisted queries the web client sends. They belong to a release
// of the web client: when Instagram retires one, its requests fail and the id
// has to be read from the current client.
const (
	docInbox    = "27262915580045003" // PolarisDirectInboxQuery
	docSendText = "26911679871773184" // IGDirectTextSendMutation
	docFolder   = "27712934271665380" // IGDThreadListOffMsysPaginationQuery
	docAccept   = "36571001125823973" // useIGDirectAcceptMessageRequestMutation
	docThread   = "37117700834487428" // IGDThreadDetailQuery
	docMessages = "27502152406082940" // IGDMessageListOffMsysQuery
	docProfile  = "26672929172408668" // PolarisProfilePageContentQuery
	docDeltas   = "27931342966497053" // the query the server runs for each inbox change
)

const maxResponse = 32 << 20

var (
	// ErrLoggedOut means the session cookies are no longer valid.
	ErrLoggedOut = errors.New("instagram: signed out")
	// ErrChallenge means Instagram wants the account holder to confirm
	// something in the app or on the site before the session works again.
	ErrChallenge = errors.New("instagram: the account needs a confirmation on instagram.com")
)

// sessionCookies are the cookies a signed-in session cannot do without.
var sessionCookies = []string{"sessionid", "csrftoken", "ds_user_id"}

// Config configures a Client.
type Config struct {
	// Cookies of a signed-in session. sessionid, csrftoken and ds_user_id are
	// required.
	Cookies map[string]string
	// UserAgent of the browser the session was signed in with.
	UserAgent string
	Logger    *slog.Logger
	// OnMessage receives new messages in order, the account's own included.
	// An error ends the connection, and the message is delivered again.
	OnMessage func(Message) error
	// OnChange receives edits, deletions and reactions.
	OnChange func(Change)
	// OnConnected is called each time the realtime stream is live.
	OnConnected func()
	// OnDisconnected is called when it ended and will be opened again.
	OnDisconnected func()

	webURL     string // tests: replaces https://www.instagram.com
	gatewayURL string // tests: replaces wss://gateway.instagram.com
}

// Client is one Instagram account.
type Client struct {
	cfg  Config
	log  *slog.Logger
	http *http.Client

	mu      sync.Mutex
	cookies map[string]string
	page    *pageConfig

	seq   int64 // position in the account's changes; used by Run only
	seqAt time.Time
}

// New checks cfg and returns a client. Load must be called before anything
// else.
func New(cfg Config) (*Client, error) {
	for _, name := range sessionCookies {
		if cfg.Cookies[name] == "" {
			return nil, fmt.Errorf("instagram: cookie %s is missing", name)
		}
	}
	if cfg.UserAgent == "" {
		return nil, errors.New("instagram: the browser's user agent is missing")
	}
	if cfg.webURL == "" {
		cfg.webURL = "https://www.instagram.com"
	}
	if cfg.gatewayURL == "" {
		cfg.gatewayURL = "wss://gateway.instagram.com"
	}
	c := &Client{cfg: cfg, log: cfg.Logger, cookies: map[string]string{}}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	for k, v := range cfg.Cookies {
		c.cookies[k] = v
	}
	// A redirect means the session needs attention, so none is followed.
	c.http = &http.Client{
		Timeout:       60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// Cookies returns the current cookies: Instagram renews some of them, and the
// renewed ones are what has to be stored.
func (c *Client) Cookies() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.cookies))
	for k, v := range c.cookies {
		out[k] = v
	}
	return out
}

func (c *Client) cookieHeader() string {
	var parts []string
	for k, v := range c.Cookies() {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

func (c *Client) do(req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cookie", c.cookieHeader())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("instagram: %w", err)
	}
	defer resp.Body.Close()

	signedOut := false
	c.mu.Lock()
	for _, ck := range resp.Cookies() {
		if ck.MaxAge < 0 || ck.Value == "" {
			signedOut = signedOut || ck.Name == "sessionid"
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck.Value
		}
	}
	c.mu.Unlock()
	if signedOut {
		return nil, ErrLoggedOut
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, redirectError(resp.Header.Get("Location"))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, fmt.Errorf("instagram: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("instagram: %s answered %d", req.URL.Path, resp.StatusCode)
	}
	return body, nil
}

func redirectError(location string) error {
	u, err := url.Parse(location)
	if err != nil {
		return errors.New("instagram: unreadable redirect")
	}
	for _, p := range []string{"/challenge/", "/checkpoint/", "/auth_platform/", "/accounts/suspended/", "/consent/"} {
		if strings.Contains(u.Path+"/", p) {
			return fmt.Errorf("%w (%s)", ErrChallenge, p)
		}
	}
	if strings.HasPrefix(u.Path, "/accounts/login") {
		return ErrLoggedOut
	}
	return fmt.Errorf("instagram: unexpected redirect to %s", u.Path)
}

// Load opens the inbox page and reads the client configuration from it.
func (c *Client) Load(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.webURL+"/direct/inbox/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	body, err := c.do(req)
	if err != nil {
		return err
	}
	page, err := parsePage(body)
	if err != nil {
		return err
	}
	if page.ViewerID == "" || page.ViewerFBID == "" {
		return fmt.Errorf("%w: the inbox page has no account", ErrLoggedOut)
	}
	c.mu.Lock()
	c.page = page
	c.mu.Unlock()
	return nil
}

// Username is the signed-in account's name, once loaded.
func (c *Client) Username() string {
	if p := c.config(); p != nil {
		return p.Username
	}
	return ""
}

// AccountID is the signed-in account's numeric Instagram id, once loaded.
func (c *Client) AccountID() string {
	if p := c.config(); p != nil {
		return p.ViewerID
	}
	return ""
}

func (c *Client) config() *pageConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.page
}

// messagingID is what messages name the account by. It is neither its profile
// id nor the id the gateway uses.
func (c *Client) messagingID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.page == nil {
		return ""
	}
	return c.page.MessagingID
}

// learnMessagingID takes the id from an answer, which counts more than the
// page's configuration.
func (c *Client) learnMessagingID(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != "" && c.page != nil && c.page.MessagingID != id {
		page := *c.page // others may be reading the old one
		page.MessagingID = id
		c.page = &page
	}
}

// query sends one persisted GraphQL query and decodes its data into out.
func (c *Client) query(ctx context.Context, name, docID string, variables, out any) error {
	page := c.config()
	if page == nil {
		return errors.New("instagram: not loaded")
	}
	vars, err := json.Marshal(variables)
	if err != nil {
		return err
	}
	form := url.Values{
		"__a":                      {"1"},
		"__d":                      {"www"},
		"fb_dtsg":                  {page.DTSG},
		"lsd":                      {page.LSD},
		"fb_api_caller_class":      {"RelayModern"},
		"fb_api_req_friendly_name": {name},
		"server_timestamps":        {"true"},
		"variables":                {string(vars)},
		"doc_id":                   {docID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.webURL+"/api/graphql", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", c.cfg.webURL)
	req.Header.Set("Referer", c.cfg.webURL+"/direct/inbox/")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-FB-Friendly-Name", name)
	req.Header.Set("X-FB-LSD", page.LSD)
	req.Header.Set("X-IG-App-ID", page.AppID)
	req.Header.Set("X-CSRFToken", c.Cookies()["csrftoken"])
	body, err := c.do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	// Answers may start with a guard against being loaded as a script.
	body = bytes.TrimPrefix(body, []byte("for (;;);"))
	var answer struct {
		Data   json.RawMessage `json:"data"`
		Error  int             `json:"error"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return fmt.Errorf("instagram: %s: unreadable answer: %w", name, err)
	}
	if answer.Error != 0 {
		return fmt.Errorf("instagram: %s: error %d", name, answer.Error)
	}
	if len(answer.Errors) > 0 {
		return fmt.Errorf("instagram: %s: %s", name, answer.Errors[0].Message)
	}
	if err := json.Unmarshal(answer.Data, out); err != nil {
		return fmt.Errorf("instagram: %s: %w", name, err)
	}
	return nil
}

// flag starts the names of the web client's feature switches, which its
// queries take as variables.
const flag = "__relay_internal__pv__"

// Inbox returns the first page of conversations, with Partial messages, and
// moves the client to that point: Run delivers what happens after it.
func (c *Client) Inbox(ctx context.Context) ([]Thread, error) {
	page := c.config()
	if page == nil {
		return nil, errors.New("instagram: not loaded")
	}
	var data struct {
		Mailbox *struct {
			Seq     int64 `json:"iris_inactive_subscription_uq_seq_id,string"`
			Threads struct {
				Edges []struct {
					Node struct {
						Thread *wireThread `json:"as_ig_direct_thread"`
					} `json:"node"`
				} `json:"edges"`
			} `json:"threads_by_folder"`
		} `json:"get_slide_mailbox_for_iris_subscription"`
	}
	err := c.query(ctx, "PolarisDirectInboxQuery", docInbox, map[string]any{
		"device_id_for_iris_subscription":                     page.DeviceID,
		flag + "IGDIsProfessionalAccountGKrelayprovider":      false,
		flag + "IGDPinnedThreadsRenderEnabledGKrelayprovider": true,
		flag + "IGDMaxUnreadMessagesCountrelayprovider":       5,
		flag + "PolarisAIGMAccountLabelEnabledrelayprovider":  false,
		flag + "IGDThreadListActionsEnabledGKrelayprovider":   true,
	}, &data)
	if err != nil {
		return nil, err
	}
	if data.Mailbox == nil {
		return nil, errors.New("instagram: the inbox answer has no mailbox")
	}
	c.seq, c.seqAt = data.Mailbox.Seq, time.Now()
	var threads []Thread
	for _, e := range data.Mailbox.Threads.Edges {
		if t := e.Node.Thread; t != nil {
			c.learnMessagingID(t.Viewer.MessagingID)
			threads = append(threads, t.thread(c.messagingID()))
		}
	}
	return threads, nil
}

// SendText sends a text to an existing conversation. clientID identifies the
// message across retries; pass NewClientID's result.
func (c *Client) SendText(ctx context.Context, threadID, text, clientID string) (messageID string, err error) {
	var data struct {
		Sent *struct {
			ID string `json:"message_id"`
		} `json:"xig_direct_text_send_with_slide_messaging_response"`
	}
	err = c.query(ctx, "IGDirectTextSendMutation", docSendText, map[string]any{
		"ig_thread_igid":                threadID,
		"offline_threading_id":          clientID,
		"recipient_igids":               nil,
		"replied_to_client_context":     nil,
		"replied_to_item_id":            nil,
		"reply_to_message_id":           nil,
		"sampled":                       nil,
		"text":                          map[string]string{"sensitive_string_value": text},
		"mentions":                      []any{},
		"mentioned_user_ids":            []string{},
		"commands":                      nil,
		"forwarded_from_thread_id":      nil,
		"is_forwarded_from_own_message": nil,
		"send_attribution":              "igd_web_chat_tab:in_thread",
	}, &data)
	if err != nil {
		return "", err
	}
	if data.Sent == nil || data.Sent.ID == "" {
		return "", errors.New("instagram: the send answer has no message id")
	}
	return data.Sent.ID, nil
}

// NewClientID makes an id for SendText: the time in milliseconds and 22
// random bits.
func NewClientID() string {
	return strconv.FormatInt(time.Now().UnixMilli()<<22|rand.Int64N(1<<22), 10)
}

var reconnect = backoff.Policy{Min: 2 * time.Second, Max: 2 * time.Minute}

// Run delivers new messages until ctx ends, the session needs a person
// (ErrLoggedOut, ErrChallenge), or the client's position is too old
// (ErrPosition). Inbox must have been called.
func (c *Client) Run(ctx context.Context) error {
	if c.seq == 0 {
		return errors.New("instagram: no inbox position, call Inbox first")
	}
	failures := 0
	for {
		connected, err := c.serve(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrLoggedOut) || errors.Is(err, ErrChallenge) || errors.Is(err, ErrPosition) {
			return err
		}
		if connected {
			failures = 0
		}
		failures++
		delay := reconnect.Delay(failures)
		c.log.Info("realtime connection ended", "error", err, "retry_in", delay)
		if c.cfg.OnDisconnected != nil {
			c.cfg.OnDisconnected()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (c *Client) serve(ctx context.Context) (connected bool, err error) {
	page := c.config()
	init, err := c.subscribePayload(page)
	if err != nil {
		return false, err
	}
	q := url.Values{
		"x-dgw-appid":      {page.GatewayAppID},
		"x-dgw-appversion": {"0"},
		"x-dgw-authtype":   {"6:0"},
		"x-dgw-version":    {"5"},
		"x-dgw-uuid":       {page.ViewerFBID},
		"x-dgw-tier":       {"prod"},
		"x-dgw-deviceid":   {page.DeviceID},
	}
	header := http.Header{
		"Cookie":     {c.cookieHeader()},
		"User-Agent": {c.cfg.UserAgent},
		"Origin":     {c.cfg.webURL},
	}
	err = serveStream(ctx, c.cfg.gatewayURL+"/ws/lightspeed?"+q.Encode(), header, init, func(b []byte) error {
		p, err := parseSyncPayload(b)
		if err != nil {
			return err
		}
		if p.subscribed {
			connected = true
			if c.cfg.OnConnected != nil {
				c.cfg.OnConnected()
			}
		}
		for i := range p.deltas {
			d := &p.deltas[i]
			if d.Seq != 0 && d.Seq <= c.seq {
				continue // replayed after a reconnect
			}
			if d.isNewMessage() {
				if c.cfg.OnMessage != nil {
					if err := c.cfg.OnMessage(d.Message.message(d.ThreadID, c.messagingID())); err != nil {
						return fmt.Errorf("instagram: message handler: %w", err)
					}
				}
			} else if ch, ok := d.change(c.messagingID()); ok {
				if c.cfg.OnChange != nil {
					c.cfg.OnChange(ch)
				}
			} else {
				c.log.Debug("inbox change not handled", "type", d.Type)
			}
			if d.Seq != 0 {
				c.seq, c.seqAt = d.Seq, time.Now()
			}
		}
		return nil
	})
	return connected, err
}

// subscribePayload asks for all inbox changes after the client's position.
// Each layer is JSON inside a JSON string, as the web client sends it.
func (c *Client) subscribePayload(page *pageConfig) ([]byte, error) {
	cursor, err := json.Marshal(map[string]int64{"seq_id": c.seq})
	if err != nil {
		return nil, err
	}
	params, err := json.Marshal(map[string]any{
		"user_agent":                  "WMI Web",
		"snapshot_at_ms":              c.seqAt.UnixMilli(),
		"prevalidated_graphql_doc_id": docDeltas,
	})
	if err != nil {
		return nil, err
	}
	query, err := json.Marshal(map[string]any{
		"database":            223,
		"last_applied_cursor": string(cursor),
		"sync_params":         string(params),
		"epoch_id":            0,
		"version":             -3,
		"failure_count":       0,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"app_id":     page.GatewayAppID,
		"device_id":  page.DeviceID,
		"payload":    string(query),
		"request_id": 4,
		"type":       2,
	})
}
