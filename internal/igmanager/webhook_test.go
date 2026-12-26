package igmanager

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mdenesfe/wax/internal/instagram"
	"github.com/mdenesfe/wax/internal/manager"
	"github.com/mdenesfe/wax/internal/store"
)

// hookServer collects deliveries; the first answer fails, so the queue must
// retry in order.
type hookServer struct {
	*httptest.Server
	mu     sync.Mutex
	failed bool
	got    []Envelope
	data   []json.RawMessage
}

func newHookServer(t *testing.T, secret string) *hookServer {
	h := &hookServer{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Wax-Signature") != manager.Sign([]byte(secret), body) {
			t.Errorf("bad signature on %s", r.Header.Get("X-Wax-Event"))
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !h.failed {
			h.failed = true
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var env struct {
			Envelope
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			t.Error(err)
		}
		h.got, h.data = append(h.got, env.Envelope), append(h.data, env.Data)
	}))
	t.Cleanup(h.Close)
	return h
}

// messages returns the ids of the delivered messages, in order.
func (h *hookServer) messages(t *testing.T) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var ids []string
	for i, env := range h.got {
		if env.Event != EventMessage {
			continue
		}
		var ev MessageEvent
		if err := json.Unmarshal(h.data[i], &ev); err != nil {
			t.Fatal(err)
		}
		if env.Instance != "f_hook" || env.Account != "42" || ev.Chat.ID == "" {
			t.Errorf("delivery %+v %+v", env, ev)
		}
		ids = append(ids, ev.Message.ID)
	}
	return ids
}

func (h *hookServer) has(event string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.ContainsFunc(h.got, func(e Envelope) bool { return e.Event == event })
}

func TestWebhookDeliversMessages(t *testing.T) {
	e := setup(t, 0)
	hook := newHookServer(t, "hook-secret")
	e.hook = store.InstagramHook{Name: "f_hook", URL: hook.URL, Secret: []byte("hook-secret")}
	m := e.manager(t)
	defer m.Stop()
	if r := e.signIn(t, m); r.Account != "42" {
		t.Fatalf("result %+v", r)
	}
	eventually(t, "messages delivered", func() bool { return slices.Equal(hook.messages(t), []string{"m1", "m2"}) })
	eventually(t, "status delivered", func() bool { return hook.has(EventStatus) })
	if a := m.Accounts(e.tenant); len(a) != 1 || a[0].Name != "f_hook" || a[0].WebhookURL != hook.URL {
		t.Errorf("accounts %+v", a)
	}

	// After a reconnect, the messages newer than what was delivered are.
	a, err := m.account(e.tenant, "42")
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	client := a.client
	missed := a.missedChats(time.Unix(1, 500))
	a.mu.Unlock()
	if !slices.Equal(missed, []string{"t2"}) {
		t.Errorf("missed chats %v", missed)
	}
	// A repeated send with the same client id is not sent again.
	for range 2 {
		if _, err := m.Send(t.Context(), e.tenant, "42", "t1", "Aleykum selam", "c1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := client.(*fakeSession).sends; n != 1 {
		t.Errorf("sent %d times", n)
	}
	eventually(t, "echo of the send delivered", func() bool {
		hook.mu.Lock()
		defer hook.mu.Unlock()
		for i, env := range hook.got {
			var ev MessageEvent
			if env.Event == EventMessage && json.Unmarshal(hook.data[i], &ev) == nil && ev.Message.ID == "sent" {
				return ev.API && ev.ClientID == "c1" && ev.Message.FromMe
			}
		}
		return false
	})

	if err := m.catchUp(t.Context(), a, client, "t1", time.Unix(-1, 0)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "missed message delivered", func() bool { return slices.Contains(hook.messages(t), "m0") })

	// Without a webhook nothing is queued.
	if err := m.SetHook(t.Context(), e.tenant, "42", store.InstagramHook{}); err != nil {
		t.Fatal(err)
	}
	n := len(hook.messages(t))
	if err := m.emitMessage(t.Context(), a, "t1", instagram.Message{ID: "late", Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if len(hook.messages(t)) != n {
		t.Error("a message was delivered without a webhook")
	}
}
