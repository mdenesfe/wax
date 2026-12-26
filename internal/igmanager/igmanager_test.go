package igmanager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdenesfe/wax/internal/backoff"
	"github.com/mdenesfe/wax/internal/instagram"
	"github.com/mdenesfe/wax/internal/store"
)

// fakeSession is an Instagram account that works until its session ends.
type fakeSession struct {
	cfg   instagram.Config
	out   chan error
	loads int // answers to Thread
	sends int

	accepted []string
}

func (f *fakeSession) Load(context.Context) error {
	if f.cfg.Cookies["sessionid"] == "bad" {
		return instagram.ErrLoggedOut
	}
	return nil
}

func (f *fakeSession) Inbox(context.Context) ([]instagram.Thread, error) {
	return []instagram.Thread{{ID: "t1", Title: "Ayse", Messages: []instagram.Message{{ID: "m1", Partial: true, Snippet: "Selam", Sender: instagram.User{ID: "7", Username: "ayse"}, Time: time.Unix(1, 0)}}}}, nil
}

func (f *fakeSession) Run(ctx context.Context) error {
	f.cfg.OnConnected()
	// The first is in the inbox already.
	_ = f.cfg.OnMessage(instagram.Message{ID: "m1", ThreadID: "t1", Text: "Selam", Sender: instagram.User{ID: "7", Username: "ayse"}, Time: time.Unix(1, 0)})
	_ = f.cfg.OnMessage(instagram.Message{ID: "m2", ThreadID: "t2", Text: "Merhaba", Sender: instagram.User{ID: "8", Username: "ali"}, Time: time.Unix(2, 0)})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-f.out:
		return err
	}
}

func (f *fakeSession) SendText(_ context.Context, id, text, clientID string) (string, error) {
	if id == "t3" && len(f.accepted) != 1 {
		return "", errors.New("the request was not accepted")
	}
	f.sends++
	// The echo may arrive before the answer.
	_ = f.cfg.OnMessage(instagram.Message{ID: "sent", ThreadID: id, Own: true, ClientID: clientID, Text: text, Time: time.Unix(3, 0)})
	return "sent", nil
}
func (f *fakeSession) Thread(_ context.Context, id string) (instagram.Thread, error) {
	photo := instagram.Message{ID: "m0", Time: time.Unix(0, 0), Media: []instagram.Media{{Kind: "image", URL: "old"}},
		Reactions: []instagram.Reaction{{Emoji: "❤", SenderID: "7"}}}
	f.loads++
	if f.loads > 1 {
		photo.Media[0].URL = "fresh"
	}
	return instagram.Thread{ID: id, Title: "Ayse", Users: []instagram.User{{ID: "7", Username: "ayse", PictureURL: "pp"}},
		Messages: []instagram.Message{photo}, Older: "cursor"}, nil
}
func (f *fakeSession) List(_ context.Context, folder instagram.Folder) ([]instagram.Thread, error) {
	return []instagram.Thread{{ID: "t3", Title: "Veli", Folder: folder, Messages: []instagram.Message{{ID: "r1", Partial: true, Snippet: "Merhaba", Time: time.Unix(0, 0)}}}}, nil
}
func (f *fakeSession) Accept(_ context.Context, id string) error {
	f.accepted = append(f.accepted, id)
	return nil
}
func (f *fakeSession) Older(_ context.Context, _, cursor string) ([]instagram.Message, string, error) {
	if cursor != "cursor" {
		return nil, "", errors.New("unknown cursor")
	}
	return []instagram.Message{{ID: "old", Time: time.Unix(-5, 0), Text: "eski"}}, "", nil
}
func (f *fakeSession) Profile(_ context.Context, id string) (*instagram.Profile, error) {
	return &instagram.Profile{ID: id, Biography: "bio"}, nil
}
func (f *fakeSession) Download(_ context.Context, u string) (io.ReadCloser, string, error) {
	if u == "old" {
		return nil, "", instagram.ErrExpired
	}
	return io.NopCloser(strings.NewReader(u)), "image/jpeg", nil
}
func (f *fakeSession) Cookies() map[string]string { return map[string]string{"sessionid": "renewed"} }
func (f *fakeSession) Username() string           { return "vakif" }
func (f *fakeSession) AccountID() string          { return "42" }

type fakeWindow struct {
	mu      sync.Mutex
	cookies map[string]string
	closed  bool
}

