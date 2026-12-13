package api

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mdenesfe/wax/internal/wabin"
	"github.com/mdenesfe/wax/proto/wae2e"
)

func TestLinkPreviewPayload(t *testing.T) {
	s := &Server{}
	to := wabin.JID{User: "905550000002", Server: wabin.ServerUser}
	thumb := []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3}
	const link = "https://example.org/report"

	kind, data, err := s.payload(context.Background(), nil, to, &sendRequest{
		Text:    "Details: " + link,
		Preview: &previewRequest{URL: link, Title: "Annual report", Description: "What we did.", ThumbnailBase64: base64.StdEncoding.EncodeToString(thumb)},
	})
	if err != nil || kind != "message" {
		t.Fatalf("payload: kind %q, err %v", kind, err)
	}
	var msg wae2e.Message
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	ext := msg.GetExtendedTextMessage()
	if msg.Conversation != nil || ext == nil {
		t.Fatalf("a preview must be sent as an extended text message, got %v", &msg)
	}
	if ext.GetText() != "Details: "+link || ext.GetMatchedText() != link || ext.GetTitle() != "Annual report" ||
		ext.GetDescription() != "What we did." || string(ext.GetJPEGThumbnail()) != string(thumb) {
		t.Errorf("preview fields: %v", ext)
	}

	// Without a preview the text stays a plain conversation message.
	_, data, err = s.payload(context.Background(), nil, to, &sendRequest{Text: "Details: " + link})
	if err != nil {
		t.Fatal(err)
	}
	msg.Reset()
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.GetConversation() == "" || msg.ExtendedTextMessage != nil {
		t.Errorf("plain text: %v", &msg)
	}

	bad := map[string]*sendRequest{
		"preview.url must appear in text": {Text: "no link here", Preview: &previewRequest{URL: link, Title: "x"}},
		"preview.title is required":       {Text: link, Preview: &previewRequest{URL: link}},
		"preview.thumbnail_base64":        {Text: link, Preview: &previewRequest{URL: link, Title: "x", ThumbnailBase64: "%%"}},
		"at most 100 KiB":                 {Text: link, Preview: &previewRequest{URL: link, Title: "x", ThumbnailBase64: base64.StdEncoding.EncodeToString(make([]byte, maxThumbnail+1))}},
		"preview goes with text only":     {Media: &mediaRequest{DataBase64: "AAAA"}, Preview: &previewRequest{URL: link, Title: "x"}},
		"forward cannot be combined":      {Forward: &forwardRequest{Chat: "x", MessageID: "y"}, Preview: &previewRequest{URL: link, Title: "x"}},
	}
	for want, req := range bad {
		if _, _, err := s.payload(context.Background(), nil, to, req); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}
