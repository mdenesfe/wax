// Package igmanager keeps the tenants' Instagram accounts connected and
// runs the sign-in windows that add them.
//
// Accounts and their sessions are stored; conversations are not. They are
// read from Instagram when an account connects and kept in memory. An
// account with a webhook delivers its new messages there, see webhook.go.
package igmanager

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mdenesfe/wax/internal/backoff"
	"github.com/mdenesfe/wax/internal/instagram"
	"github.com/mdenesfe/wax/internal/store"
)

const (
	maxMessages    = 1000 // kept per chat
	maxSignIns     = 5    // open at once on this server
	signInTimeout  = 10 * time.Minute
	signInAttempts = 5
	// Instagram's page tokens age, so the page is loaded again this often.
	reloadAfter = 12 * time.Hour
	saveEvery   = 5 * time.Minute
	profileAge  = time.Hour        // a profile is asked for again after this
	retryThread = 30 * time.Second // after a conversation could not be loaded
	maxSent     = 500              // client ids of sent messages kept per account
)

var (
	retry     = backoff.Policy{Min: 5 * time.Second, Max: 10 * time.Minute}
	hookRetry = backoff.Policy{Min: 5 * time.Second, Max: 4 * time.Hour} // as the instances' webhooks
)

// Errors returned to the API.
var (
	ErrNotFound = errors.New("not found")
	ErrBusy     = errors.New("too many sign-ins are open, try again in a few minutes")
	ErrOffline  = errors.New("the Instagram account is not connected")
)

// Status of an account.
type Status string

// Account states.
const (
	StatusConnecting Status = "connecting"
	StatusConnected  Status = "connected"
	StatusSignedOut  Status = "signed_out" // sign in again
	StatusConfirm    Status = "confirm"    // Instagram asks the owner something
)

// session is what the manager needs of an instagram.Client.
type session interface {
	Load(context.Context) error
	Inbox(context.Context) ([]instagram.Thread, error)
	Run(context.Context) error
	SendText(ctx context.Context, threadID, text, clientID string) (string, error)
	List(ctx context.Context, folder instagram.Folder) ([]instagram.Thread, error)
	Accept(ctx context.Context, threadID string) error
	Thread(ctx context.Context, id string) (instagram.Thread, error)
	Older(ctx context.Context, threadID, cursor string) ([]instagram.Message, string, error)
	Profile(ctx context.Context, userID string) (*instagram.Profile, error)
	Download(ctx context.Context, fileURL string) (io.ReadCloser, string, error)
	Cookies() map[string]string
	Username() string
	AccountID() string
}

// window is what the manager needs of an instagram.SignIn.
type window interface {
	Frame() ([]byte, <-chan struct{}, error)
	Input(context.Context, instagram.Input) error
	Cookies(context.Context) (map[string]string, error)
	Close()
}

// Manager runs the accounts. Only one server of a cluster may have one.
type Manager struct {
	store *store.Store
	log   *slog.Logger
	hooks *http.Client

	newSession func(instagram.Config) (session, error)
	openWindow func(context.Context) (w window, userAgent string, err error)
	signInPoll time.Duration
	pause      time.Duration // between questions that nobody waits for
	hookRetry  backoff.Policy

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	accounts map[string]*account // by tenant and account id, see key
	signIns  map[string]*SignIn
}

func key(tenant, id string) string { return tenant + ":" + id }

// New returns a manager that opens sign-in windows in the browser whose
// DevTools port is at browser (host:port) and delivers webhooks with hooks.
func New(st *store.Store, log *slog.Logger, browser string, hooks *http.Client) *Manager {
	m := &Manager{store: st, log: log, hooks: hooks, signInPoll: time.Second, pause: 5 * time.Second, hookRetry: hookRetry,
		accounts: map[string]*account{}, signIns: map[string]*SignIn{}}
	m.newSession = func(cfg instagram.Config) (session, error) { return instagram.New(cfg) }
	m.openWindow = func(ctx context.Context) (window, string, error) {
		w, err := instagram.OpenSignIn(ctx, browser)
		if err != nil {
			return nil, "", err
		}
		return w, w.UserAgent, nil
	}
	return m
}