func (w *fakeWindow) Frame() ([]byte, <-chan struct{}, error)      { return nil, nil, nil }
func (w *fakeWindow) Input(context.Context, instagram.Input) error { return nil }
func (w *fakeWindow) Close()                                       { w.mu.Lock(); w.closed = true; w.mu.Unlock() }
func (w *fakeWindow) Cookies(context.Context) (map[string]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cookies, nil
}

func (w *fakeWindow) isClosed() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.closed }

type env struct {
	hook   store.InstagramHook // of the accounts that sign in
	st     *store.Store
	tenant string
	window *fakeWindow
	out    chan error
}

func setup(t *testing.T, quota int) *env {
	dsn := os.Getenv("WAX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("WAX_TEST_DATABASE_URL not set")
	}
	st, err := store.Open(t.Context(), dsn, bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{st: st, tenant: fmt.Sprintf("ig-%d", time.Now().UnixNano()), window: &fakeWindow{}, out: make(chan error)}
	if err := st.CreateTenant(t.Context(), &store.Tenant{ID: e.tenant, MaxInstances: quota}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = st.DeleteInstagramAccount(context.Background(), e.tenant, "42")
		if err := st.DeleteTenant(context.Background(), e.tenant); err != nil {
			t.Error(err)
		}
		st.Close()
	})
	return e
}

func (e *env) manager(t *testing.T) *Manager {
	m := New(e.st, slog.New(slog.DiscardHandler), "", http.DefaultClient)
	m.signInPoll, m.pause = time.Millisecond, time.Millisecond
	m.hookRetry = backoff.Policy{Min: time.Millisecond, Max: 10 * time.Millisecond}
	// The user agent names the test: the manager also starts accounts that
	// other tests have in the same database.
	m.newSession = func(cfg instagram.Config) (session, error) {
		f := &fakeSession{cfg: cfg}
		if cfg.UserAgent == e.tenant {
			f.out = e.out
		}
		return f, nil
	}
	m.openWindow = func(context.Context) (window, string, error) { return e.window, e.tenant, nil }
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

func (e *env) status(m *Manager) Status {
	for _, a := range m.Accounts(e.tenant) {
		return a.Status
	}
	return ""
}

func (e *env) signIn(t *testing.T, m *Manager) SignInResult {
	t.Helper()
	s, err := m.StartSignIn(t.Context(), e.tenant, e.hook)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SignIn("other", s.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant's sign-in: %v", err)
	}
	e.window.mu.Lock()
	e.window.cookies = map[string]string{"sessionid": "s", "csrftoken": "c", "ds_user_id": "42"}
	e.window.mu.Unlock()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("sign-in did not end")
	}
	return s.Result()
}

func TestSignInAddsAccount(t *testing.T) {
	e := setup(t, 0)
	m := e.manager(t)
	if r := e.signIn(t, m); r.Account != "42" || r.Error != "" {
		t.Fatalf("result %+v", r)
	}
	eventually(t, "connected", func() bool { return e.status(m) == StatusConnected })
	// The new chat t2 is loaded in the background, which gives it its title.
	find := func(id string) (c Chat) {
		list, _ := m.Chats(e.tenant, "42")
		for _, x := range list {
			if x.ID == id {
				c = x
			}
		}
		return c
	}
	eventually(t, "all chats", func() bool { return find("t1").Title == "Ayse" && find("t2").Title == "Ayse" && find("t3").Request })
	if find("t1").Request || find("t2").Request {
		t.Error("a chat of the inbox is shown as a request")
	}
	for range 2 { // the second answer must not accept again
		if _, err := m.Send(t.Context(), e.tenant, "42", "t3", "Aleykum selam", ""); err != nil {
			t.Fatal(err)
		}
	}
	if find("t3").Request {
		t.Error("the answered request is still one")
	}
	if _, err := m.Send(t.Context(), e.tenant, "42", "t1", "Aleykum selam", ""); err != nil {
		t.Fatal(err)
	}
	e.checkConversation(t, m)
	if _, err := m.Send(t.Context(), e.tenant, "42", "unknown", "x", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("sending to an unknown chat: %v", err)
	}
	if _, err := m.Chats("other", "42"); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant's account: %v", err)
	}
	if err := e.st.DeleteTenant(t.Context(), e.tenant); !errors.Is(err, store.ErrTenantNotEmpty) {
		t.Errorf("deleting a tenant with an account: %v", err)
	}
	m.Stop()
	if !e.window.isClosed() {
		t.Error("window left open")
	}

	// A restart connects the stored account again, with the renewed cookies.
	list, err := e.st.InstagramAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range list {
		found = found || a.TenantID == e.tenant && a.Cookies["sessionid"] == "renewed" && a.UserAgent == e.tenant
	}
	if !found {
		t.Error("the account is not stored with its renewed cookies")
	}
	m = e.manager(t)
	defer m.Stop()
	eventually(t, "connected after a restart", func() bool { return e.status(m) == StatusConnected })

	e.out <- instagram.ErrLoggedOut
	eventually(t, "signed out", func() bool { return e.status(m) == StatusSignedOut })
	if _, err := m.Send(t.Context(), e.tenant, "42", "t1", "x", ""); !errors.Is(err, ErrOffline) {
		t.Errorf("sending while signed out: %v", err)
	}
	if r := e.signIn(t, m); r.Account != "42" {
		t.Fatalf("signing in again: %+v", r)
	}
	eventually(t, "connected again", func() bool { return e.status(m) == StatusConnected })
	if err := m.Remove(t.Context(), e.tenant, "42"); err != nil || len(m.Accounts(e.tenant)) != 0 {
		t.Errorf("remove: %v", err)
	}
}

