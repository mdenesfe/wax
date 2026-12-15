package manager

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/client"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
)

func TestSign(t *testing.T) {
	secret, body := []byte("s3cret"), []byte(`{"event":"x"}`)
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	if got, want := Sign(secret, body), "sha256="+hex.EncodeToString(m.Sum(nil)); got != want {
		t.Fatalf("Sign = %s, want %s", got, want)
	}
}

func TestPermanent(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("x: %w", errInvalidItem),
		fmt.Errorf("x: %w", client.ErrNotOnWhatsApp),
		fmt.Errorf("x: %w", client.ErrServerRejected),
		wabin.ErrInvalidJID,
	} {
		if !permanent(err) {
			t.Errorf("%v should be permanent", err)
		}
	}
	if permanent(errors.New("connection reset")) || permanent(context.DeadlineExceeded) {
		t.Error("transient error classified as permanent")
	}
}

func TestDescribeMessage(t *testing.T) {
	chat := wabin.JID{User: "905550000000", Server: wabin.ServerUser}
	tests := []struct {
		name      string
		msg       *wae2e.Message
		text, typ string
		media     string
		quoted    string
	}{
		{"text", &wae2e.Message{Conversation: proto.String("hi")}, "hi", "text", "", ""},
		{"reply", &wae2e.Message{ExtendedTextMessage: &wae2e.ExtendedTextMessage{Text: proto.String("re"),
			ContextInfo: &wae2e.ContextInfo{StanzaID: proto.String("Q1")}}}, "re", "text", "", "Q1"},
		{"image", &wae2e.Message{ImageMessage: &wae2e.ImageMessage{Caption: proto.String("cap"), Mimetype: proto.String("image/jpeg"),
			ContextInfo: &wae2e.ContextInfo{StanzaID: proto.String("Q2")}}}, "cap", "image", "image", "Q2"},
		{"voice", &wae2e.Message{AudioMessage: &wae2e.AudioMessage{PTT: proto.Bool(true)}}, "", "voice", "voice", ""},
		{"document", &wae2e.Message{DocumentMessage: &wae2e.DocumentMessage{FileName: proto.String("a.pdf")}}, "", "document", "document", ""},
		{"reaction", &wae2e.Message{ReactionMessage: &wae2e.ReactionMessage{Text: proto.String("👍")}}, "", "reaction", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := DescribeMessage("inst", chat, "ID1", tt.msg)
			media := d.Media
			if d.Text != tt.text || d.Type != tt.typ || d.QuotedID != tt.quoted {
				t.Fatalf("got (%q, %q, quoted %q)", d.Text, d.Type, d.QuotedID)
			}
			switch {
			case tt.media == "" && media != nil:
				t.Fatalf("unexpected media %+v", media)
			case tt.media != "" && (media == nil || media.Kind != tt.media):
				t.Fatalf("media = %+v, want kind %s", media, tt.media)
			case media != nil && media.Download != "/v1/instances/inst/chats/905550000000@s.whatsapp.net/messages/ID1/media":
				t.Fatalf("download path %s", media.Download)
			}
			if tt.name == "document" && media.FileName != "a.pdf" {
				t.Fatalf("file name %q", media.FileName)
			}
		})
	}
}

