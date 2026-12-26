package client

import (
	"testing"

	"github.com/mdenesfe/wax/internal/store"
	"github.com/mdenesfe/wax/internal/wabin"
)

// A message our own phone sent to a LID chat names the recipient's phone
// number; it becomes the chat's other address and is learned as a mapping,
// so the chat is not a nameless LID until the person writes back.
func TestFromMeMessageLearnsRecipientPhone(t *testing.T) {
	h := newHarness(t, nil)
	_, c := h.pair()
	h.serveLoginUpload(c, 0)
	ownPN := wabin.JID{User: "905550000001", Device: 0, Server: wabin.ServerUser}
	ownLID := wabin.JID{User: "100000000000001", Device: 0, Server: wabin.ServerLID}
	peerLID := wabin.JID{User: "200000000000002", Server: wabin.ServerLID}
	peerPN := wabin.JID{User: "905550000002", Server: wabin.ServerUser}
	s := &session{c: h.client, ctx: h.ctx, dev: &store.Device{JID: ownPN, LID: ownLID}}

	n := &wabin.Node{Tag: "message", Attrs: wabin.Attrs{
		"from": wabin.JID{User: ownLID.User, Device: 3, Server: wabin.ServerLID}, "id": "ME-1", "t": "1700000000", "type": "media",
		"recipient": peerLID, "peer_recipient_pn": peerPN,
	}}
	info, err := s.parseMessageInfo(n)
	must(t, err)
	if !info.IsFromMe || info.Chat != peerLID || info.ChatAlt != peerPN {
		t.Fatalf("unexpected info %+v", info)
	}
	s.sessionAddress(info)
	if lid, _ := h.store.LIDForPN(h.ctx, h.inst, peerPN.User); lid != peerLID.User {
		t.Fatalf("recipient mapping not learned: %q", lid)
	}

	// Without the attribute nothing is guessed.
	delete(n.Attrs, "peer_recipient_pn")
	info, err = s.parseMessageInfo(n)
	must(t, err)
	if !info.ChatAlt.IsEmpty() {
		t.Fatalf("chat alt invented: %v", info.ChatAlt)
	}
}
