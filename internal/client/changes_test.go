package client

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/store"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
)

// TestLiveEditAndRevoke: an incoming edit and revoke change the stored
// message they refer to and are not stored as messages of their own.
func TestLiveEditAndRevoke(t *testing.T) {
	h, _, _ := loggedIn(t, nil)
	chat := wabin.JID{User: bobLID.User, Server: wabin.ServerLID}
	device := wabin.JID{User: bobLID.User, Device: 3, Server: wabin.ServerLID}
	at := time.Now().Truncate(time.Second)
	cl := h.client
	cl.storeLiveMessage(h.ctx, chat, device, "E1", false, at, "Bob", &wae2e.Message{Conversation: proto.String("hi")})

	change := func(id string, pm *wae2e.ProtocolMessage) {
		pm.Key = &wae2e.MessageKey{ID: proto.String("E1")}
		cl.storeLiveMessage(h.ctx, chat, device, id, false, at.Add(time.Minute), "Bob", &wae2e.Message{ProtocolMessage: pm})
		if _, err := cl.cfg.Store.GetMessage(h.ctx, h.inst, chat.String(), id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("protocol message %s stored as a message: %v", id, err)
		}
	}
	change("P1", &wae2e.ProtocolMessage{Type: wae2e.ProtocolMessage_MESSAGE_EDIT.Enum(), EditedMessage: &wae2e.Message{Conversation: proto.String("hello")}})
	m, err := cl.cfg.Store.GetMessage(h.ctx, h.inst, chat.String(), "E1")
	must(t, err)
	var got wae2e.Message
	must(t, proto.Unmarshal(m.Content, &got))
	if got.GetConversation() != "hello" || m.EditedAt == nil {
		t.Fatalf("after edit: %q, edited_at %v", got.GetConversation(), m.EditedAt)
	}
	change("P2", &wae2e.ProtocolMessage{Type: wae2e.ProtocolMessage_REVOKE.Enum()})
	if m, err = cl.cfg.Store.GetMessage(h.ctx, h.inst, chat.String(), "E1"); err != nil || m.Type != store.RevokedType {
		t.Fatalf("after revoke: %+v, %v", m, err)
	}
}

// TestHistoryChunkDropped: a chunk that keeps failing is dropped after
// maxHistoryAttempts instead of staying in the queue.
func TestHistoryChunkDropped(t *testing.T) {
	h, _, _ := loggedIn(t, nil)
	s, err := h.client.activeSession()
	must(t, err)
	n, err := proto.Marshal(&wae2e.HistorySyncNotification{InitialHistBootstrapInlinePayload: []byte("not zlib")})
	must(t, err)
	st := h.client.cfg.Store
	must(t, st.EnqueueHistory(h.ctx, h.inst, n))
	for range maxHistoryAttempts {
		if _, err := s.processNextHistory(); err == nil {
			t.Fatal("a broken chunk was processed")
		}
	}
	if left, err := st.HistoryQueueLength(h.ctx, h.inst); err != nil || left != 0 {
		t.Fatalf("%d chunks left after %d attempts (%v)", left, maxHistoryAttempts, err)
	}
}

// TestStanzaAttrs: the attributes that tell the server and the recipient
// what a message is. An edit sent without "edit" is dropped silently.
func TestStanzaAttrs(t *testing.T) {
	edit := &wae2e.Message{EditedMessage: &wae2e.FutureProofMessage{Message: &wae2e.Message{ProtocolMessage: &wae2e.ProtocolMessage{
		Key: &wae2e.MessageKey{ID: proto.String("E1")}, Type: wae2e.ProtocolMessage_MESSAGE_EDIT.Enum(),
		EditedMessage: &wae2e.Message{Conversation: proto.String("x")}}}}}
	reaction := func(emoji string) *wae2e.Message {
		return &wae2e.Message{ReactionMessage: &wae2e.ReactionMessage{Key: &wae2e.MessageKey{ID: proto.String("E1")}, Text: proto.String(emoji)}}
	}
	for name, c := range map[string]struct {
		msg                  *wae2e.Message
		typ, mediatype, edit string
	}{
		"text":             {&wae2e.Message{Conversation: proto.String("x")}, "text", "", ""},
		"location":         {&wae2e.Message{LocationMessage: &wae2e.LocationMessage{}}, "media", "location", ""},
		"contact":          {&wae2e.Message{ContactMessage: &wae2e.ContactMessage{}}, "media", "vcard", ""},
		"image":            {&wae2e.Message{ImageMessage: &wae2e.ImageMessage{}}, "media", "image", ""},
		"edit":             {edit, "text", "", "1"},
		"reaction":         {reaction("+"), "reaction", "", ""},
		"reaction removal": {reaction(""), "reaction", "", "7"},
	} {
		attrs := withEdit(withMediaType(wabin.Attrs{"type": stanzaType(c.msg)}, c.msg), c.msg)
		mediatype, _ := attrs["mediatype"].(string)
		editAttr, _ := attrs["edit"].(string)
		if attrs["type"] != c.typ || mediatype != c.mediatype || editAttr != c.edit {
			t.Errorf("%s: %v", name, attrs)
		}
	}
	// A location and a contact are stored as text: they carry no file.
	if got := messageType(&wae2e.Message{LocationMessage: &wae2e.LocationMessage{}}); got != "text" {
		t.Errorf("stored type of a location: %s", got)
	}
}
