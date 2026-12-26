package igmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/mdenesfe/wax/internal/instagram"
	"github.com/mdenesfe/wax/internal/manager"
	"github.com/mdenesfe/wax/internal/store"
)

// Webhook delivery policy, as for instances: a failing delivery is retried
// for hookGiveUp after the event was queued.
const (
	hookGiveUp      = 24 * time.Hour
	hookMaxAttempts = 50
	hookIdle        = time.Minute // between looks at an empty queue
)

// Events of an account.
const (
	EventMessage = "instagram.message"
	EventChange  = "instagram.change"
	EventStatus  = "instagram.status"
)

// Envelope is the JSON body of a delivery. It has the shape of the
// instances' deliveries, with the account's name as the instance.
type Envelope struct {
	Event     string    `json:"event"`
	Instance  string    `json:"instance"`
	Account   string    `json:"account"`
	Timestamp time.Time `json:"timestamp"`
	Data      any       `json:"data"`
}

// MessageEvent is the data of instagram.message: a new message, the
// account's own included.
type MessageEvent struct {
	Chat    Chat    `json:"chat"`
	Message Message `json:"message"`
	// SenderName is the sender's full name, when Instagram gave it.
	SenderName string `json:"sender_name,omitempty"`
	// API marks a message the account sent through the API, ClientID the
	// client_id that send was given. Both are known while the server runs.
	API      bool   `json:"api,omitempty"`
	ClientID string `json:"client_id,omitempty"`
}

// ChangeEvent is the data of instagram.change: an edit, a deletion or a
// reaction of a message, or a chat that moved between the inbox and the
// message requests.
type ChangeEvent struct {
	Kind      instagram.ChangeKind `json:"kind"`
	ChatID    string               `json:"chat_id"`
	MessageID string               `json:"message_id,omitempty"`
	Text      string               `json:"text,omitempty"`     // of an edit
	Reaction  *Reaction            `json:"reaction,omitempty"` // without the emoji when removed
	Request   bool                 `json:"request,omitempty"`  // of a move: the chat is a message request now
}

// StatusEvent is the data of instagram.status.
type StatusEvent struct {
	Username string `json:"username"`
	Status   Status `json:"status"`
}

// emit queues an event for the account's webhook. An account without one
// queues nothing. until is the time of a message event, see
// store.EnqueueInstagramWebhook.
func (m *Manager) emit(ctx context.Context, a *account, event string, data any, until time.Time) error {
	a.mu.Lock()
	hook := a.hook
	a.mu.Unlock()
	if hook.URL == "" {
		return nil
	}
	body, err := json.Marshal(Envelope{Event: event, Instance: hook.Name, Account: a.id, Timestamp: time.Now().UTC(), Data: data})
	if err != nil {
		return err
	}
	if err := m.store.EnqueueInstagramWebhook(ctx, a.tenant, a.id, event, body, until); err != nil {
		return err
	}
	a.mu.Lock()
	if until.After(a.delivered) {
		a.delivered = until
	}
	a.mu.Unlock()
	select {
	case a.kick <- struct{}{}:
	default:
	}
	return nil
}

// emitMessage queues a message of a chat; a.mu is not held.
func (m *Manager) emitMessage(ctx context.Context, a *account, chatID string, msg instagram.Message) error {
	a.mu.Lock()
	c := a.chats[chatID]
	if c == nil {
		a.mu.Unlock()
		return nil
	}
	ev := MessageEvent{Chat: Chat{ID: chatID, Title: c.title, Group: c.group, Request: c.request(), UserID: c.user}, Message: view(msg)}
	if !msg.Own {
		ev.SenderName = a.users[msg.Sender.ID].Name
	} else if clientID, ok := a.viaAPI[msg.ClientID]; ok && msg.ClientID != "" {
		ev.API, ev.ClientID = true, clientID
	}
	a.mu.Unlock()
	return m.emit(ctx, a, EventMessage, ev, msg.Time)
}

// emitChange queues a change; a.mu is not held.
func (m *Manager) emitChange(ctx context.Context, a *account, ch instagram.Change) error {
	ev := ChangeEvent{Kind: ch.Kind, ChatID: ch.ThreadID, MessageID: ch.MessageID, Text: ch.Text}
	switch ch.Kind {
	case instagram.ChangeReacted, instagram.ChangeUnreacted:
		ev.Reaction = &Reaction{Emoji: ch.Reaction.Emoji, FromMe: ch.Reaction.Own}
	case instagram.ChangeMoved:
		ev.MessageID = ""
		ev.Request = ch.Folder == instagram.FolderRequests || ch.Folder == instagram.FolderSpam
	}
	return m.emit(ctx, a, EventChange, ev, time.Time{})
}

