package igmanager

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/mdenesfe/wax/internal/instagram"
)

// Chat is a conversation as shown through the API.
type Chat struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Group bool   `json:"group"`
	// Request marks a message request: Send accepts it first.
	Request bool `json:"request"`
	// UserID is the other person's profile id, in a direct chat.
	UserID string `json:"user_id,omitempty"`
	// HasOlder tells that Instagram has messages before the known ones.
	HasOlder    bool     `json:"has_older"`
	LastMessage *Message `json:"last_message,omitempty"`

	last time.Time // orders the list
}

// Message is a message as shown through the API.
type Message struct {
	ID        string     `json:"id"`
	FromMe    bool       `json:"from_me"`
	Sender    string     `json:"sender,omitempty"` // username
	SenderID  string     `json:"sender_id,omitempty"`
	Timestamp time.Time  `json:"timestamp"`
	Text      string     `json:"text,omitempty"`
	Snippet   string     `json:"snippet,omitempty"`
	Type      string     `json:"type,omitempty"` // Instagram's content type
	System    bool       `json:"system,omitempty"`
	Forwarded bool       `json:"forwarded,omitempty"`
	ViewOnce  bool       `json:"view_once,omitempty"`
	Media     []Media    `json:"media,omitempty"`
	Share     *Share     `json:"share,omitempty"`
	Reactions []Reaction `json:"reactions,omitempty"`
	ReplyTo   *Reply     `json:"reply_to,omitempty"`
}

// Media is a file of a message.
type Media struct {
	Kind    string `json:"kind"` // image, video, voice or sticker
	Preview bool   `json:"preview"`
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
	Seconds int    `json:"seconds,omitempty"`
}

// Share is a shared post, reel, story, profile or link.
type Share struct {
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
	Caption  string `json:"caption,omitempty"`
	URL      string `json:"url,omitempty"`
	Picture  bool   `json:"picture"`
}

// Reaction is an emoji on a message.
type Reaction struct {
	Emoji  string `json:"emoji"`
	FromMe bool   `json:"from_me"`
}

// Reply is the message another one answers.
type Reply struct {
	ID     string `json:"id"`
	FromMe bool   `json:"from_me"`
	Text   string `json:"text,omitempty"`
}

func view(m instagram.Message) Message {
	v := Message{ID: m.ID, FromMe: m.Own, Sender: m.Sender.Username, SenderID: m.Sender.ID, Timestamp: m.Time, Text: m.Text,
		Snippet: m.Snippet, Type: m.Type, System: m.System, Forwarded: m.Forwarded, ViewOnce: m.ViewOnce}
	for _, x := range m.Media {
		v.Media = append(v.Media, Media{Kind: x.Kind, Preview: x.PreviewURL != "", Width: x.Width, Height: x.Height, Seconds: int(x.Duration.Round(time.Second) / time.Second)})
	}
	if s := m.Share; s != nil {
		v.Share = &Share{Title: s.Title, Subtitle: s.Subtitle, Caption: s.Caption, URL: s.URL, Picture: s.ImageURL != ""}
	}
	for _, r := range m.Reactions {
		v.Reactions = append(v.Reactions, Reaction{Emoji: r.Emoji, FromMe: r.Own})
	}
	if r := m.ReplyTo; r != nil {
		v.ReplyTo = &Reply{ID: r.ID, FromMe: r.Own, Text: r.Text}
	}
	return v
}