func TestDescribeMessageCards(t *testing.T) {
	chat := wabin.JID{User: "905550000000", Server: wabin.ServerUser}
	describe := func(m *wae2e.Message) MessageJSON { return DescribeMessage("inst", chat, "ID1", m) }

	link := describe(&wae2e.Message{ExtendedTextMessage: &wae2e.ExtendedTextMessage{Text: proto.String("see https://example.org/a"),
		MatchedText: proto.String("https://example.org/a"), Title: proto.String("A page"), Description: proto.String("About"), JPEGThumbnail: []byte{0xff, 0xd8}}})
	if link.Type != "text" || link.Preview == nil || link.Preview.URL != "https://example.org/a" || link.Preview.Title != "A page" ||
		link.Preview.Description != "About" || len(link.Preview.Thumbnail) != 2 {
		t.Fatalf("link card = %+v (type %s)", link.Preview, link.Type)
	}
	if b, _ := json.Marshal(link.Preview); !strings.Contains(string(b), `"thumbnail_base64":"/9g="`) {
		t.Fatalf("thumbnail is not base64 in JSON: %s", b)
	}
	// A reply is an extended text message too, without a card.
	if d := describe(&wae2e.Message{ExtendedTextMessage: &wae2e.ExtendedTextMessage{Text: proto.String("re")}}); d.Preview != nil {
		t.Fatalf("plain text got a card: %+v", d.Preview)
	}

	// A message written from a "click to WhatsApp" ad carries the ad's card.
	fromAd := describe(&wae2e.Message{ExtendedTextMessage: &wae2e.ExtendedTextMessage{Text: proto.String("Can I get more info?"),
		ContextInfo: &wae2e.ContextInfo{ExternalAdReply: &wae2e.ContextInfo_ExternalAdReplyInfo{Title: proto.String("Water well"),
			Body: proto.String("One share"), SourceType: proto.String("ad"), SourceID: proto.String("120"),
			SourceURL: proto.String("https://fb.me/abc"), Thumbnail: []byte{0xff, 0xd8}}}}})
	if a := fromAd.Ad; fromAd.Type != "text" || a == nil || a.Title != "Water well" || a.Body != "One share" || a.SourceType != "ad" ||
		a.SourceID != "120" || a.SourceURL != "https://fb.me/abc" || len(a.Thumbnail) != 2 {
		t.Fatalf("ad card = %+v (type %s)", fromAd.Ad, fromAd.Type)
	}
	if link.Ad != nil {
		t.Fatalf("link message got an ad card: %+v", link.Ad)
	}

	vcard := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:;Ay\\, Zeynep;;;\r\nFN:Ay\\, Zeynep\r\nitem1.TEL;waid=905551112233:+90 555 111 22 33\r\nTEL;type=WORK:0212 000 00 00\r\nEND:VCARD"
	contact := describe(&wae2e.Message{ContactMessage: &wae2e.ContactMessage{DisplayName: proto.String("Zeynep"), Vcard: proto.String(vcard),
		ContextInfo: &wae2e.ContextInfo{StanzaID: proto.String("Q1")}}})
	if contact.Type != "contact" || contact.QuotedID != "Q1" || len(contact.Contacts) != 1 || contact.Contacts[0].Name != "Zeynep" ||
		!slices.Equal(contact.Contacts[0].Phones, []string{"+90 555 111 22 33", "0212 000 00 00"}) {
		t.Fatalf("contact = %+v (type %s)", contact.Contacts, contact.Type)
	}
	// Without a name on the bubble, the vCard's name is used.
	many := describe(&wae2e.Message{ContactsArrayMessage: &wae2e.ContactsArrayMessage{Contacts: []*wae2e.ContactMessage{
		{Vcard: proto.String(vcard)}, {DisplayName: proto.String("Ali")}}}})
	if many.Type != "contact" || len(many.Contacts) != 2 || many.Contacts[0].Name != "Ay, Zeynep" || many.Contacts[1].Name != "Ali" || many.Contacts[1].Phones != nil {
		t.Fatalf("contacts = %+v", many.Contacts)
	}

	pin := describe(&wae2e.Message{LocationMessage: &wae2e.LocationMessage{DegreesLatitude: proto.Float64(41.01), DegreesLongitude: proto.Float64(28.97),
		Name: proto.String("Office"), Address: proto.String("Fatih")}})
	if pin.Type != "location" || pin.Location == nil || pin.Location.Latitude != 41.01 || pin.Location.Longitude != 28.97 ||
		pin.Location.Name != "Office" || pin.Location.Address != "Fatih" || pin.Location.Live {
		t.Fatalf("location = %+v (type %s)", pin.Location, pin.Type)
	}
	live := describe(&wae2e.Message{LiveLocationMessage: &wae2e.LiveLocationMessage{DegreesLatitude: proto.Float64(1), DegreesLongitude: proto.Float64(2), Caption: proto.String("here")}})
	if live.Type != "location" || live.Location == nil || !live.Location.Live || live.Text != "here" {
		t.Fatalf("live location = %+v (text %q)", live.Location, live.Text)
	}

	poll := &wae2e.PollCreationMessage{Name: proto.String("When?"), SelectableOptionsCount: proto.Uint32(1),
		Options: []*wae2e.PollCreationMessage_Option{{OptionName: proto.String("Sat")}, {OptionName: proto.String("Sun")}}}
	for name, m := range map[string]*wae2e.Message{"v1": {PollCreationMessage: poll}, "v3": {PollCreationMessageV3: poll}, "v6": {PollCreationMessageV6: poll}} {
		d := describe(m)
		if d.Type != "poll" || d.Poll == nil || d.Poll.Name != "When?" || d.Poll.Selectable != 1 || !slices.Equal(d.Poll.Options, []string{"Sat", "Sun"}) {
			t.Fatalf("poll %s = %+v (type %s)", name, d.Poll, d.Type)
		}
	}
}