// catchUp queues the messages of a chat newer than since, which arrived
// while the account was not connected. Instagram answers a chat's latest
// 20 messages: more than that are missed.
func (m *Manager) catchUp(ctx context.Context, a *account, client session, chatID string, since time.Time) error {
	if err := a.load(ctx, client, chatID, true); err != nil {
		return err
	}
	a.mu.Lock()
	var missed []instagram.Message
	if c := a.chats[chatID]; c != nil {
		for _, msg := range c.messages {
			if msg.Time.After(since) && !msg.Partial {
				missed = append(missed, msg)
			}
		}
	}
	a.mu.Unlock()
	for _, msg := range missed {
		if err := m.emitMessage(ctx, a, chatID, msg); err != nil {
			return err
		}
	}
	return nil
}

// missedChats returns the chats whose latest message is newer than since,
// the oldest first; a.mu is held.
func (a *account) missedChats(since time.Time) []string {
	type seen struct {
		id   string
		last time.Time
	}
	var list []seen
	for id, c := range a.chats {
		if n := len(c.messages); n > 0 && c.messages[n-1].Time.After(since) {
			list = append(list, seen{id, c.messages[n-1].Time})
		}
	}
	slices.SortFunc(list, func(x, y seen) int { return x.last.Compare(y.last) })
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = s.id
	}
	return out
}

// deliver sends the account's queued events in order until ctx ends.
func (m *Manager) deliver(ctx context.Context, a *account) {
	for {
		wait, err := m.deliverOne(ctx, a)
		if err != nil && ctx.Err() == nil {
			m.log.Warn("instagram webhook delivery error", "tenant", a.tenant, "instagram", a.id, "error", err)
		}
		if wait == 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-a.kick:
		case <-time.After(wait):
		}
	}
}

// deliverOne attempts the head of the queue and returns how long to wait
// before the next call (0 = immediately).
func (m *Manager) deliverOne(ctx context.Context, a *account) (time.Duration, error) {
	it, due, err := m.store.NextInstagramWebhook(ctx, a.tenant, a.id)
	if err != nil {
		return m.hookRetry.Min, err
	}
	if it == nil {
		if due != nil {
			return max(time.Until(*due), time.Millisecond), nil
		}
		return hookIdle, nil
	}
	a.mu.Lock()
	hook := a.hook
	a.mu.Unlock()
	if hook.URL == "" {
		// Webhook removed meanwhile: drop what is queued.
		return 0, m.store.MarkInstagramWebhook(ctx, it.ID, "dead", time.Now(), "no webhook url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook.URL, bytes.NewReader(it.Payload))
	if err != nil {
		return 0, m.store.MarkInstagramWebhook(ctx, it.ID, "dead", time.Now(), err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wax-webhook/1")
	req.Header.Set("X-Wax-Event", it.Event)
	req.Header.Set("X-Wax-Delivery", "ig-"+strconv.FormatInt(it.ID, 10))
	req.Header.Set("X-Wax-Instance", hook.Name)
	if len(hook.Secret) > 0 {
		req.Header.Set("X-Wax-Signature", manager.Sign(hook.Secret, it.Payload))
	}
	resp, err := m.hooks.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return 0, m.store.MarkInstagramWebhook(ctx, it.ID, "delivered", time.Now(), "")
		}
		err = fmt.Errorf("http %d", resp.StatusCode)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if it.Attempts+1 >= hookMaxAttempts || time.Since(it.Created) >= hookGiveUp {
		m.log.Error("instagram webhook delivery given up", "tenant", a.tenant, "instagram", a.id, "event", it.Event, "error", err)
		return 0, m.store.MarkInstagramWebhook(ctx, it.ID, "dead", time.Now(), err.Error())
	}
	delay := m.hookRetry.Delay(it.Attempts + 1)
	if merr := m.store.MarkInstagramWebhook(ctx, it.ID, "pending", time.Now().Add(delay), err.Error()); merr != nil {
		return delay, merr
	}
	return delay, err
}

// SetHook changes where an account's events go.
func (m *Manager) SetHook(ctx context.Context, tenant, id string, h store.InstagramHook) error {
	a, err := m.account(tenant, id)
	if err != nil {
		return err
	}
	if err := m.store.SetInstagramHook(ctx, tenant, id, h); err != nil {
		return err
	}
	a.mu.Lock()
	if a.hook.URL != h.URL {
		a.delivered = time.Now()
	}
	a.hook, a.view.Name, a.view.WebhookURL = h, h.Name, h.URL
	a.mu.Unlock()
	select {
	case a.kick <- struct{}{}:
	default:
	}
	return nil
}
