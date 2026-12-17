package client

import (
	"bytes"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/appstate"
	"github.com/mdenesfe/wax/internal/store"
	"github.com/mdenesfe/wax/internal/testutil/fakewa"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/waserversync"
	"github.com/mdenesfe/wax/proto/wasyncaction"
)

// sentPatch is one patch the client sent, with the attributes of its
// <collection>.
type sentPatch struct {
	name, version, returnSnapshot string
	patch                         *waserversync.SyncdPatch
}

// stateServer plays the server for one app state collection: it accepts
// patches (unless told to refuse one) and hands the accepted ones back to
// later fetches, as WhatsApp does. It also answers usync and blocklist.
type stateServer struct {
	t *testing.T
	h *harness
	c *fakewa.Conn

	mu       sync.Mutex
	version  uint64
	accepted []*waserversync.SyncdPatch
	// refuse, if set, answers the next patch with this error code after
	// running before (which may add a patch of another device).
	refuse string
	before func()
	// noList makes the blocklist answer lack its <list>.
	noList bool

	patches chan sentPatch
	blocks  chan wabin.Attrs
}

func newStateServer(t *testing.T, h *harness, c *fakewa.Conn, version uint64) *stateServer {
	ss := &stateServer{t: t, h: h, c: c, version: version, patches: make(chan sentPatch, 8), blocks: make(chan wabin.Attrs, 8)}
	go ss.serve()
	return ss
}

func (ss *stateServer) serve() {
	for {
		n, err := ss.c.ReadUntil(ss.h.ctx, func(n *wabin.Node) bool { return n.Tag == "iq" })
		if err != nil {
			return
		}
		id, _ := n.AttrString("id")
		reply := fakewa.Result(id)
		switch n.Attrs["xmlns"] {
		case "w:sync:app:state":
			sn, _ := n.Child("sync")
			coll, _ := sn.Child("collection")
			reply = fakewa.Result(id, wabin.Node{Tag: "sync", Content: []wabin.Node{ss.collection(coll)}})
		case "usync":
			us, _ := n.Child("usync")
			list, _ := us.Child("list")
			user, _ := list.ChildrenByTag("user")[0].AttrJID("jid")
			reply = fakewa.Result(id, wabin.Node{Tag: "usync", Content: []wabin.Node{{Tag: "list", Content: []wabin.Node{
				{Tag: "user", Attrs: wabin.Attrs{"jid": user}, Content: []wabin.Node{{Tag: "lid", Attrs: wabin.Attrs{"val": bobLID}}}},
			}}}})
		case "blocklist":
			item, _ := n.Child("item")
			ss.blocks <- item.Attrs
			ss.mu.Lock()
			noList := ss.noList
			ss.mu.Unlock()
			if !noList {
				reply = fakewa.Result(id, wabin.Node{Tag: "list", Attrs: wabin.Attrs{"dhash": "1"}})
			}
		}
		if err := ss.c.Send(ss.h.ctx, reply); err != nil {
			return
		}
	}
}

// collection answers one <collection> of an app state IQ.
func (ss *stateServer) collection(coll *wabin.Node) wabin.Node {
	name, _ := coll.AttrString("name")
	from, _ := coll.AttrString("version")
	ss.mu.Lock()
	defer ss.mu.Unlock()
	out := wabin.Node{Tag: "collection", Attrs: wabin.Attrs{"name": name}}
	if name != appstate.RegularLow {
		return out
	}
	if pn, ok := coll.Child("patch"); ok {
		raw, _ := pn.Bytes()
		p := &waserversync.SyncdPatch{}
		if err := proto.Unmarshal(raw, p); err != nil {
			ss.t.Errorf("patch does not decode: %v", err)
		}
		rs, _ := coll.AttrString("return_snapshot")
		ss.patches <- sentPatch{name: name, version: from, returnSnapshot: rs, patch: proto.Clone(p).(*waserversync.SyncdPatch)}
		if ss.refuse != "" {
			code := ss.refuse
			ss.refuse = ""
			if ss.before != nil {
				ss.before()
			}
			out.Attrs["type"] = "error"
			out.Content = []wabin.Node{{Tag: "error", Attrs: wabin.Attrs{"code": code, "text": "conflict"}}}
			return out
		}
		ss.version++
		p.Version = &waserversync.SyncdVersion{Version: proto.Uint64(ss.version)}
		ss.accepted = append(ss.accepted, p)
		out.Attrs["version"] = strconv.FormatUint(ss.version, 10)
		return out
	}
	out.Attrs["version"] = strconv.FormatUint(ss.version, 10)
	known, _ := strconv.ParseUint(from, 10, 64)
	var ps []wabin.Node
	for _, p := range ss.accepted {
		if p.GetVersion().GetVersion() > known {
			raw, _ := proto.Marshal(p)
			ps = append(ps, wabin.Node{Tag: "patch", Content: raw})
		}
	}
	if len(ps) > 0 && coll.Attrs["return_snapshot"] != "true" {
		out.Content = []wabin.Node{{Tag: "patches", Content: ps}}
	}
	return out
}