// Start connects the stored accounts.
func (m *Manager) Start(ctx context.Context) error {
	list, err := m.store.InstagramAccounts(ctx)
	if err != nil {
		return err
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	for _, a := range list {
		m.run(a)
	}
	return nil
}

// Stop disconnects the accounts and closes the sign-in windows.
func (m *Manager) Stop() {
	m.cancel()
	m.wg.Wait()
}

// --- accounts --------------------------------------------------------------------

// Account is an account as shown through the API.
type Account struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Status   Status `json:"status"`
	// Name is the caller's label, sent with the account's webhooks.
	Name       string `json:"name,omitempty"`
	WebhookURL string `json:"webhook_url,omitempty"`
}

type chat struct {
	title    string
	group    bool
	folder   instagram.Folder
	picture  string              // file URL, of a group
	user     string              // profile id of the other person in a direct chat
	messages []instagram.Message // oldest first

	loaded  bool      // the latest messages are complete, not only previews
	retryAt time.Time // when loading may be tried again after a failure
	older   string    // where the messages before the known ones start
	paged   bool      // older messages were loaded, so older is further back
}

type profile struct {
	*instagram.Profile
	at time.Time
}

type account struct {
	tenant, id string
	cancel     context.CancelFunc
	done       chan struct{}
	kick       chan struct{} // a webhook was queued

	unknown chan string // new chats, for completeChats

	fetch sync.Mutex // one question to Instagram at a time; taken before mu

	mu       sync.Mutex
	view     Account
	client   session // nil until the first connection
	chats    map[string]*chat
	users    map[string]instagram.User // by profile id
	profiles map[string]profile        // by profile id

	hook      store.InstagramHook
	delivered time.Time          // of the newest message queued for the webhook
	sent      map[string]Message // by client id, to answer a repeated send
	sentOrder []string
	// viaAPI maps the Instagram client id of each message sent through the
	// API to the caller's client id ("" without one).
	viaAPI      map[string]string
	viaAPIOrder []string
}

// setStatus changes the status and tells the webhook. Reconnecting is not
// told: it happens often and ends by itself.
func (m *Manager) setStatus(ctx context.Context, a *account, s Status) {
	a.mu.Lock()
	changed := a.view.Status != s
	a.view.Status = s
	username := a.view.Username
	a.mu.Unlock()
	if !changed || s == StatusConnecting {
		return
	}
	if err := m.emit(context.WithoutCancel(ctx), a, EventStatus, StatusEvent{Username: username, Status: s}, time.Time{}); err != nil {
		m.log.Warn("could not queue an instagram status", "tenant", a.tenant, "instagram", a.id, "error", err)
	}
}

// chat returns a chat, adding it if it is new; a.mu is held.
func (a *account) chat(id string) *chat {
	c := a.chats[id]
	if c == nil {
		c = &chat{}
		a.chats[id] = c
	}
	return c
}

func (a *account) addUser(u instagram.User) {
	if u.ID != "" && (u.PictureURL != "" || a.users[u.ID].ID == "") {
		a.users[u.ID] = u
	}
}

// add merges messages into a chat; a.mu is held. A message may come more
// than once, from the inbox, the conversation and the live stream: the
// newest version counts, but a preview never replaces a whole message.
func (a *account) add(chatID string, list ...instagram.Message) {
	c := a.chat(chatID)
	for _, m := range list {
		a.addUser(m.Sender)
		if c.title == "" && !m.Own {
			c.title, c.user = m.Sender.Username, m.Sender.ID
		}
		i := slices.IndexFunc(c.messages, func(o instagram.Message) bool { return o.ID == m.ID })
		switch {
		case i < 0:
			c.messages = append(c.messages, m)
		case !m.Partial:
			c.messages[i] = m
		}
	}
	slices.SortStableFunc(c.messages, func(x, y instagram.Message) int { return x.Time.Compare(y.Time) })
	if n := len(c.messages) - maxMessages; n > 0 {
		c.messages = slices.Delete(c.messages, 0, n)
	}
}

// addThread merges a conversation; a.mu is held.
func (a *account) addThread(t instagram.Thread) {
	c := a.chat(t.ID)
	c.title, c.group, c.picture = t.Title, t.Group, t.PictureURL
	if t.Folder != "" {
		c.folder = t.Folder
	}
	for _, u := range append(t.Users, t.Self) {
		a.addUser(u)
	}
	if !t.Group && len(t.Users) > 0 {
		c.user = t.Users[0].ID
		if c.title == "" {
			c.title = t.Users[0].Username
		}
	}
	a.add(t.ID, t.Messages...)
}

