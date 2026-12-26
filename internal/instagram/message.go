package instagram

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Message is a direct message.
type Message struct {
	ID       string
	ThreadID string
	SenderID string // the sender's messaging id, not the profile id
	Own      bool   // sent by the account itself
	Sender   User   // as far as the answer names it
	Time     time.Time
	Text     string
	// Snippet is Instagram's one-line description, such as "Sent a photo".
	Snippet string
	// Type is Instagram's content type, for messages that are not text.
	Type string
	// ClientID is the id the sending client chose (SendText returns it), so
	// an echo of our own message can be recognized.
	ClientID string
	// Partial marks a message of the inbox list, which has no content: Thread
	// returns the whole message.
	Partial bool

	System    bool // a line Instagram wrote, such as "changed the theme"
	Forwarded bool
	// ViewOnce marks a photo or video to be opened once in the app. Its
	// Media has no URL.
	ViewOnce  bool
	Media     []Media
	Share     *Share
	Reactions []Reaction
	ReplyTo   *Reply
}

// Media is a photo, video, voice message or sticker. The URLs are signed and
// expire; Thread returns fresh ones.
type Media struct {
	Kind          string // image, video, voice or sticker
	URL           string
	PreviewURL    string // picture of a video
	Width, Height int
	Duration      time.Duration
}

// Share is a post, reel, story, profile or link sent in a message.
type Share struct {
	Title    string // usually the author's username
	Subtitle string
	Caption  string
	URL      string
	ImageURL string
}

// Reaction is an emoji on a message.
type Reaction struct {
	Emoji    string
	SenderID string // messaging id
	Own      bool
}

// Reply is the message another one answers.
type Reply struct {
	ID   string
	Own  bool
	Text string
}

// User is a person in a conversation.
type User struct {
	ID          string // profile id
	MessagingID string // what messages and reactions name senders by
	Username    string
	Name        string
	PictureURL  string
	Verified    bool
}

type wireUser struct {
	ID          string `json:"id"`
	MessagingID string `json:"interop_messaging_user_fbid"`
	Username    string `json:"username"`
	Name        string `json:"full_name"`
	PictureURL  string `json:"profile_pic_url"`
	Verified    bool   `json:"is_verified"`
}

func (u wireUser) user() User { return User(u) }

// wireMessage is a message as answered. The parts whose shape varies are
// decoded leniently, see lenient.
type wireMessage struct {
	ID        string `json:"message_id"`
	NodeID    string `json:"id"` // the same id; the inbox list has only this one
	ThreadID  string `json:"thread_fbid"`
	SenderID  string `json:"sender_fbid"`
	Text      string `json:"text_body"`
	Snippet   string `json:"igd_snippet"`
	Type      string `json:"content_type"`
	TimeMS    string `json:"timestamp_ms"`
	ClientID  string `json:"offline_threading_id"`
	Forwarded bool   `json:"igd_is_forwarded"`
	Sender    *struct {
		User wireUser `json:"user_dict"`
	} `json:"sender"`
	Content   json.RawMessage `json:"content"`
	Reactions json.RawMessage `json:"reactions"`
	RepliedTo json.RawMessage `json:"replied_to_message"`
}

type wireAttachment struct {
	Typename   string `json:"__typename"`
	URL        string `json:"attachment_cdn_url"`
	PreviewURL string `json:"preview_cdn_url"`
	Width      int    `json:"preview_width"`
	Height     int    `json:"preview_height"`
	Dash       string `json:"dash_manifest"` // videos only
	DurationMS int    `json:"playable_duration_ms"`
	WebpURL    string `json:"attachment_webp_url"` // animated media
}

type wireImage struct {
	URL string `json:"url"`
}

// wireContent joins the fields of all content types; __typename says which.
type wireContent struct {
	Typename    string           `json:"__typename"`
	Attachments []wireAttachment `json:"attachments"`
	Videos      []wireAttachment `json:"videos"`
	Mixed       []wireAttachment `json:"ordered_photo_video_attachments"`
	Audios      []wireAttachment `json:"audio_attachments"`
	Animated    []wireAttachment `json:"animated_media"`
	// Photos and videos taken in the chat ("raven"). View mode 2 keeps them
	// in the chat; the others are viewed once or twice.
	Raven    *wireAttachment `json:"attachment"`
	ViewMode int             `json:"view_mode"`
	// Stickers.
	PreviewURL string `json:"preview_url"`
	Width      int    `json:"preview_width"`
	Height     int    `json:"preview_height"`

	Fragments []struct {
		Text string `json:"plaintext"`
	} `json:"text_fragments"`

	ShareText string `json:"xma_text_body"`
	Share     *struct {
		Header   string     `json:"header_title_text"`
		Title    string     `json:"title_text"`
		Subtitle string     `json:"subtitle_text"`
		Caption  string     `json:"caption_body_text"`
		Eyebrow  string     `json:"eyebrow_text"`
		URL      string     `json:"target_url"`
		Image    *wireImage `json:"preview_image"`
	} `json:"xma"`
}

