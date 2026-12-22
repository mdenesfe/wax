package client

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/mdenesfe/wax/internal/cryptoutil"
	"github.com/mdenesfe/wax/internal/media"
	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
)

// Media re-upload. The media servers keep a file only for a while; after
// that its direct path answers 403, 404 or 410 and only the phones of the
// chat still hold the file. A companion then asks its own phone to upload
// the file again: a receipt of type "server-error" to our own number, whose
// payload (encrypted with a key derived from the message's media key) names
// the message. The phone answers with a "mediaretry" notification carrying,
// encrypted the same way, the new direct path or a result saying why not.
// See docs/protocol/10-media.md.

const (
	mediaRetryInfo    = "WhatsApp Media Retry Notification"
	mediaRetryTimeout = 30 * time.Second
	mediaRetrySuccess = 1 // MediaRetryNotification.ResultType SUCCESS
)

// ErrMediaGone means the phone could not upload the media again either:
// the file is gone for good.
var ErrMediaGone = errors.New("client: media is no longer available")

// mediaRetryReply is what a "mediaretry" notification carried.
type mediaRetryReply struct {
	ciphertext, iv []byte
	errorCode      int64 // from an <error code=…> child; 0 when absent
}

// mediaRetries holds the re-upload requests waiting for the phone's answer,
// by message id.
type mediaRetries struct {
	mu      sync.Mutex
	waiting map[string]chan mediaRetryReply
}

func (r *mediaRetries) wait(id string) (<-chan mediaRetryReply, func()) {
	ch := make(chan mediaRetryReply, 1)
	r.mu.Lock()
	if r.waiting == nil {
		r.waiting = map[string]chan mediaRetryReply{}
	}
	r.waiting[id] = ch
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		if r.waiting[id] == ch {
			delete(r.waiting, id)
		}
		r.mu.Unlock()
	}
}

func (r *mediaRetries) deliver(id string, reply mediaRetryReply) bool {
	r.mu.Lock()
	ch, ok := r.waiting[id]
	r.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- reply:
	default:
	}
	return true
}

func mediaRetryGCM(mediaKey []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(cryptoutil.HKDF(mediaKey, nil, mediaRetryInfo, 32))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealMediaRetryRequest encrypts the ServerErrorReceipt naming message id.
// The message id is the additional data.
func sealMediaRetryRequest(id string, mediaKey []byte) (ciphertext, iv []byte, err error) {
	gcm, err := mediaRetryGCM(mediaKey)
	if err != nil {
		return nil, nil, err
	}
	// ServerErrorReceipt { string stanzaID = 1; }
	plain := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), id)
	iv = make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return nil, nil, err
	}
	return gcm.Seal(nil, iv, plain, []byte(id)), iv, nil
}

// mediaRetryResult is the decrypted MediaRetryNotification.
type mediaRetryResult struct {
	stanzaID, directPath string
	result               uint64
}

// openMediaRetryResult decrypts and parses a MediaRetryNotification:
// { string stanzaID = 1; string directPath = 2; ResultType result = 3; … }.
func openMediaRetryResult(id string, mediaKey, ciphertext, iv []byte) (*mediaRetryResult, error) {
	gcm, err := mediaRetryGCM(mediaKey)
	if err != nil {
		return nil, err
	}
	if len(iv) != gcm.NonceSize() {
		return nil, fmt.Errorf("client: media retry iv of %d bytes", len(iv))
	}
	plain, err := gcm.Open(nil, iv, ciphertext, []byte(id))
	if err != nil {
		return nil, fmt.Errorf("client: decrypt media retry: %w", err)
	}
	var out mediaRetryResult
	for len(plain) > 0 {
		num, typ, n := protowire.ConsumeTag(plain)
		if n < 0 {
			return nil, fmt.Errorf("client: media retry: %w", protowire.ParseError(n))
		}
		plain = plain[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(plain)
			if m < 0 {
				return nil, fmt.Errorf("client: media retry: %w", protowire.ParseError(m))
			}
			out.stanzaID, n = v, m
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(plain)
			if m < 0 {
				return nil, fmt.Errorf("client: media retry: %w", protowire.ParseError(m))
			}
			out.directPath, n = v, m
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(plain)
			if m < 0 {
				return nil, fmt.Errorf("client: media retry: %w", protowire.ParseError(m))
			}
			out.result, n = v, m
		default:
			n = protowire.ConsumeFieldValue(num, typ, plain)
			if n < 0 {
				return nil, fmt.Errorf("client: media retry: %w", protowire.ParseError(n))
			}
		}
		plain = plain[n:]
	}
	return &out, nil
}

