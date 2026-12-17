package client

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/appstate"
	"github.com/mdenesfe/wax/internal/store"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
	"github.com/mdenesfe/wax/proto/waserversync"
	"github.com/mdenesfe/wax/proto/wasyncaction"
)

// Errors of changes to the account's own chat settings.
var (
	// ErrNotAUser: the blocklist holds users only, not groups or channels.
	ErrNotAUser = errors.New("client: not a user address")
	// ErrAppStateNotReady: the collection was never synced, or the phone
	// has not shared an app state key yet.
	ErrAppStateNotReady = errors.New("client: app state not synced yet")
	// ErrAppStateUnverified: our hash of the collection does not match the
	// server's (see appstate.HashState). A patch signed with it would not
	// verify on the account's other devices, so none is sent.
	ErrAppStateUnverified = errors.New("client: app state collection is unverified")
	// ErrAppStateRejected: the server refused the patch.
	ErrAppStateRejected = errors.New("client: app state change rejected")

	errAppStateConflict = errors.New("client: app state changed on another device")
)

// SetBlocked blocks or unblocks a user:
//
//	<iq to="s.whatsapp.net" type="set" xmlns="blocklist">
//	  <item action="block" jid="<lid>" pn_jid="<phone number jid>"/>
//	</iq>
//
// The entry is addressed by LID; the phone number goes along only when
// blocking, and only if it is known. A phone number without a LID (not on
// WhatsApp) fails with ErrNotOnWhatsApp.
func (c *Client) SetBlocked(ctx context.Context, user wabin.JID, blocked bool) error {
	s, err := c.activeSession()
	if err != nil {
		return err
	}
	user = user.ToNonAD()
	var lid, pn wabin.JID
	switch user.Server {
	case wabin.ServerUser:
		pn = user
		if lid, err = c.resolveLID(ctx, s, user); err != nil {
			return err
		}
	case wabin.ServerLID:
		lid = user
		if blocked {
			pnUser, err := c.cfg.Store.PNForLID(ctx, c.cfg.InstanceID, user.User)
			if err != nil {
				return err
			}
			if pnUser != "" {
				pn = wabin.JID{User: pnUser, Server: wabin.ServerUser}
			}
		}
	default:
		return ErrNotAUser
	}
	attrs := wabin.Attrs{"action": "unblock", "jid": lid}
	if blocked {
		attrs["action"] = "block"
		if !pn.IsEmpty() {
			attrs["pn_jid"] = pn
		}
	}
	resp, err := s.sendIQ(ctx, wabin.Node{
		Tag:     "iq",
		Attrs:   wabin.Attrs{"to": wabin.ServerJID, "type": "set", "xmlns": "blocklist"},
		Content: []wabin.Node{{Tag: "item", Attrs: attrs}},
	}, 0)
	if err != nil {
		return fmt.Errorf("blocklist update: %w", err)
	}
	if _, ok := resp.Child("list"); !ok {
		return errors.New("blocklist update: no <list> in the response")
	}
	return nil
}

// SetArchived archives or unarchives a chat on all devices of the account,
// as an app state patch to the regular_low collection. Archiving also
// unpins the chat, as the phone does.
func (c *Client) SetArchived(ctx context.Context, chat wabin.JID, archived bool) error {
	s, err := c.activeSession()
	if err != nil {
		return err
	}
	jid, last, err := c.archiveTarget(ctx, chat.ToNonAD())
	if err != nil {
		return err
	}
	now := time.Now()
	return c.sendAppState(ctx, s, appstate.RegularLow, now, archiveMutations(jid, archived, last, now))
}

// archiveTarget is the address the chat is stored under (a contact's chat
// may be kept under its LID or its phone number) and its newest real
// message, if any.
func (c *Client) archiveTarget(ctx context.Context, chat wabin.JID) (string, *store.StoredMessage, error) {
	inst := c.cfg.InstanceID
	msgs, err := c.cfg.Store.Messages(ctx, inst, chat.String(), time.Now().Add(24*time.Hour), 20)
	if err != nil {
		return "", nil, err
	}
	for i := range msgs {
		if !strings.HasPrefix(msgs[i].Type, "stub:") {
			return msgs[i].Chat, &msgs[i], nil
		}
	}
	if _, err := c.cfg.Store.GetChat(ctx, inst, chat.String()); errors.Is(err, store.ErrNotFound) {
		if alt := c.altAddress(ctx, chat); !alt.IsEmpty() {
			if _, err := c.cfg.Store.GetChat(ctx, inst, alt.String()); err == nil {
				return alt.String(), nil, nil
			}
		}
	} else if err != nil {
		return "", nil, err
	}
	return chat.String(), nil, nil
}

// appMutation is one app state change before encoding.
type appMutation struct {
	index   []string
	version int32
	value   *wasyncaction.SyncActionValue
}