// Chats lists an account's conversations, the most recent first.
func (m *Manager) Chats(tenant, id string) ([]Chat, error) {
	a, err := m.account(tenant, id)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Chat, 0, len(a.chats))
	for id, c := range a.chats {
		v := Chat{ID: id, Title: c.title, Group: c.group, Request: c.request(), UserID: c.user, HasOlder: c.hasOlder()}
		if n := len(c.messages); n > 0 {
			last := view(c.messages[n-1])
			v.LastMessage, v.last = &last, last.Timestamp
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(x, y Chat) int {
		if c := y.last.Compare(x.last); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	return out, nil
}

func (c *chat) request() bool {
	return c.folder == instagram.FolderRequests || c.folder == instagram.FolderSpam
}

func (c *chat) hasOlder() bool { return c.older != "" && len(c.messages) < maxMessages }

// lookup returns an account with one of its chats and its connection.
func (m *Manager) lookup(tenant, id, chatID string) (a *account, client session, status Status, err error) {
	a, err = m.account(tenant, id)
	if err != nil {
		return nil, nil, "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.chats[chatID] == nil {
		return nil, nil, "", ErrNotFound
	}
	return a, a.client, a.view.Status, nil
}

// load asks Instagram for the latest messages of a chat, unless they are
// known (force asks anyway, for fresh file URLs).
func (a *account) load(ctx context.Context, client session, chatID string, force bool) error {
	a.fetch.Lock()
	defer a.fetch.Unlock()
	a.mu.Lock()
	c := a.chats[chatID]
	skip := c == nil || !force && (c.loaded || time.Now().Before(c.retryAt))
	a.mu.Unlock()
	if skip {
		return nil
	}
	t, err := client.Thread(ctx, chatID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		c.retryAt = time.Now().Add(retryThread)
		return err
	}
	t.ID = chatID
	a.addThread(t)
	c.loaded = true
	if !c.paged {
		c.older = t.Older
	}
	return nil
}

// Messages returns the messages known of a chat, the oldest first. The first
// call for a chat loads the latest ones from Instagram; if that fails, what
// is known is returned.
func (m *Manager) Messages(ctx context.Context, tenant, id, chatID string) ([]Message, error) {
	a, client, status, err := m.lookup(tenant, id, chatID)
	if err != nil {
		return nil, err
	}
	if client != nil && status == StatusConnected {
		if err := a.load(ctx, client, chatID, false); err != nil {
			m.log.Warn("could not load an instagram conversation", "tenant", tenant, "instagram", id, "error", err)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []Message{}
	if c := a.chats[chatID]; c != nil {
		for _, x := range c.messages {
			out = append(out, view(x))
		}
	}
	return out, nil
}

// LoadOlder adds a page of older messages to a chat.
func (m *Manager) LoadOlder(ctx context.Context, tenant, id, chatID string) error {
	a, client, status, err := m.lookup(tenant, id, chatID)
	if err != nil {
		return err
	}
	if client == nil || status != StatusConnected {
		return ErrOffline
	}
	a.fetch.Lock()
	defer a.fetch.Unlock()
	a.mu.Lock()
	c := a.chats[chatID]
	cursor, more := c.older, c.hasOlder()
	a.mu.Unlock()
	if !more {
		return nil
	}
	list, older, err := client.Older(ctx, chatID, cursor)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.add(chatID, list...)
	c.older, c.paged = older, true
	return nil
}

// Profile returns the profile of a person the account has a chat with.
func (m *Manager) Profile(ctx context.Context, tenant, id, userID string) (*instagram.Profile, error) {
	a, err := m.account(tenant, id)
	if err != nil {
		return nil, err
	}
	a.fetch.Lock()
	defer a.fetch.Unlock()
	a.mu.Lock()
	client, status := a.client, a.view.Status
	_, known := a.users[userID]
	p := a.profiles[userID]
	a.mu.Unlock()
	switch {
	case !known:
		return nil, ErrNotFound
	case p.Profile != nil && time.Since(p.at) < profileAge:
		return p.Profile, nil
	case client == nil || status != StatusConnected:
		return nil, ErrOffline
	}
	fresh, err := client.Profile(ctx, userID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.profiles[userID] = profile{fresh, time.Now()}
	a.mu.Unlock()
	return fresh, nil
}

// File is an opened download.
type File struct {
	io.ReadCloser
	ContentType string
}

// UserPicture opens a person's profile picture.
func (m *Manager) UserPicture(ctx context.Context, tenant, id, userID string) (*File, error) {
	a, err := m.account(tenant, id)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	client, fileURL := a.client, a.users[userID].PictureURL
	a.mu.Unlock()
	return open(ctx, client, fileURL)
}

// ChatPicture opens the picture of a group, or of the other person.
func (m *Manager) ChatPicture(ctx context.Context, tenant, id, chatID string) (*File, error) {
	a, client, _, err := m.lookup(tenant, id, chatID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	c := a.chats[chatID]
	fileURL := c.picture
	if fileURL == "" && !c.group {
		fileURL = a.users[c.user].PictureURL
	}
	a.mu.Unlock()
	return open(ctx, client, fileURL)
}

func open(ctx context.Context, client session, fileURL string) (*File, error) {
	if fileURL == "" || client == nil {
		return nil, ErrNotFound
	}
	body, contentType, err := client.Download(ctx, fileURL)
	if err != nil {
		return nil, err
	}
	return &File{body, contentType}, nil
}

// MediaFile opens file n of a message, or the picture shown before a video
// is played.
func (m *Manager) MediaFile(ctx context.Context, tenant, id, chatID, messageID string, n int, preview bool) (*File, error) {
	return m.messageFile(ctx, tenant, id, chatID, messageID, func(x instagram.Message) string {
		if n < 0 || n >= len(x.Media) {
			return ""
		}
		if preview {
			return x.Media[n].PreviewURL
		}
		return x.Media[n].URL
	})
}

// SharePicture opens the picture of what a message shares.
func (m *Manager) SharePicture(ctx context.Context, tenant, id, chatID, messageID string) (*File, error) {
	return m.messageFile(ctx, tenant, id, chatID, messageID, func(x instagram.Message) string {
		if x.Share == nil {
			return ""
		}
		return x.Share.ImageURL
	})
}

func (m *Manager) messageFile(ctx context.Context, tenant, id, chatID, messageID string, pick func(instagram.Message) string) (*File, error) {
	a, client, _, err := m.lookup(tenant, id, chatID)
	if err != nil {
		return nil, err
	}
	find := func() string {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, x := range a.chats[chatID].messages {
			if x.ID == messageID {
				return pick(x)
			}
		}
		return ""
	}
	old := find()
	f, err := open(ctx, client, old)
	if !errors.Is(err, instagram.ErrExpired) {
		return f, err
	}
	if err := a.load(ctx, client, chatID, true); err != nil {
		return nil, err
	}
	if fresh := find(); fresh != old {
		return open(ctx, client, fresh)
	}
	return nil, ErrNotFound // too far back for a fresh URL
}

// Send answers in an existing chat, accepting it first if it is a message
// request. Starting a conversation is not possible. A send with the
// clientID of an earlier one answers that message instead of sending again.
func (m *Manager) Send(ctx context.Context, tenant, id, chatID, text, clientID string) (Message, error) {
	a, client, status, err := m.lookup(tenant, id, chatID)
	if err != nil {
		return Message{}, err
	}
	a.mu.Lock()
	earlier, repeated := a.sent[clientID]
	a.mu.Unlock()
	if clientID != "" && repeated {
		return earlier, nil
	}
	if client == nil || status != StatusConnected {
		return Message{}, ErrOffline
	}
	a.mu.Lock()
	c := a.chats[chatID]
	request := c.request()
	a.mu.Unlock()
	if request {
		if err := client.Accept(ctx, chatID); err != nil {
			return Message{}, err
		}
		a.mu.Lock()
		c.folder = instagram.FolderInbox
		a.mu.Unlock()
	}
	// The echo of the message carries the id chosen here, which tells the
	// webhook that it was sent through the API.
	igClientID := instagram.NewClientID()
	a.mu.Lock()
	a.viaAPI[igClientID] = clientID
	a.viaAPIOrder = append(a.viaAPIOrder, igClientID)
	if len(a.viaAPIOrder) > maxSent {
		delete(a.viaAPI, a.viaAPIOrder[0])
		a.viaAPIOrder = a.viaAPIOrder[1:]
	}
	a.mu.Unlock()
	msgID, err := client.SendText(ctx, chatID, text, igClientID)
	if err != nil {
		return Message{}, err
	}
	sent := instagram.Message{ID: msgID, ThreadID: chatID, Own: true, Time: time.Now(), Text: text,
		Sender: instagram.User{ID: client.AccountID(), Username: client.Username()}}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.add(chatID, sent)
	v := view(sent)
	if clientID != "" {
		a.sent[clientID] = v
		a.sentOrder = append(a.sentOrder, clientID)
		if len(a.sentOrder) > maxSent {
			delete(a.sent, a.sentOrder[0])
			a.sentOrder = a.sentOrder[1:]
		}
	}
	return v, nil
}