func (ss *stateServer) nextPatch() sentPatch {
	ss.t.Helper()
	select {
	case p := <-ss.patches:
		return p
	case <-time.After(10 * time.Second):
		ss.t.Fatal("no patch was sent")
		return sentPatch{}
	}
}

// TestSetArchived: archiving sends one patch on top of our state of
// regular_low; the server hands it back, and applying it moves the stored
// version, the chat and the events. A change by another device first (409)
// is caught up with and the patch signed again.
func TestSetArchived(t *testing.T) {
	h, c, _ := loggedIn(t, nil)
	keyID, keyData := []byte{0, 0, 0, 9}, bytes.Repeat([]byte{7}, 32)
	must(t, h.store.PutAppStateKey(h.ctx, h.inst, []byte{0, 0, 0, 1}, bytes.Repeat([]byte{1}, 32), nil, 1))
	must(t, h.store.PutAppStateKey(h.ctx, h.inst, keyID, keyData, nil, 2))
	must(t, h.store.PutAppStateVersion(h.ctx, h.inst, appstate.RegularLow, appstate.HashState{Version: 7}))
	chat := bobPN.String()
	sentAt := time.Unix(1700000000, 0)
	must(t, h.store.PutMessage(h.ctx, h.inst, &store.StoredMessage{Chat: chat, ID: "M1", Sender: chat, SentAt: sentAt, Type: "text", Source: "live"}))
	ss := newStateServer(t, h, c, 7)
	phone := &memMACs{keys: map[string][]byte{string(keyID): keyData}, macs: map[string][]byte{}}
	state := appstate.HashState{Version: 7}
	// verify applies a sent patch as another device would.
	verify := func(sp sentPatch) *appstate.Result {
		t.Helper()
		if sp.name != appstate.RegularLow || sp.version != strconv.FormatUint(state.Version, 10) || sp.returnSnapshot != "false" {
			t.Fatalf("collection attributes %+v, our version %d", sp, state.Version)
		}
		if sp.patch.Version != nil || !bytes.Equal(sp.patch.GetKeyID().GetID(), keyID) {
			t.Fatalf("patch version %v key %x", sp.patch.Version, sp.patch.GetKeyID().GetID())
		}
		sp.patch.Version = &waserversync.SyncdVersion{Version: proto.Uint64(state.Version + 1)}
		res, err := appstate.ApplyPatch(appstate.RegularLow, state, sp.patch, phone)
		must(t, err)
		if res.State.Unverified {
			t.Fatal("patch does not verify on another device")
		}
		for _, m := range res.MACs {
			phone.macs[string(m.IndexMAC)] = m.ValueMAC
		}
		state = res.State
		return res
	}

	before := time.Now().UnixMilli()
	must(t, h.client.SetArchived(h.ctx, bobPN, true))
	res := verify(ss.nextPatch())
	if len(res.Mutations) != 2 {
		t.Fatalf("%d mutations", len(res.Mutations))
	}
	arc, pin := res.Mutations[0], res.Mutations[1]
	rng := arc.Action.GetArchiveChatAction().GetMessageRange()
	if arc.Index[0] != "archive" || arc.Index[1] != chat || arc.Version != 3 || !arc.Action.GetArchiveChatAction().GetArchived() ||
		arc.Action.GetTimestamp() < before || rng.GetLastMessageTimestamp() != sentAt.Unix() || len(rng.GetMessages()) != 1 {
		t.Fatalf("archive mutation %v %+v", arc.Index, arc.Action)
	}
	if k := rng.GetMessages()[0].GetKey(); k.GetID() != "M1" || k.GetRemoteJID() != chat || k.GetFromMe() || k.Participant != nil {
		t.Fatalf("message key %+v", k)
	}
	if pin.Index[0] != "pin_v1" || pin.Index[1] != chat || pin.Version != 5 || pin.Action.GetPinAction() == nil || pin.Action.GetPinAction().GetPinned() {
		t.Fatalf("pin mutation %v %+v", pin.Index, pin.Action)
	}
	if u := waitEvent[ChatUpdate](h); u.Chat != bobPN || u.Archived == nil || !*u.Archived || u.FromFullSync {
		t.Fatalf("chat update %+v", u)
	}
	st, err := h.store.AppStateVersion(h.ctx, h.inst, appstate.RegularLow)
	must(t, err)
	if st.Version != 8 || st.Hash != state.Hash || st.Unverified {
		t.Fatalf("stored state %+v", st)
	}
	if ch, err := h.store.GetChat(h.ctx, h.inst, chat); err != nil || !ch.Archived || ch.Pinned {
		t.Fatalf("chat %+v %v", ch, err)
	}

	// Another device changes the collection first: 409, catch up, sign again.
	other := wabin.JID{User: "905552222222", Server: wabin.ServerUser}.String()
	ss.mu.Lock()
	ss.refuse = "409"
	ss.before = func() {
		m, err := appstate.EncodeMutation(waserversync.SyncdMutation_SET, []string{"pin_v1", other},
			&wasyncaction.SyncActionValue{PinAction: &wasyncaction.PinAction{Pinned: proto.Bool(true)}}, 5, keyID, keyData)
		must(t, err)
		p, next, err := appstate.SealPatch(appstate.RegularLow, state, []*waserversync.SyncdMutation{m}, phone, keyID, keyData)
		must(t, err)
		state = next
		ss.version++
		ss.accepted = append(ss.accepted, p)
	}
	ss.mu.Unlock()
	must(t, h.client.SetArchived(h.ctx, bobPN, false))
	if sp := ss.nextPatch(); sp.version != "8" {
		t.Fatalf("first attempt built on version %s", sp.version)
	}
	res = verify(ss.nextPatch())
	if len(res.Mutations) != 1 || res.Mutations[0].Index[0] != "archive" || res.Mutations[0].Action.GetArchiveChatAction().GetArchived() {
		t.Fatalf("unarchive mutations %+v", res.Mutations)
	}
	if st, err := h.store.AppStateVersion(h.ctx, h.inst, appstate.RegularLow); err != nil || st.Version != 10 || st.Hash != state.Hash {
		t.Fatalf("stored state after the conflict %+v %v", st, err)
	}
	if ch, _ := h.store.GetChat(h.ctx, h.inst, chat); ch.Archived {
		t.Fatal("still archived")
	}
	if ch, _ := h.store.GetChat(h.ctx, h.inst, other); !ch.Pinned {
		t.Fatal("the other device's change was not applied")
	}

	// A refusal that is not a conflict is reported.
	ss.mu.Lock()
	ss.refuse, ss.before = "400", nil
	ss.mu.Unlock()
	if err := h.client.SetArchived(h.ctx, bobPN, true); !errors.Is(err, ErrAppStateRejected) {
		t.Fatalf("refused patch: %v", err)
	}
	ss.nextPatch()

	// Nothing is signed with a state that does not verify, or before the
	// collection and a key are there.
	must(t, h.store.PutAppStateVersion(h.ctx, h.inst, appstate.RegularLow, appstate.HashState{Version: 10, Hash: state.Hash, Unverified: true}))
	if err := h.client.SetArchived(h.ctx, bobPN, true); !errors.Is(err, ErrAppStateUnverified) {
		t.Fatalf("unverified state: %v", err)
	}
	must(t, h.store.ResetAppState(h.ctx, h.inst, appstate.RegularLow))
	if err := h.client.SetArchived(h.ctx, bobPN, true); !errors.Is(err, ErrAppStateNotReady) {
		t.Fatalf("never synced: %v", err)
	}
	select {
	case sp := <-ss.patches:
		t.Fatalf("a patch was sent anyway: %+v", sp)
	default:
	}
}

