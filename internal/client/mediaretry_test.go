package client

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/mdenesfe/wax/internal/media"
	"github.com/mdenesfe/wax/internal/testutil/fakewa"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
)

// sealMediaRetryResult builds what the phone sends back: a
// MediaRetryNotification encrypted like the request.
func sealMediaRetryResult(t testing.TB, id, directPath string, result uint64, mediaKey []byte) (ct, iv []byte) {
	t.Helper()
	var plain []byte
	plain = protowire.AppendString(protowire.AppendTag(plain, 1, protowire.BytesType), id)
	if directPath != "" {
		plain = protowire.AppendString(protowire.AppendTag(plain, 2, protowire.BytesType), directPath)
	}
	plain = protowire.AppendVarint(protowire.AppendTag(plain, 3, protowire.VarintType), result)
	plain = protowire.AppendBytes(protowire.AppendTag(plain, 4, protowire.BytesType), []byte("secret")) // unread field
	gcm, err := mediaRetryGCM(mediaKey)
	must(t, err)
	iv = bytes.Repeat([]byte{7}, gcm.NonceSize())
	return gcm.Seal(nil, iv, plain, []byte(id)), iv
}

func TestMediaRetryRequestRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	ct, iv, err := sealMediaRetryRequest("3EB0AA", key)
	must(t, err)
	gcm, err := mediaRetryGCM(key)
	must(t, err)
	plain, err := gcm.Open(nil, iv, ct, []byte("3EB0AA"))
	must(t, err)
	num, typ, n := protowire.ConsumeTag(plain)
	id, m := protowire.ConsumeString(plain[n:])
	if num != 1 || typ != protowire.BytesType || id != "3EB0AA" || n+m != len(plain) {
		t.Fatalf("ServerErrorReceipt decoded as field %d type %d %q", num, typ, id)
	}
	// The message id is bound as additional data.
	if _, err := gcm.Open(nil, iv, ct, []byte("3EB0AB")); err == nil {
		t.Fatal("opened with another message id")
	}
}

func TestOpenMediaRetryResult(t *testing.T) {
	key := bytes.Repeat([]byte{2}, 32)
	ct, iv := sealMediaRetryResult(t, "ID1", "/v/t62/new?ccb=1", mediaRetrySuccess, key)
	res, err := openMediaRetryResult("ID1", key, ct, iv)
	must(t, err)
	if res.stanzaID != "ID1" || res.directPath != "/v/t62/new?ccb=1" || res.result != mediaRetrySuccess {
		t.Fatalf("result %+v", res)
	}
	if _, err := openMediaRetryResult("ID2", key, ct, iv); err == nil {
		t.Fatal("opened with another message id")
	}
	if _, err := openMediaRetryResult("ID1", bytes.Repeat([]byte{3}, 32), ct, iv); err == nil {
		t.Fatal("opened with another media key")
	}
	if _, err := openMediaRetryResult("ID1", key, ct, iv[:4]); err == nil {
		t.Fatal("accepted a short iv")
	}
}

func TestMediaGone(t *testing.T) {
	for status, want := range map[int]bool{403: true, 404: true, 410: true, 500: false, 401: false} {
		if got := mediaGone(&media.HTTPError{Status: status}); got != want {
			t.Errorf("status %d: mediaGone %v", status, got)
		}
	}
	if mediaGone(errors.New("network")) {
		t.Error("plain error counted as gone")
	}
}

// expiredImage uploads a photo to the fake media server and returns an
// image message whose direct path no longer exists, plus the real path.
func expiredImage(t *testing.T, host string, photo []byte) (*wae2e.ImageMessage, string) {
	t.Helper()
	enc, err := media.Encrypt(photo, media.Image)
	must(t, err)
	tr := &media.Transfer{Scheme: "http"}
	up, err := tr.Upload(t.Context(), &media.Conn{Auth: "media-auth", Hosts: []string{host}}, enc, media.Image)
	must(t, err)
	old := "/v/t62/expired?ccb=1"
	return &wae2e.ImageMessage{DirectPath: &old, MediaKey: enc.MediaKey, FileSHA256: enc.FileSHA256,
		FileEncSHA256: enc.FileEncSHA256, FileLength: &enc.FileLength}, up.DirectPath
}

// serveMediaConn answers the media_conn IQ the download needs.
func serveMediaConn(t *testing.T, h *harness, c *fakewa.Conn, host string) {
	t.Helper()
	iq, err := c.ReadIQ(h.ctx, "w:m")
	must(t, err)
	id, _ := iq.AttrString("id")
	must(t, c.Send(h.ctx, fakewa.Result(id, wabin.Node{Tag: "media_conn", Attrs: wabin.Attrs{"auth": "media-auth", "ttl": 3600},
		Content: []wabin.Node{{Tag: "host", Attrs: wabin.Attrs{"hostname": host}}}})))
}