// checkConversation reads the chat t1 the way the interface does.
func (e *env) checkConversation(t *testing.T, m *Manager) {
	t.Helper()
	ctx := t.Context()
	ids := func() string {
		msgs, err := m.Messages(ctx, e.tenant, "42", "t1")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, x := range msgs {
			out = append(out, x.ID)
		}
		return strings.Join(out, " ")
	}
	if got := ids(); got != "m0 m1 sent" {
		t.Errorf("messages %s", got)
	}
	if err := m.LoadOlder(ctx, e.tenant, "42", "t1"); err != nil {
		t.Fatal(err)
	}
	if got := ids(); got != "old m0 m1 sent" {
		t.Errorf("with older messages: %s", got)
	}
	chats, _ := m.Chats(e.tenant, "42")
	for _, c := range chats {
		if c.ID == "t1" && (c.HasOlder || c.UserID != "7") {
			t.Errorf("chat %+v", c)
		}
	}

	read := func(f *File, err error) string {
		if err != nil {
			return err.Error()
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		return string(b)
	}
	if got := read(m.ChatPicture(ctx, e.tenant, "42", "t1")); got != "pp" {
		t.Errorf("chat picture: %s", got)
	}
	if got := read(m.MediaFile(ctx, e.tenant, "42", "t1", "m0", 0, false)); got != "fresh" {
		t.Errorf("a file whose URL had expired: %s", got)
	}
	if _, err := m.MediaFile(ctx, e.tenant, "42", "t1", "m0", 1, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("a file that does not exist: %v", err)
	}
	if p, err := m.Profile(ctx, e.tenant, "42", "7"); err != nil || p.Biography != "bio" {
		t.Errorf("profile %+v, %v", p, err)
	}
	if _, err := m.Profile(ctx, e.tenant, "42", "stranger"); !errors.Is(err, ErrNotFound) {
		t.Errorf("profile of a stranger: %v", err)
	}

	a, _ := m.account(e.tenant, "42")
	react := func(kind instagram.ChangeKind, emoji string) int {
		a.change(instagram.Change{Kind: kind, ThreadID: "t1", MessageID: "m0", Reaction: instagram.Reaction{Emoji: emoji, SenderID: "7"}})
		msgs, _ := m.Messages(ctx, e.tenant, "42", "t1")
		return len(msgs[1].Reactions)
	}
	if n := react(instagram.ChangeReacted, "👍"); n != 1 {
		t.Errorf("%d reactions of one person", n)
	}
	if n := react(instagram.ChangeUnreacted, ""); n != 0 {
		t.Errorf("%d reactions after removing it", n)
	}
	a.change(instagram.Change{Kind: instagram.ChangeDeleted, ThreadID: "t1", MessageID: "m0"})
	if got := ids(); got != "old m1 sent" {
		t.Errorf("after a deletion: %s", got)
	}
}

func TestSignInHonorsQuota(t *testing.T) {
	e := setup(t, 1)
	if err := e.st.SaveInstagramAccount(t.Context(), store.InstagramAccount{TenantID: e.tenant, ID: "7", Cookies: map[string]string{"sessionid": "bad"}}); err != nil {
		t.Fatal(err)
	}
	defer e.st.DeleteInstagramAccount(context.Background(), e.tenant, "7")
	m := e.manager(t)
	defer m.Stop()
	if r := e.signIn(t, m); r.Error == "" {
		t.Errorf("result %+v", r)
	}
}
