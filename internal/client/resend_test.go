package client

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/signal"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
	"github.com/mdenesfe/wax/proto/wahistorysync"
)

func TestUnavailableMessageIsResentByThePhone(t *testing.T) {
	h, c, ours := loggedIn(t, nil)
	ownLID := wabin.JID{User: "1" + testUser, Server: wabin.ServerLID}
	ss := &syncServer{t: t, h: h, c: c, ownLID: ownLID,
		phone: newPeer(t, wabin.JID{User: ownLID.User, Server: wabin.ServerLID}, 1111), toUs: &signal.Record{}}
	must(t, ss.toUs.ProcessBundle(ss.phone.local(), ours))
	bob := newPeer(t, wabin.JID{User: bobLID.User, Server: wabin.ServerLID}, 4321)
	bobToUs := &signal.Record{}
	bobBundle := *ours
	bobBundle.PreKeyID = nil // the phone's session uses up the one-time prekey
	must(t, bobToUs.ProcessBundle(bob.local(), &bobBundle))

	stanza := func(id string, child wabin.Node) wabin.Node {
		return wabin.Node{Tag: "message", Attrs: wabin.Attrs{
			"from": bob.jid, "id": id, "t": "1700000000", "type": "text", "notify": "Bob", "sender_pn": bobPN,
		}, Content: []wabin.Node{child}}
	}
	text := func(s string) *wae2e.Message { return &wae2e.Message{Conversation: proto.String(s)} }
	resend := func(peerID, id string, msg *wae2e.Message) wabin.Node {
		raw, err := proto.Marshal(&wahistorysync.WebMessageInfo{
			Key:     &wae2e.MessageKey{RemoteJID: proto.String(bobLID.String()), FromMe: proto.Bool(false), ID: proto.String(id)},
			Message: msg, MessageTimestamp: proto.Uint64(1700000000),
		})
		must(t, err)
		return ss.fromPhone(peerID, &wae2e.ProtocolMessage{
			Type: wae2e.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE.Enum(),
			PeerDataOperationRequestResponseMessage: &wae2e.PeerDataOperationRequestResponseMessage{
				PeerDataOperationRequestType: wae2e.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND.Enum(),
				PeerDataOperationResult: []*wae2e.PeerDataOperationRequestResponseMessage_PeerDataOperationResult{{
					PlaceholderMessageResendResponse: &wae2e.PeerDataOperationRequestResponseMessage_PeerDataOperationResult_PlaceholderMessageResendResponse{WebMessageInfoBytes: raw},
				}},
			},
		})
	}
	var asked []string
	ss.onPeer = func(m *wae2e.Message) error {
		r := m.GetProtocolMessage().GetPeerDataOperationRequestMessage()
		if r.GetPeerDataOperationRequestType() == wae2e.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND {
			for _, p := range r.GetPlaceholderMessageResendRequest() {
				k := p.GetMessageKey()
				if k.GetRemoteJID() != bobLID.String() || k.GetFromMe() || k.GetParticipant() != "" {
					t.Errorf("request key %v", k)
				}
				asked = append(asked, k.GetID())
			}
		}
		return nil
	}
	acked := func(id string) {
		t.Helper()
		_, err := ss.serveUntil(func(n *wabin.Node) bool { return n.Tag == "ack" && n.Attrs["id"] == id })
		must(t, err)
	}
	received := func(id string) {
		t.Helper()
		n, err := ss.serveUntil(func(n *wabin.Node) bool { return n.Tag == "receipt" && n.Attrs["id"] == id })
		must(t, err)
		if n.Attrs["type"] == "retry" {
			t.Fatalf("%s was not decrypted", id)
		}
	}
	// next returns the next message from bob; the phone's protocol
	// messages are events too.
	next := func() Message {
		t.Helper()
		for {
			if m := waitEvent[Message](h); !m.Info.IsFromMe {
				return m
			}
		}
	}
	unavailable := wabin.Node{Tag: "unavailable"}

	// The phone is asked, then the stanza is acknowledged.
	must(t, c.Send(h.ctx, stanza("U1", unavailable)))
	acked("U1")
	if len(asked) != 1 || asked[0] != "U1" {
		t.Fatalf("asked the phone for %v", asked)
	}
	// Its answer is delivered with the stanza's metadata.
	must(t, c.Send(h.ctx, resend("P1", "U1", text("reklamdan geldim"))))
	received("P1")
	// Its answer opened the session our next request is encrypted in.
	ss.phone.sessions[signalAddress(wabin.JID{User: ownLID.User, Device: 12, Server: wabin.ServerLID})] = ss.toUs
	m := next()
	if m.Info.ID != "U1" || m.Message.GetConversation() != "reklamdan geldim" || m.Info.PushName != "Bob" ||
		m.Info.SenderAlt.User != bobPN.User || m.Info.Chat != bobLID || !m.Info.Timestamp.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("resent message %+v %v", m.Info, m.Message)
	}

	// The encrypted copy or a second answer arriving later is dropped.
	must(t, c.Send(h.ctx, stanza("U1", encNode(t, bobToUs, text("reklamdan geldim")))))
	received("U1")
	must(t, c.Send(h.ctx, resend("P2", "U1", text("reklamdan geldim"))))
	received("P2")

	// The encrypted copy arrives first: the phone's answer is dropped.
	must(t, c.Send(h.ctx, stanza("U2", unavailable)))
	acked("U2")
	must(t, c.Send(h.ctx, stanza("U2", encNode(t, bobToUs, text("ikinci")))))
	received("U2")
	if m := next(); m.Info.ID != "U2" {
		t.Fatalf("got %s, want U2 (duplicate delivered?)", m.Info.ID)
	}
	must(t, c.Send(h.ctx, resend("P3", "U2", text("ikinci"))))
	received("P3")

	// An answer after a restart: nothing remembered, metadata rebuilt.
	must(t, c.Send(h.ctx, resend("P4", "U3", text("gec cevap"))))
	received("P4")
	if m := next(); m.Info.ID != "U3" || m.Info.Sender != bobLID || m.Info.SenderAlt.User != bobPN.User {
		t.Fatalf("got %+v, want U3 (duplicate delivered?)", m.Info)
	}

	// View once is not asked for.
	must(t, c.Send(h.ctx, stanza("U4", wabin.Node{Tag: "unavailable", Attrs: wabin.Attrs{"type": "view_once"}})))
	acked("U4")
	if len(asked) != 2 {
		t.Fatalf("asked the phone for %v", asked)
	}
}
