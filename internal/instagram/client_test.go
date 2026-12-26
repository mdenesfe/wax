package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protowire"
)

// fakeInstagram serves the inbox page, GraphQL and the gateway with made-up
// data, in the shapes the client reads.
type fakeInstagram struct {
	*httptest.Server
	t *testing.T

	mu       sync.Mutex
	page     string
	redirect string
	sent     map[string]any
	cursors  []string    // position asked for by each gateway connection
	streams  [][]string  // deltas for each connection, in order
	acks     chan uint16 // acks received
}

const testPage = `<html><script type="application/json" data-sjs>{"require":[["ScheduledServerJS","handle",null,[{"__bbox":{"define":[
["PolarisViewer",[],{"data":{"fbid":"178000","username":"test.account"},"id":"42"},1],
["CurrentUserInitialData",[],{"APP_ID":"936","IG_USER_EIMU":"179000"},2],
["DGWWebConfig",[],{"appId":"936"},3],
["IGDMqttWebDeviceID",[],{"clientId":"device-1"},4],
["LSD",[],{"token":"lsd-1"},5],
["DTSGInitData",[],{"token":"dtsg-1"},6]]}}]]]}</script></html>`

func newFake(t *testing.T) *fakeInstagram {
	f := &fakeInstagram{t: t, page: testPage, acks: make(chan uint16, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /direct/inbox/", func(w http.ResponseWriter, r *http.Request) {
		if f.redirect != "" {
			http.Redirect(w, r, f.redirect, http.StatusFound)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "csrftoken", Value: "renewed"})
		fmt.Fprint(w, f.page)
	})
	mux.HandleFunc("POST /api/graphql", f.graphql)
	mux.HandleFunc("GET /ws/lightspeed", f.gateway)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeInstagram) graphql(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("fb_dtsg") != "dtsg-1" || r.Header.Get("X-CSRFToken") != "renewed" {
		http.Error(w, "bad tokens", http.StatusForbidden)
		return
	}
	switch r.FormValue("doc_id") {
	case docInbox:
		fmt.Fprint(w, `for (;;);{"data":{"get_slide_mailbox_for_iris_subscription":{"iris_inactive_subscription_uq_seq_id":"100","threads_by_folder":{"edges":[{"node":{"as_ig_direct_thread":{"id":"t1","thread_fbid":"other","thread_title":"Ayse","is_group":false,"viewer":{"interop_messaging_user_fbid":"179001"},"slide_messages":{"edges":[{"node":{"id":"m-1","sender_fbid":"179001","timestamp_ms":"1690000000000"}},{"node":{"message_id":"m0","sender_fbid":"7","text_body":"Selam","timestamp_ms":"1700000000000"}}]}}}}]}}}}`)
	case docSendText:
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := json.Unmarshal([]byte(r.FormValue("variables")), &f.sent); err != nil {
			f.t.Error(err)
		}
		fmt.Fprint(w, `{"data":{"xig_direct_text_send_with_slide_messaging_response":{"message_id":"m9"}}}`)
	default:
		fmt.Fprint(w, `{"data":null,"errors":[{"message":"unknown query"}]}`)
	}
}

// syncFrame wraps operation fields the way the server does.
func syncFrame(kind protowire.Number, body []byte) []byte {
	op := protowire.AppendBytes(protowire.AppendTag(nil, kind, protowire.BytesType), body)
	msg := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), op)
	b, _ := json.Marshal(map[string]any{"payload": msg})
	return b
}

func deltaBody(deltas string) []byte {
	b := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1)
	return protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType),
		`[{"data":{"slide_delta_processor":[`+deltas+`]}}]`)
}

func newMessage(seq int, id, text string) string {
	return fmt.Sprintf(`{"__typename":"SlideUQPPNewMessage","uq_seq_id":"%d","thread_fbid":"t1","message":{"message_id":%q,"sender_fbid":"7","text_body":%q,"timestamp_ms":"1700000001000","sender":{"user_dict":{"username":"ayse"}}}}`, seq, id, text)
}