func TestDownloadOrReupload(t *testing.T) {
	h, c, _ := loggedIn(t, nil)
	h.client.mediaScheme = "http"
	_, host := fakeMediaServer(t)
	photo := bytes.Repeat([]byte("JPEGDATA"), 3000)
	img, fresh := expiredImage(t, host, photo)
	bob := wabin.JID{User: "905551112233", Server: wabin.ServerUser}

	type result struct {
		data    []byte
		changed bool
		err     error
	}
	done := make(chan result, 1)
	msg := &wae2e.Message{ImageMessage: img}
	go func() {
		data, changed, err := h.client.DownloadOrReupload(h.ctx, msg, bob, wabin.JID{}, false, "3EB0MSG1")
		done <- result{data, changed, err}
	}()
	serveMediaConn(t, h, c, host)

	rcpt, err := c.ReadUntil(h.ctx, func(n *wabin.Node) bool { return n.Tag == "receipt" && n.Attrs["type"] == "server-error" })
	must(t, err)
	if id, _ := rcpt.AttrString("id"); id != "3EB0MSG1" {
		t.Fatalf("receipt id %q", id)
	}
	if to, _ := rcpt.AttrJID("to"); to.User != testUser || to.Device != 0 {
		t.Fatalf("receipt to %v, want our number without device", to)
	}
	rmr, _ := rcpt.Child("rmr")
	if jid, _ := rmr.AttrJID("jid"); jid != bob {
		t.Fatalf("rmr jid %v", jid)
	}
	if fm, _ := rmr.AttrString("from_me"); fm != "false" {
		t.Fatalf("rmr from_me %q", fm)
	}
	if rmr.Attrs["participant"] != nil {
		t.Fatal("participant outside a group")
	}
	enc, _ := rcpt.Child("encrypt")
	p, _ := enc.Child("enc_p")
	v, _ := enc.Child("enc_iv")
	ct, _ := p.Bytes()
	iv, _ := v.Bytes()
	gcm, err := mediaRetryGCM(img.GetMediaKey())
	must(t, err)
	if _, err := gcm.Open(nil, iv, ct, []byte("3EB0MSG1")); err != nil {
		t.Fatalf("request does not decrypt: %v", err)
	}

	rct, riv := sealMediaRetryResult(t, "3EB0MSG1", fresh, mediaRetrySuccess, img.GetMediaKey())
	must(t, c.Send(h.ctx, wabin.Node{Tag: "notification", Attrs: wabin.Attrs{"from": wabin.JID{User: testUser, Server: wabin.ServerUser},
		"id": "3EB0MSG1", "type": "mediaretry", "t": "1700000005"}, Content: []wabin.Node{
		{Tag: "rmr", Attrs: wabin.Attrs{"jid": bob, "from_me": false}},
		{Tag: "encrypt", Content: []wabin.Node{{Tag: "enc_p", Content: rct}, {Tag: "enc_iv", Content: riv}}},
	}}))
	ack, err := c.ReadUntil(h.ctx, func(n *wabin.Node) bool { return n.Tag == "ack" && n.Attrs["id"] == "3EB0MSG1" })
	must(t, err)
	if ack.Attrs["class"] != "notification" {
		t.Fatalf("ack class %v", ack.Attrs["class"])
	}

	r := <-done
	must(t, r.err)
	if !r.changed || !bytes.Equal(r.data, photo) || img.GetDirectPath() != fresh {
		t.Fatalf("changed %v, path %q, %d bytes", r.changed, img.GetDirectPath(), len(r.data))
	}
}

func TestDownloadOrReuploadGone(t *testing.T) {
	h, c, _ := loggedIn(t, nil)
	h.client.mediaScheme = "http"
	_, host := fakeMediaServer(t)
	img, _ := expiredImage(t, host, []byte("PHOTO"))
	group := wabin.JID{User: "120363000000000001", Server: wabin.ServerGroup}
	author := wabin.JID{User: "905551112233", Device: 3, Server: wabin.ServerUser}

	done := make(chan error, 1)
	go func() {
		_, _, err := h.client.DownloadOrReupload(h.ctx, &wae2e.Message{ImageMessage: img}, group, author, false, "3EB0MSG2")
		done <- err
	}()
	serveMediaConn(t, h, c, host)
	rcpt, err := c.ReadUntil(h.ctx, func(n *wabin.Node) bool { return n.Tag == "receipt" && n.Attrs["type"] == "server-error" })
	must(t, err)
	rmr, _ := rcpt.Child("rmr")
	if p, _ := rmr.AttrJID("participant"); p != author.ToNonAD() {
		t.Fatalf("rmr participant %v", p)
	}
	must(t, c.Send(h.ctx, wabin.Node{Tag: "notification", Attrs: wabin.Attrs{"from": wabin.JID{User: testUser, Server: wabin.ServerUser},
		"id": "3EB0MSG2", "type": "mediaretry", "t": "1700000006"}, Content: []wabin.Node{
		{Tag: "rmr", Attrs: wabin.Attrs{"jid": group, "from_me": false, "participant": author.ToNonAD()}},
		{Tag: "error", Attrs: wabin.Attrs{"code": 2}},
	}}))
	if err := <-done; !errors.Is(err, ErrMediaGone) {
		t.Fatalf("err %v, want ErrMediaGone", err)
	}
}