// change applies an edit, deletion, reaction or move.
func (a *account) change(ch instagram.Change) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.chats[ch.ThreadID]
	if c == nil {
		return
	}
	if ch.Kind == instagram.ChangeMoved {
		c.folder = ch.Folder
		return
	}
	i := slices.IndexFunc(c.messages, func(o instagram.Message) bool { return o.ID == ch.MessageID })
	if i < 0 {
		return
	}
	m := &c.messages[i]
	switch ch.Kind {
	case instagram.ChangeEdited:
		m.Text = ch.Text
	case instagram.ChangeDeleted:
		c.messages = slices.Delete(c.messages, i, i+1)
	case instagram.ChangeReacted, instagram.ChangeUnreacted:
		// A person has one reaction per message. The slice is replaced, since
		// readers may hold the old one.
		var list []instagram.Reaction
		for _, r := range m.Reactions {
			if r.SenderID != ch.Reaction.SenderID {
				list = append(list, r)
			}
		}
		if ch.Kind == instagram.ChangeReacted {
			list = append(list, ch.Reaction)
		}
		m.Reactions = list
	}
}

// run starts an account, replacing one that runs already.
func (m *Manager) run(stored store.InstagramAccount) {
	ctx, cancel := context.WithCancel(m.ctx)
	a := &account{tenant: stored.TenantID, id: stored.ID, cancel: cancel, done: make(chan struct{}), kick: make(chan struct{}, 1),
		unknown: make(chan string, 32), chats: map[string]*chat{}, users: map[string]instagram.User{}, profiles: map[string]profile{},
		hook: stored.Hook, delivered: stored.DeliveredUntil, sent: map[string]Message{}, viaAPI: map[string]string{},
		view: Account{ID: stored.ID, Username: stored.Username, Status: StatusConnecting, Name: stored.Hook.Name, WebhookURL: stored.Hook.URL}}
	k := key(stored.TenantID, stored.ID)
	m.mu.Lock()
	old := m.accounts[k]
	m.accounts[k] = a
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer close(a.done)
		if old != nil {
			old.cancel()
			<-old.done
		}
		delivered := make(chan struct{})
		go func() {
			defer close(delivered)
			m.deliver(ctx, a)
		}()
		m.keepConnected(ctx, a, stored)
		cancel()
		<-delivered
	}()
}