// archiveMutations builds the "archive" mutation of a chat and, when
// archiving, the "pin_v1" mutation that unpins it. The archive action names
// the range of messages it covers: the chat's newest message, or just the
// current time when we hold none.
func archiveMutations(chat string, archived bool, last *store.StoredMessage, now time.Time) []appMutation {
	rng := &wasyncaction.SyncActionMessageRange{LastMessageTimestamp: proto.Int64(now.Unix())}
	if last != nil {
		key := &wae2e.MessageKey{RemoteJID: proto.String(chat), FromMe: proto.Bool(last.FromMe), ID: proto.String(last.ID)}
		if !last.FromMe && strings.HasSuffix(chat, "@"+wabin.ServerGroup) && last.Sender != "" {
			key.Participant = proto.String(last.Sender)
		}
		rng.LastMessageTimestamp = proto.Int64(last.SentAt.Unix())
		rng.Messages = []*wasyncaction.SyncActionMessage{{Key: key, Timestamp: proto.Int64(last.SentAt.Unix())}}
	}
	muts := []appMutation{{
		index:   []string{"archive", chat},
		version: 3,
		value: &wasyncaction.SyncActionValue{ArchiveChatAction: &wasyncaction.ArchiveChatAction{
			Archived: proto.Bool(archived), MessageRange: rng,
		}},
	}}
	if archived {
		muts = append(muts, appMutation{
			index:   []string{"pin_v1", chat},
			version: 5,
			value:   &wasyncaction.SyncActionValue{PinAction: &wasyncaction.PinAction{Pinned: proto.Bool(false)}},
		})
	}
	return muts
}

// sendAppState sends mutations as one patch on top of our state of the
// collection, then syncs: the server hands our own patch back like any
// other, and applying it advances the stored version and hash, updates
// the derived tables and emits the events. If another device changed the
// collection first (409), we catch up and sign once more.
func (c *Client) sendAppState(ctx context.Context, s *session, collection string, at time.Time, muts []appMutation) error {
	c.appState.mu.Lock()
	defer c.appState.mu.Unlock()
	err := c.sendPatchLocked(ctx, s, collection, at, muts)
	if errors.Is(err, errAppStateConflict) {
		if err = c.syncAppStateLocked(ctx, s, collection, false); err == nil {
			err = c.sendPatchLocked(ctx, s, collection, at, muts)
		}
		if errors.Is(err, errAppStateConflict) {
			err = fmt.Errorf("%w: %s: %w", ErrAppStateRejected, collection, err)
		}
	}
	if err != nil {
		return err
	}
	return c.syncAppStateLocked(ctx, s, collection, false)
}

// sendPatchLocked encodes and sends one patch:
//
//	<iq to="s.whatsapp.net" type="set" xmlns="w:sync:app:state">
//	  <sync>
//	    <collection name="regular_low" version="<our version>" return_snapshot="false">
//	      <patch>SyncdPatch</patch>
//	    </collection>
//	  </sync>
//	</iq>
//
// The collection names the version the patch builds on; the patch itself
// carries none, although its MACs are computed for the next version.
// (Other implementations send it this way; not yet confirmed here against
// a real account.)
func (c *Client) sendPatchLocked(ctx context.Context, s *session, collection string, at time.Time, muts []appMutation) error {
	inst := c.cfg.InstanceID
	state, err := c.cfg.Store.AppStateVersion(ctx, inst, collection)
	if err != nil {
		return err
	}
	if state.Version == 0 {
		return fmt.Errorf("%w: %s", ErrAppStateNotReady, collection)
	}
	if state.Unverified {
		return fmt.Errorf("%w: %s", ErrAppStateUnverified, collection)
	}
	keyID, keyData, err := c.cfg.Store.LatestAppStateKey(ctx, inst)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: no app state key", ErrAppStateNotReady)
	}
	if err != nil {
		return err
	}
	encoded := make([]*waserversync.SyncdMutation, len(muts))
	for i, m := range muts {
		m.value.Timestamp = proto.Int64(at.UnixMilli())
		if encoded[i], err = appstate.EncodeMutation(waserversync.SyncdMutation_SET, m.index, m.value, m.version, keyID, keyData); err != nil {
			return err
		}
	}
	l := &storeLookup{ctx: ctx, tx: c.cfg.Store, instance: inst, collection: collection}
	patch, _, err := appstate.SealPatch(collection, state, encoded, l, keyID, keyData)
	if err != nil {
		return err
	}
	patch.Version = nil
	raw, err := proto.Marshal(patch)
	if err != nil {
		return err
	}
	resp, err := s.sendIQ(ctx, wabin.Node{
		Tag:   "iq",
		Attrs: wabin.Attrs{"to": wabin.ServerJID, "type": "set", "xmlns": "w:sync:app:state"},
		Content: []wabin.Node{{Tag: "sync", Content: []wabin.Node{{
			Tag:     "collection",
			Attrs:   wabin.Attrs{"name": collection, "version": strconv.FormatUint(state.Version, 10), "return_snapshot": "false"},
			Content: []wabin.Node{{Tag: "patch", Content: raw}},
		}}}},
	}, 0)
	if err != nil {
		return fmt.Errorf("send %s patch: %w", collection, err)
	}
	var coll *wabin.Node
	if sn, ok := resp.Child("sync"); ok {
		coll, _ = sn.Child("collection")
	}
	if coll == nil {
		return fmt.Errorf("send %s patch: no <collection> in the response", collection)
	}
	e, failed := coll.Child("error")
	if typ, _ := coll.AttrString("type"); typ != "error" && !failed {
		return nil
	}
	if !failed {
		return fmt.Errorf("%w: %s", ErrAppStateRejected, collection)
	}
	code := fmt.Sprint(e.Attrs["code"])
	if code == "409" {
		return errAppStateConflict
	}
	text, _ := e.AttrString("text")
	return fmt.Errorf("%w: %s: %s %s", ErrAppStateRejected, collection, code, text)
}
