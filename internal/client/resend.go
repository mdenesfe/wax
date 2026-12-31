package client

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/store"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
	"github.com/mdenesfe/wax/proto/wahistorysync"
)

// Messages unavailable on this device. The server sometimes delivers a
// message without content for us (<unavailable> instead of <enc>); only our
// phone has it. We ask the phone to resend it, like WhatsApp Web does.
// See docs/protocol/05-messages.md.

// resendTTL is how long a request or a resent message is remembered. The
// phone answers when it is online, which can take hours.
const resendTTL = 24 * time.Hour

func resendKey(chat wabin.JID, id string) string { return chat.String() + "|" + id }

// handleUnavailable asks our phone for a message that came without content.
// The stanza is acknowledged once the request is sent; otherwise the server
// redelivers it. The request waits for the server's reply, so it does not
// run on the handler.
func (s *session) handleUnavailable(n *wabin.Node, info *MessageInfo, unavailable *wabin.Node) {
	typ, _ := unavailable.AttrString("type")
	if typ == "view_once" || info.Chat.Server == wabin.ServerBroadcast {
		s.log.Info("message unavailable on this device", "id", info.ID, "type", typ)
		s.ack(n)
		return
	}
	s.log.Info("message unavailable on this device; asking the phone", "id", info.ID, "type", typ)
	s.c.unavailable.put(resendKey(info.Chat, info.ID), info)
	s.goSafe("message-resend-request", func() {
		if err := s.c.sendPeerMessage(s.ctx, s, resendRequest(info)); err != nil {
			s.log.Warn("message resend request failed; leaving it for redelivery", "id", info.ID, "error", err)
			return
		}
		s.ack(n)
	})
}

func resendRequest(info *MessageInfo) *wae2e.Message {
	key := &wae2e.MessageKey{
		RemoteJID: proto.String(info.Chat.String()),
		FromMe:    proto.Bool(info.IsFromMe),
		ID:        proto.String(info.ID),
	}
	if info.IsGroup {
		key.Participant = proto.String(info.Sender.ToNonAD().String())
	}
	return &wae2e.Message{ProtocolMessage: &wae2e.ProtocolMessage{
		Type: wae2e.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
		PeerDataOperationRequestMessage: &wae2e.PeerDataOperationRequestMessage{
			PeerDataOperationRequestType: wae2e.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND.Enum(),
			PlaceholderMessageResendRequest: []*wae2e.PeerDataOperationRequestMessage_PlaceholderMessageResendRequest{
				{MessageKey: key},
			},
		},
	}}
}

// handleResentMessages dispatches the messages our phone resent. An error
// means they could not be handled now and the stanza must be redelivered.
func (s *session) handleResentMessages(resp *wae2e.PeerDataOperationRequestResponseMessage) error {
	for _, r := range resp.GetPeerDataOperationResult() {
		raw := r.GetPlaceholderMessageResendResponse().GetWebMessageInfoBytes()
		if len(raw) == 0 {
			s.log.Warn("the phone could not resend a message")
			continue
		}
		var wmi wahistorysync.WebMessageInfo
		if err := proto.Unmarshal(raw, &wmi); err != nil {
			s.log.Warn("invalid resent message", "error", err)
			continue
		}
		if err := s.handleResentMessage(&wmi); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) handleResentMessage(wmi *wahistorysync.WebMessageInfo) error {
	id := wmi.GetKey().GetID()
	chat, err := wabin.ParseJID(wmi.GetKey().GetRemoteJID())
	if err != nil || chat.IsEmpty() || id == "" {
		s.log.Warn("resent message without a usable key", "id", id)
		return nil
	}
	if wmi.GetMessage() == nil || !hasContent(wmi.GetMessage()) {
		s.log.Warn("the phone resent a message without content", "id", id)
		return nil
	}
	info, ok := s.c.unavailable.get(resendKey(chat, id))
	if !ok { // asked for before a restart, or named by the chat's other address
		if info, err = s.resentInfo(chat, wmi); err != nil {
			s.log.Warn("resent message without a usable sender", "id", id, "error", err)
			return nil
		}
	}
	key := resendKey(info.Chat, id)
	if _, dup := s.c.resent.get(key); dup {
		return nil
	}
	// A copy from history sync was never dispatched, so only a live one counts.
	stored, err := s.c.cfg.Store.GetMessage(s.ctx, s.c.cfg.InstanceID, info.Chat.String(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("look up message: %w", err)
	}
	if stored != nil && stored.Source == "live" {
		s.log.Debug("resent message had already arrived", "id", id)
		return nil
	}
	if err := s.dispatchMessage(info, wmi.GetMessage(), 0); err != nil {
		return err
	}
	s.c.resent.put(key, struct{}{})
	s.c.unavailable.invalidate(key)
	s.log.Info("message resent by the phone", "id", id)
	return nil
}

// resentInfo rebuilds the stanza's metadata from the phone's copy.
func (s *session) resentInfo(chat wabin.JID, wmi *wahistorysync.WebMessageInfo) (*MessageInfo, error) {
	info := &MessageInfo{
		ID: wmi.GetKey().GetID(), Chat: chat, Sender: chat,
		IsFromMe: wmi.GetKey().GetFromMe(), IsGroup: chat.Server == wabin.ServerGroup,
		Timestamp: time.Unix(int64(wmi.GetMessageTimestamp()), 0), PushName: wmi.GetPushName(),
	}
	switch {
	case info.IsFromMe:
		info.Sender = s.dev.JID.ToNonAD()
	case info.IsGroup:
		var err error
		info.Sender, err = wabin.ParseJID(firstNonEmpty(wmi.GetKey().GetParticipant(), wmi.GetParticipant()))
		if err != nil {
			return nil, err
		}
		if info.Sender.IsEmpty() {
			return nil, errors.New("group message without participant")
		}
	}
	if info.Sender.Server == wabin.ServerLID {
		pn, err := s.c.cfg.Store.PNForLID(s.ctx, s.c.cfg.InstanceID, info.Sender.User)
		if err == nil && pn != "" {
			info.SenderAlt = wabin.JID{User: pn, Server: wabin.ServerUser}
		}
	}
	return info, nil
}