// ReuploadMedia asks our phone to upload the media of message id again and
// returns its new direct path. chat is the conversation; participant the
// author in a group (zero value otherwise). It waits up to 30 s for the
// phone; ErrMediaGone means the phone does not have the file either.
func (c *Client) ReuploadMedia(ctx context.Context, chat, participant wabin.JID, fromMe bool, id string, mediaKey []byte) (string, error) {
	s, err := c.activeSession()
	if err != nil {
		return "", err
	}
	if len(mediaKey) == 0 {
		return "", ErrNoMedia
	}
	ct, iv, err := sealMediaRetryRequest(id, mediaKey)
	if err != nil {
		return "", err
	}
	rmr := wabin.Attrs{"jid": chat, "from_me": fromMe}
	if chat.Server == wabin.ServerGroup && participant.User != "" {
		rmr["participant"] = participant.ToNonAD()
	}
	reply, done := c.mediaRetries.wait(id)
	defer done()
	err = s.conn.SendNode(ctx, wabin.Node{
		Tag:   "receipt",
		Attrs: wabin.Attrs{"id": id, "to": s.dev.JID.ToNonAD(), "type": "server-error"},
		Content: []wabin.Node{
			{Tag: "encrypt", Content: []wabin.Node{{Tag: "enc_p", Content: ct}, {Tag: "enc_iv", Content: iv}}},
			{Tag: "rmr", Attrs: rmr},
		},
	})
	if err != nil {
		return "", fmt.Errorf("client: media retry receipt: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, mediaRetryTimeout)
	defer cancel()
	var r mediaRetryReply
	select {
	case r = <-reply:
	case <-ctx.Done():
		return "", fmt.Errorf("client: waiting for media re-upload: %w", ctx.Err())
	}
	if r.errorCode != 0 {
		// The meaning of the codes is not documented; it is kept for logs.
		return "", fmt.Errorf("%w (phone answered error %d)", ErrMediaGone, r.errorCode)
	}
	res, err := openMediaRetryResult(id, mediaKey, r.ciphertext, r.iv)
	if err != nil {
		return "", err
	}
	if res.stanzaID != id {
		return "", fmt.Errorf("client: media retry answers %q, asked %q", res.stanzaID, id)
	}
	if res.result != mediaRetrySuccess || res.directPath == "" {
		return "", fmt.Errorf("%w (result %d)", ErrMediaGone, res.result)
	}
	return res.directPath, nil
}

// onMediaRetry hands a "mediaretry" notification to the request waiting
// for it. The notification id is the message id.
func (s *session) onMediaRetry(n *wabin.Node) {
	s.ack(n)
	id, _ := n.AttrString("id")
	var r mediaRetryReply
	if e, ok := n.Child("error"); ok {
		r.errorCode, _ = e.AttrInt("code")
		if r.errorCode == 0 {
			r.errorCode = -1
		}
	} else if enc, ok := n.Child("encrypt"); ok {
		if p, ok := enc.Child("enc_p"); ok {
			r.ciphertext, _ = p.Bytes()
		}
		if v, ok := enc.Child("enc_iv"); ok {
			r.iv, _ = v.Bytes()
		}
	}
	if !s.c.mediaRetries.deliver(id, r) {
		s.log.Debug("media retry answer nobody waits for")
	}
}

// mediaGone reports whether a download failed because the media servers no
// longer have the file (or the path expired), so asking the phone may help.
func mediaGone(err error) bool {
	var he *media.HTTPError
	return errors.As(err, &he) && (he.Status == 403 || he.Status == 404 || he.Status == 410)
}

// DownloadOrReupload downloads a message's media like Download. When the
// media servers no longer have the file it asks our phone to upload it
// again (see ReuploadMedia) and downloads from the new direct path; the
// message is then updated in place and changed reports true, so the
// caller can store it.
func (c *Client) DownloadOrReupload(ctx context.Context, msg *wae2e.Message, chat, participant wabin.JID, fromMe bool, id string) (data []byte, changed bool, err error) {
	d, typ, ok := mediaOf(msg)
	if !ok {
		return nil, false, ErrNoMedia
	}
	if d.GetDirectPath() != "" {
		data, err = c.DownloadMedia(ctx, d.GetDirectPath(), d.GetMediaKey(), d.GetFileEncSHA256(), d.GetFileSHA256(), typ)
		if err == nil || !mediaGone(err) {
			return data, false, err
		}
	}
	path, err := c.ReuploadMedia(ctx, chat, participant, fromMe, id, d.GetMediaKey())
	if err != nil {
		return nil, false, err
	}
	setDirectPath(d, path)
	data, err = c.DownloadMedia(ctx, path, d.GetMediaKey(), d.GetFileEncSHA256(), d.GetFileSHA256(), typ)
	return data, true, err
}