// TestSetBlocked: the blocklist entry is the contact's LID (asked for when
// unknown); the phone number goes along only when blocking.
func TestSetBlocked(t *testing.T) {
	h, c, _ := loggedIn(t, nil)
	ss := newStateServer(t, h, c, 0)
	next := func() wabin.Attrs {
		t.Helper()
		select {
		case a := <-ss.blocks:
			return a
		case <-time.After(10 * time.Second):
			t.Fatal("no blocklist request")
			return nil
		}
	}

	must(t, h.client.SetBlocked(h.ctx, bobPN, true))
	if a := next(); a["action"] != "block" || a["jid"] != bobLID || a["pn_jid"] != bobPN {
		t.Fatalf("block by phone number: %v", a)
	}
	// The mapping is known now: blocking by LID still names the number.
	must(t, h.client.SetBlocked(h.ctx, bobLID, true))
	if a := next(); a["action"] != "block" || a["jid"] != bobLID || a["pn_jid"] != bobPN {
		t.Fatalf("block by LID: %v", a)
	}
	must(t, h.client.SetBlocked(h.ctx, bobPN, false))
	if a := next(); a["action"] != "unblock" || a["jid"] != bobLID || a["pn_jid"] != nil {
		t.Fatalf("unblock: %v", a)
	}
	// A LID whose number we do not know is blocked without one.
	stranger := wabin.JID{User: "777000999", Server: wabin.ServerLID}
	must(t, h.client.SetBlocked(h.ctx, stranger, true))
	if a := next(); a["action"] != "block" || a["jid"] != stranger || a["pn_jid"] != nil {
		t.Fatalf("block an unknown LID: %v", a)
	}
	if err := h.client.SetBlocked(h.ctx, wabin.JID{User: "120363000000000001", Server: wabin.ServerGroup}, true); !errors.Is(err, ErrNotAUser) {
		t.Fatalf("a group: %v", err)
	}
	ss.mu.Lock()
	ss.noList = true
	ss.mu.Unlock()
	if err := h.client.SetBlocked(h.ctx, bobPN, true); err == nil {
		t.Fatal("an answer without the list was accepted")
	}
}