func (m *Manager) keepConnected(ctx context.Context, a *account, stored store.InstagramAccount) {
	log := m.log.With("tenant", stored.TenantID, "instagram", stored.ID)
	client, err := m.newSession(instagram.Config{
		Cookies: stored.Cookies, UserAgent: stored.UserAgent, Logger: log,
		OnConnected:    func() { m.setStatus(ctx, a, StatusConnected) },
		OnDisconnected: func() { m.setStatus(ctx, a, StatusConnecting) },
		OnMessage: func(msg instagram.Message) error {
			a.mu.Lock()
			_, known := a.chats[msg.ThreadID]
			a.add(msg.ThreadID, msg)
			a.mu.Unlock()
			if !known {
				select {
				case a.unknown <- msg.ThreadID:
				default: // it is loaded when it is opened
				}
			}
			if msg.Partial {
				return nil
			}
			return m.emitMessage(ctx, a, msg.ThreadID, msg)
		},
		OnChange: func(ch instagram.Change) {
			a.change(ch)
			if err := m.emitChange(ctx, a, ch); err != nil && ctx.Err() == nil {
				log.Warn("could not queue an instagram change", "error", err)
			}
		},
	})
	if err != nil {
		log.Error("instagram account cannot start", "error", err)
		m.setStatus(ctx, a, StatusSignedOut)
		return
	}

	saved := stored.Cookies
	save := func() {
		now := client.Cookies()
		if maps.Equal(now, saved) {
			return
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := m.store.UpdateInstagramCookies(sctx, stored.TenantID, stored.ID, now); err != nil {
			log.Warn("could not store renewed cookies", "error", err)
			return
		}
		saved = now
	}
	defer save()

	failures := 0
	for {
		connected, err := m.connectOnce(ctx, a, client, stored.TenantID, save)
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, instagram.ErrLoggedOut):
			log.Warn("instagram account signed out")
			m.setStatus(ctx, a, StatusSignedOut)
			return
		case errors.Is(err, instagram.ErrChallenge):
			log.Warn("instagram account needs a confirmation", "error", err)
			m.setStatus(ctx, a, StatusConfirm)
			return
		case connected:
			failures = 0
		}
		m.setStatus(ctx, a, StatusConnecting)
		failures++
		delay := retry.Delay(failures)
		log.Info("instagram account reconnects", "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// connectOnce loads the page and the inbox, then follows the account until
// something ends the connection. connected reports whether it got that far.
func (m *Manager) connectOnce(ctx context.Context, a *account, client session, tenant string, save func()) (connected bool, err error) {
	if err := client.Load(ctx); err != nil {
		return false, err
	}
	threads, err := client.Inbox(ctx)
	if err != nil {
		return false, err
	}
	a.mu.Lock()
	for _, c := range a.chats {
		c.loaded = false // messages may have been missed while disconnected
	}
	for _, t := range threads {
		a.addThread(t)
	}
	a.client, a.view.Username = client, client.Username()
	var missed []string
	since := a.delivered
	if a.hook.URL != "" {
		missed = a.missedChats(since)
	}
	a.mu.Unlock()
	save()

	runCtx, cancel := context.WithTimeout(ctx, reloadAfter)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(runCtx) }()
	background := make(chan struct{})
	go func() {
		defer close(background)
		m.completeChats(runCtx, a, client, tenant, missed, since)
	}()
	defer func() { cancel(); <-background }()
	t := time.NewTicker(saveEvery)
	defer t.Stop()
	for {
		select {
		case err := <-done:
			return true, err
		case <-t.C:
			save()
		}
	}
}

// completeChats queues for the webhook the messages of the missed chats,
// newer than since, then learns about the chats that the inbox leaves out:
// first the message requests, then each new chat a message arrives in,
// which may be a request too.
func (m *Manager) completeChats(ctx context.Context, a *account, client session, tenant string, missed []string, since time.Time) {
	attempt := func(what string, ask func() error) {
		for i := 1; i <= 4; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(i) * m.pause):
			}
			err := ask()
			if err == nil || ctx.Err() != nil {
				return
			}
			m.log.Warn("could not load "+what, "tenant", tenant, "error", err)
		}
	}
	for _, id := range missed {
		attempt("a missed instagram conversation", func() error { return m.catchUp(ctx, a, client, id, since) })
	}
	attempt("the instagram message requests", func() error {
		a.fetch.Lock()
		threads, err := client.List(ctx, instagram.FolderRequests)
		a.fetch.Unlock()
		if err != nil {
			return err
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, t := range threads {
			t.Folder = instagram.FolderRequests
			a.addThread(t)
		}
		return nil
	})
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-a.unknown:
			attempt("a new instagram chat", func() error { return a.load(ctx, client, id, true) })
		}
	}
}

func (m *Manager) account(tenant, id string) (*account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.accounts[key(tenant, id)]; a != nil {
		return a, nil
	}
	return nil, ErrNotFound
}

// Accounts lists a tenant's accounts by username.
func (m *Manager) Accounts(tenant string) []Account {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Account{}
	for k, a := range m.accounts {
		if strings.HasPrefix(k, tenant+":") {
			a.mu.Lock()
			out = append(out, a.view)
			a.mu.Unlock()
		}
	}
	slices.SortFunc(out, func(x, y Account) int { return strings.Compare(x.Username+x.ID, y.Username+y.ID) })
	return out
}