// Content the schema does not declare stays among the unknown fields; a
// kind a person sees is named, one nobody sees (a poll vote) is not.
func TestDescribeMessageUnsupported(t *testing.T) {
	chat := wabin.JID{User: "905550000000", Server: wabin.ServerUser}
	undeclared := func(field protowire.Number) *wae2e.Message {
		b := protowire.AppendTag(nil, field, protowire.BytesType)
		b = protowire.AppendBytes(b, []byte{0x0a, 0x01, 'x'})
		var m wae2e.Message
		if err := proto.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return &m
	}
	if d := DescribeMessage("inst", chat, "ID1", undeclared(28)); d.Type != "unsupported" || d.Unsupported != "groupInviteMessage" {
		t.Fatalf("group invite = (%q, %q)", d.Type, d.Unsupported)
	}
	if d := DescribeMessage("inst", chat, "ID1", undeclared(50)); d.Type != "text" || d.Unsupported != "" {
		t.Fatalf("poll vote = (%q, %q)", d.Type, d.Unsupported)
	}
	// Known content wins: a text message that also carries undeclared content stays text.
	m := undeclared(28)
	m.Conversation = proto.String("hi")
	if d := DescribeMessage("inst", chat, "ID1", m); d.Type != "text" || d.Unsupported != "" {
		t.Fatalf("text with extra content = (%q, %q)", d.Type, d.Unsupported)
	}
}

func TestCheckWebhookAddr(t *testing.T) {
	for _, bad := range []string{"127.0.0.1:80", "[::1]:443", "10.1.2.3:80", "192.168.1.5:80", "169.254.169.254:80",
		"[fe80::1]:80", "0.0.0.0:80", "100.64.0.1:80", "[::ffff:127.0.0.1]:80"} {
		if err := checkWebhookAddr(bad); !errors.Is(err, ErrWebhookAddress) {
			t.Errorf("%s: got %v", bad, err)
		}
	}
	for _, good := range []string{"93.184.216.34:443", "[2606:2800:220:1::1]:443"} {
		if err := checkWebhookAddr(good); err != nil {
			t.Errorf("%s rejected: %v", good, err)
		}
	}
}

// TestWebhookEventsListed: every event toWebhook can produce is in
// WebhookEvents (which the OpenAPI contract test checks against the spec).
func TestWebhookEventsListed(t *testing.T) {
	events := []client.Event{
		client.Message{Message: &wae2e.Message{}}, client.UndecryptableMessage{Err: errors.New("x")}, client.Receipt{},
		client.QRCode{}, client.QRTimeout{}, client.PairSuccess{}, client.PairError{Err: errors.New("x")}, client.Connected{},
		client.Disconnected{}, client.LoggedOut{}, client.StreamReplaced{}, client.ClientOutdated{}, client.CallEvent{},
		client.Presence{}, client.ChatPresence{}, client.GroupUpdate{}, client.HistorySync{}, client.IdentityChanged{},
		client.AppStateSyncError{Err: errors.New("x")}, client.AppStateUnverified{}, client.ChatUpdate{},
	}
	seen := map[string]bool{"send_status": true} // emitted by the outbox, not toWebhook
	for _, e := range events {
		name, _, ok := toWebhook("inst", e)
		if !ok {
			t.Errorf("%T is not delivered", e)
			continue
		}
		if !slices.Contains(WebhookEvents, name) {
			t.Errorf("event %q (%T) missing from WebhookEvents", name, e)
		}
		seen[name] = true
	}
	for _, name := range WebhookEvents {
		if !seen[name] {
			t.Errorf("WebhookEvents lists %q, which nothing produces", name)
		}
	}
}

// TestFailureCode: final send errors map to stable codes.
func TestFailureCode(t *testing.T) {
	for err, want := range map[error]string{
		fmt.Errorf("x: %w", client.ErrNotOnWhatsApp):                                            FailNotOnWhatsApp,
		fmt.Errorf("x: %w", wabin.ErrInvalidJID):                                                FailInvalidRecipient,
		fmt.Errorf("x: %w", client.ErrUnsupportedChat):                                          FailInvalidRecipient,
		fmt.Errorf("x: %w", client.ErrServerRejected):                                           FailServerRejected,
		fmt.Errorf("x: %w: %w: error 463", client.ErrServerRejected, client.ErrReachOutLimited): FailReachOutLimited,
		fmt.Errorf("x: %w", errInvalidItem):                                                     FailInvalidMessage,
		fmt.Errorf("x: %w", client.ErrNotSticker):                                               FailInvalidMessage,
		errors.New("timeout"):                                                                   FailRetriesExhausted,
	} {
		if got := failureCode(err); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
}

// TestChatUpdateJSON: only the settings a change carries are present.
func TestChatUpdateJSON(t *testing.T) {
	archived := true
	chat := wabin.JID{User: "905550000002", Server: wabin.ServerUser}
	_, data, _ := toWebhook("inst", client.ChatUpdate{Chat: chat, Archived: &archived, Timestamp: time.Unix(1700000000, 0)})
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"chat":"905550000002@s.whatsapp.net","archived":true,"timestamp":"2023-11-14T22:13:20Z","source":"app_state"}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
	read := false
	_, data, _ = toWebhook("inst", client.ChatUpdate{Chat: chat, Read: &read, FromHistory: true})
	if b, _ = json.Marshal(data); string(b) != `{"chat":"905550000002@s.whatsapp.net","read":false,"source":"history"}` {
		t.Fatalf("got %s", b)
	}
}