// lenient decodes what fits: a field of an unexpected type is left empty, so
// a message with a surprising part still arrives.
func lenient(raw json.RawMessage, out any) {
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, out)
	}
}

// message converts w. threadID is the conversation it came with.
func (w *wireMessage) message(threadID, viewer string) Message {
	m := Message{ID: w.ID, ThreadID: threadID, Own: w.SenderID == viewer, SenderID: w.SenderID,
		Text: w.Text, Snippet: w.Snippet, Type: w.Type, ClientID: w.ClientID, Forwarded: w.Forwarded}
	if m.ID == "" {
		m.ID, m.Partial = w.NodeID, true
	}
	if m.ThreadID == "" {
		m.ThreadID = w.ThreadID
	}
	if w.Sender != nil {
		m.Sender = w.Sender.User.user()
	}
	if ms, err := strconv.ParseInt(w.TimeMS, 10, 64); err == nil {
		m.Time = time.UnixMilli(ms)
	}

	var c wireContent
	lenient(w.Content, &c)
	c.fill(&m)

	var reactions []wireReaction
	lenient(w.Reactions, &reactions)
	for _, r := range reactions {
		if r.Emoji != "" {
			m.Reactions = append(m.Reactions, r.reaction(viewer))
		}
	}
	var reply *wireMessage
	lenient(w.RepliedTo, &reply)
	if reply != nil && (reply.ID != "" || reply.NodeID != "") {
		m.ReplyTo = &Reply{ID: reply.ID, Own: reply.SenderID == viewer, Text: reply.Text}
		if m.ReplyTo.ID == "" {
			m.ReplyTo.ID = reply.NodeID
		}
		if m.ReplyTo.Text == "" {
			m.ReplyTo.Text = reply.Snippet
		}
	}
	return m
}

func (a wireAttachment) media(kind string) Media {
	return Media{Kind: kind, URL: a.URL, PreviewURL: a.PreviewURL, Width: a.Width, Height: a.Height,
		Duration: time.Duration(a.DurationMS) * time.Millisecond}
}

// visual is the kind of an attachment that is a photo or a video.
func (a wireAttachment) visual() string {
	if a.Dash != "" || strings.Contains(a.Typename, "Video") {
		return "video"
	}
	return "image"
}

func (c *wireContent) fill(m *Message) {
	for _, a := range c.Attachments {
		m.Media = append(m.Media, a.media("image"))
	}
	for _, a := range c.Videos {
		m.Media = append(m.Media, a.media("video"))
	}
	for _, a := range c.Mixed {
		m.Media = append(m.Media, a.media(a.visual()))
	}
	for _, a := range c.Audios {
		m.Media = append(m.Media, a.media("voice"))
	}
	for _, a := range c.Animated {
		a.URL, a.PreviewURL = a.WebpURL, ""
		m.Media = append(m.Media, a.media("sticker"))
	}
	if c.Raven != nil {
		kind := "image"
		if strings.Contains(c.Typename, "Video") {
			kind = "video"
		}
		if c.ViewMode == 2 {
			m.Media = append(m.Media, c.Raven.media(kind))
		} else {
			m.ViewOnce = true
			m.Media = append(m.Media, Media{Kind: kind})
		}
	}
	if strings.Contains(c.Typename, "Sticker") && c.PreviewURL != "" {
		m.Media = append(m.Media, Media{Kind: "sticker", URL: c.PreviewURL, Width: c.Width, Height: c.Height})
	}
	if len(c.Fragments) > 0 {
		m.System = true
		var b strings.Builder
		for _, f := range c.Fragments {
			b.WriteString(f.Text)
		}
		if m.Text == "" {
			m.Text = b.String()
		}
	}
	if x := c.Share; x != nil {
		s := &Share{Title: x.Header, Subtitle: x.Subtitle, Caption: x.Caption, URL: x.URL}
		if s.Title == "" {
			s.Title = x.Title
		} else if s.Subtitle == "" {
			s.Subtitle = x.Title
		}
		if s.Title == "" {
			s.Title = x.Eyebrow // of a story that has expired
		}
		if x.Image != nil {
			s.ImageURL = x.Image.URL
		}
		if *s != (Share{}) {
			m.Share = s
		}
		if m.Text == "" {
			m.Text = c.ShareText
		}
	}
	// A type without a URL cannot be shown; Type and Snippet still tell what
	// it was.
	if !m.ViewOnce {
		kept := m.Media[:0]
		for _, x := range m.Media {
			if x.URL != "" {
				kept = append(kept, x)
			}
		}
		m.Media = kept
	}
}

type wireReaction struct {
	Emoji    string `json:"reaction"`
	SenderID string `json:"sender_fbid"`
}

func (r wireReaction) reaction(viewer string) Reaction {
	return Reaction{Emoji: r.Emoji, SenderID: r.SenderID, Own: r.SenderID == viewer}
}