// Remove disconnects an account and forgets its session.
func (m *Manager) Remove(ctx context.Context, tenant, id string) error {
	a, err := m.account(tenant, id)
	if err != nil {
		return err
	}
	if err := m.store.DeleteInstagramAccount(ctx, tenant, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	m.mu.Lock()
	if k := key(tenant, id); m.accounts[k] == a {
		delete(m.accounts, k)
	}
	m.mu.Unlock()
	a.cancel()
	return nil
}

// --- sign-in ---------------------------------------------------------------------

// SignIn is an open sign-in window of a tenant.
type SignIn struct {
	ID     string
	tenant string
	hook   store.InstagramHook // of the account it adds
	win    window
	cancel context.CancelFunc
	done   chan struct{} // closed when it ended
	result SignInResult  // set before done is closed
}

// SignInResult is how a sign-in ended: with an account or an error for the
// person signing in.
type SignInResult struct {
	Account string `json:"account,omitempty"`
	Error   string `json:"error,omitempty"`
}

// StartSignIn opens a sign-in window. A tenant has one at a time; an older
// one is closed. The account it adds gets hook, unless hook is empty and the
// account was stored already with one.
func (m *Manager) StartSignIn(ctx context.Context, tenant string, hook store.InstagramHook) (*SignIn, error) {
	sctx, cancel := context.WithTimeout(m.ctx, signInTimeout)
	s := &SignIn{ID: rand.Text(), tenant: tenant, hook: hook, cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	for id, o := range m.signIns {
		if o.tenant == tenant {
			o.cancel()
			delete(m.signIns, id)
		}
	}
	if len(m.signIns) >= maxSignIns {
		m.mu.Unlock()
		cancel()
		return nil, ErrBusy
	}
	m.signIns[s.ID] = s // holds the place while the window opens
	m.mu.Unlock()

	win, userAgent, err := m.openWindow(sctx)
	if err != nil {
		cancel()
		m.forget(s)
		return nil, err
	}
	m.mu.Lock()
	s.win = win
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer cancel()
		defer win.Close()
		s.result = m.awaitSignIn(sctx, s, userAgent)
		close(s.done)
		// Whoever watches the window learns the result first.
		select {
		case <-m.ctx.Done():
		case <-time.After(30 * time.Second):
		}
		m.forget(s)
	}()
	return s, nil
}

func (m *Manager) forget(s *SignIn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.signIns[s.ID] == s {
		delete(m.signIns, s.ID)
	}
}

// SignIn returns an open sign-in window of a tenant.
func (m *Manager) SignIn(tenant, id string) (*SignIn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.signIns[id]
	if s == nil || s.tenant != tenant || s.win == nil {
		return nil, ErrNotFound
	}
	return s, nil
}

// awaitSignIn waits until the window holds a session, checks that session
// and starts the account.
func (m *Manager) awaitSignIn(ctx context.Context, s *SignIn, userAgent string) SignInResult {
	t := time.NewTicker(m.signInPoll)
	defer t.Stop()
	attempts := 0
	for {
		select {
		case <-ctx.Done():
			return SignInResult{Error: "The sign-in window was closed."}
		case <-t.C:
		}
		cookies, err := s.win.Cookies(ctx)
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("instagram sign-in window failed", "tenant", s.tenant, "error", err)
			}
			return SignInResult{Error: "The sign-in window was closed."}
		}
		if cookies == nil {
			continue
		}
		id, err := m.adopt(ctx, s.tenant, userAgent, cookies, s.hook)
		if err == nil {
			return SignInResult{Account: id}
		}
		if errors.Is(err, store.ErrQuotaExceeded) {
			return SignInResult{Error: "The account limit is reached."}
		}
		// Instagram may still be asking something in the window.
		attempts++
		m.log.Info("instagram sign-in not complete yet", "tenant", s.tenant, "error", err)
		if attempts >= signInAttempts {
			return SignInResult{Error: "Instagram did not accept the sign-in. Open instagram.com, check for a security question, then try again."}
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * m.signInPoll):
		}
	}
}

// adopt stores and starts the account the cookies belong to.
func (m *Manager) adopt(ctx context.Context, tenant, userAgent string, cookies map[string]string, hook store.InstagramHook) (id string, err error) {
	client, err := m.newSession(instagram.Config{Cookies: cookies, UserAgent: userAgent, Logger: m.log})
	if err != nil {
		return "", err
	}
	if err := client.Load(ctx); err != nil {
		return "", err
	}
	a := store.InstagramAccount{TenantID: tenant, ID: client.AccountID(), Username: client.Username(),
		UserAgent: userAgent, Cookies: client.Cookies(), Hook: hook}
	if err := m.store.SaveInstagramAccount(ctx, a); err != nil {
		return "", fmt.Errorf("igmanager: %w", err)
	}
	// As stored: a known account keeps its webhook and where it was.
	if a, err = m.store.InstagramAccount(ctx, tenant, a.ID); err != nil {
		return "", fmt.Errorf("igmanager: %w", err)
	}
	m.run(a)
	return a.ID, nil
}

// Frame returns the window's picture and a channel closed on a newer one.
func (s *SignIn) Frame() ([]byte, <-chan struct{}, error) { return s.win.Frame() }

// Input passes what the person did to the window.
func (s *SignIn) Input(ctx context.Context, in instagram.Input) error { return s.win.Input(ctx, in) }

// Done is closed when the sign-in ended; Result is valid from then on.
func (s *SignIn) Done() <-chan struct{} { return s.done }

// Result is how the sign-in ended.
func (s *SignIn) Result() SignInResult { return s.result }

// Cancel closes the window.
func (s *SignIn) Cancel() { s.cancel() }