func (f *fakeInstagram) gateway(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("x-dgw-uuid") != "178000" || !strings.Contains(r.Header.Get("Cookie"), "sessionid=s") {
		http.Error(w, "", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	_, msg, err := conn.Read(ctx)
	if err != nil {
		return
	}
	open, rest, err := parseFrame(msg)
	if err != nil || open.typ != frameOpen {
		f.t.Errorf("first frame: %+v, %v", open, err)
	}
	init, _, err := parseFrame(rest)
	if err != nil || !init.wantAck {
		f.t.Errorf("init frame: %+v, %v", init, err)
	}
	var outer struct{ Payload string }
	var query struct {
		Cursor  string `json:"last_applied_cursor"`
		Version int    `json:"version"`
	}
	if json.Unmarshal(init.body, &outer) != nil || json.Unmarshal([]byte(outer.Payload), &query) != nil || query.Version != -3 {
		f.t.Errorf("init payload: %s", init.body)
	}

	f.mu.Lock()
	f.cursors = append(f.cursors, query.Cursor)
	var deltas []string
	if len(f.streams) > 0 {
		deltas, f.streams = f.streams[0], f.streams[1:]
	}
	more := len(f.streams) > 0
	f.mu.Unlock()

	out, _ := frame{typ: frameOpen, body: []byte(`{"code":200}`)}.appendTo(nil)
	out, _ = frame{typ: frameData, wantAck: true, ackID: 0, body: syncFrame(opSubscribed, nil)}.appendTo(out)
	for i, d := range deltas {
		out, _ = frame{typ: frameData, wantAck: true, ackID: uint16(i + 1), body: syncFrame(opDelta, deltaBody(d))}.appendTo(out)
	}
	if conn.Write(ctx, websocket.MessageBinary, out) != nil {
		return
	}
	for i := 0; i <= len(deltas); i++ {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if a, _, err := parseFrame(msg); err == nil && a.typ == frameAck {
			f.acks <- a.ackID
		}
	}
	if more {
		// Ask the client to reconnect.
		conn.Write(ctx, websocket.MessageBinary, []byte{byte(frameDrain), 1, 0, 0, 5})
	}
	conn.Read(ctx)
}

func newTestClient(t *testing.T, f *fakeInstagram, onMessage func(Message) error) *Client {
	c, err := New(Config{
		Cookies:    map[string]string{"sessionid": "s", "csrftoken": "c", "ds_user_id": "42"},
		UserAgent:  "test",
		OnMessage:  onMessage,
		webURL:     f.URL,
		gatewayURL: "ws" + strings.TrimPrefix(f.URL, "http"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInboxAndSend(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, nil)
	ctx := t.Context()
	if err := c.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if c.Username() != "test.account" || c.Cookies()["csrftoken"] != "renewed" {
		t.Errorf("username %q, cookies not renewed", c.Username())
	}
	threads, err := c.Inbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 1 || threads[0].ID != "t1" || len(threads[0].Messages) != 2 ||
		!threads[0].Messages[0].Own || !threads[0].Messages[0].Partial || threads[0].Messages[1].Own || threads[0].Messages[1].Text != "Selam" {
		t.Errorf("threads: %+v", threads)
	}
	id, err := c.SendText(ctx, "t1", "Merhaba", "123")
	if err != nil || id != "m9" {
		t.Fatalf("send: %q, %v", id, err)
	}
	text, _ := f.sent["text"].(map[string]any)
	if f.sent["ig_thread_igid"] != "t1" || f.sent["offline_threading_id"] != "123" || text["sensitive_string_value"] != "Merhaba" {
		t.Errorf("sent %v", f.sent)
	}
}

func TestRunDeliversOnceAcrossReconnect(t *testing.T) {
	old := reconnect
	reconnect.Min, reconnect.Max = time.Millisecond, time.Millisecond
	defer func() { reconnect = old }()

	f := newFake(t)
	f.streams = [][]string{
		{newMessage(101, "m1", "bir"), `{"__typename":"SlideUQPPMarkRead","uq_seq_id":"102"}`},
		{newMessage(101, "m1", "bir"), newMessage(103, "m2", "iki")}, // 101 replayed
	}
	got := make(chan Message, 8)
	c := newTestClient(t, f, func(m Message) error { got <- m; return nil })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := c.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inbox(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	for _, want := range []string{"bir", "iki"} {
		select {
		case m := <-got:
			if m.Text != want || m.ThreadID != "t1" || m.Sender.Username != "ayse" || m.Time.UnixMilli() != 1700000001000 {
				t.Errorf("got %+v, want %q", m, want)
			}
		case <-ctx.Done():
			t.Fatalf("no message %q", want)
		}
	}
	for range 6 { // both connections: subscription and two changes each
		select {
		case <-f.acks:
		case <-ctx.Done():
			t.Fatal("a payload was not acknowledged")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v", err)
	}
	if len(got) != 0 {
		t.Errorf("delivered twice: %+v", <-got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cursors) != 2 || f.cursors[0] != `{"seq_id":100}` || f.cursors[1] != `{"seq_id":102}` {
		t.Errorf("positions asked for: %v", f.cursors)
	}
}

func TestSessionProblems(t *testing.T) {
	for _, tc := range []struct {
		name, redirect, page string
		want                 error
	}{
		{"login page", "/accounts/login/?next=x", "", ErrLoggedOut},
		{"challenge", "/challenge/abc/", "", ErrChallenge},
		{"page without account", "", strings.Replace(testPage, `"data":{"fbid":"178000","username":"test.account"},"id":"42"`, `"data":null,"id":null`, 1), ErrLoggedOut},
		{"page without configuration", "", "<html></html>", errNoConfig},
	} {
		f := newFake(t)
		f.redirect, f.page = tc.redirect, tc.page
		if err := newTestClient(t, f, nil).Load(t.Context()); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestExpiredPosition(t *testing.T) {
	if _, err := parseSyncPayload(syncFrame(opResnapshot, nil)); !errors.Is(err, ErrPosition) {
		t.Errorf("got %v", err)
	}
}

func TestMessageContent(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		check         func(Message) bool
	}{
		{"photos", `{"__typename":"SlideMessageImageContent","attachments":[{"attachment_cdn_url":"https://a","preview_width":3},{"attachment_cdn_url":""}]}`,
			func(m Message) bool { return len(m.Media) == 1 && m.Media[0].Kind == "image" && m.Media[0].Width == 3 }},
		{"photos and videos", `{"ordered_photo_video_attachments":[{"attachment_cdn_url":"https://a"},{"attachment_cdn_url":"https://b","dash_manifest":"x"}]}`,
			func(m Message) bool {
				return len(m.Media) == 2 && m.Media[0].Kind == "image" && m.Media[1].Kind == "video"
			}},
		{"voice", `{"audio_attachments":[{"attachment_cdn_url":"https://a","playable_duration_ms":2500}]}`,
			func(m Message) bool {
				return m.Media[0].Kind == "voice" && m.Media[0].Duration == 2500*time.Millisecond
			}},
		{"view once", `{"__typename":"SlideMessageRavenVideoContent","view_mode":0,"attachment":{"attachment_cdn_url":"https://a"}}`,
			func(m Message) bool { return m.ViewOnce && m.Media[0].Kind == "video" && m.Media[0].URL == "" }},
		{"kept in the chat", `{"__typename":"SlideMessageRavenImageContent","view_mode":2,"attachment":{"attachment_cdn_url":"https://a"}}`,
			func(m Message) bool { return !m.ViewOnce && m.Media[0].URL == "https://a" }},
		{"sticker", `{"__typename":"SlideMessageStoreStickerContent","preview_url":"https://a"}`,
			func(m Message) bool { return m.Media[0].Kind == "sticker" }},
		{"shared post", `{"xma":{"header_title_text":"vakif","caption_body_text":"Su kuyusu","target_url":"https://www.instagram.com/p/x","preview_image":{"url":"https://i"}}}`,
			func(m Message) bool {
				return *m.Share == Share{Title: "vakif", Caption: "Su kuyusu", URL: "https://www.instagram.com/p/x", ImageURL: "https://i"}
			}},
		{"system line", `{"text_fragments":[{"plaintext":"Ayse "},{"plaintext":"changed the theme"}]}`,
			func(m Message) bool { return m.System && m.Text == "Ayse changed the theme" }},
		{"a field of another type", `{"view_mode":"new","attachments":[{"attachment_cdn_url":"https://a"}]}`,
			func(m Message) bool { return len(m.Media) == 1 }},
	} {
		w := wireMessage{ID: "m", Content: json.RawMessage(tc.content)}
		if m := w.message("t", "me"); !tc.check(m) {
			t.Errorf("%s: %+v", tc.name, m)
		}
	}
}

func TestDownloadOnlyFromInstagram(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://instagram.fist4-1.fna.fbcdn.net/x.jpg": true,
		"https://scontent.cdninstagram.com/x.jpg":       true,
		"http://scontent.cdninstagram.com/x.jpg":        false,
		"https://fbcdn.net.example.com/x.jpg":           false,
		"https://evilfbcdn.net/x.jpg":                   false,
		"https://a.fbcdn.net:8443/x.jpg":                false,
		"https://169.254.169.254/":                      false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := checkMediaURL(u) == nil; got != ok {
			t.Errorf("%s: allowed %t", raw, got)
		}
	}
}
