package instagram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Thread is a conversation.
type Thread struct {
	ID         string // the id messages carry and SendText takes
	Title      string
	Group      bool
	Folder     Folder
	PictureURL string // of a group that has one
	Users      []User // without the account itself
	Self       User
	Messages   []Message
	// Older is where Older continues; empty when there is nothing before
	// Messages.
	Older string
}

type wireMessages struct {
	Edges []struct {
		Node *wireMessage `json:"node"`
	} `json:"edges"`
	Page struct {
		End  string `json:"end_cursor"`
		More bool   `json:"has_next_page"`
	} `json:"page_info"`
}

func (w *wireMessages) messages(threadID, viewer string) (list []Message, older string) {
	if w == nil {
		return nil, ""
	}
	for _, e := range w.Edges {
		if e.Node != nil {
			list = append(list, e.Node.message(threadID, viewer))
		}
	}
	if w.Page.More {
		older = w.Page.End
	}
	return list, older
}

type wireThread struct {
	ID         string        `json:"id"`
	Title      string        `json:"thread_title"`
	Group      bool          `json:"is_group"`
	PictureURL string        `json:"thread_image_url"`
	Users      []wireUser    `json:"users"`
	Viewer     wireUser      `json:"viewer"`
	Messages   *wireMessages `json:"slide_messages"`
	Folder     Folder        `json:"system_folder"`
}

func (w *wireThread) thread(viewer string) Thread {
	t := Thread{ID: w.ID, Title: w.Title, Group: w.Group, Folder: w.Folder, PictureURL: w.PictureURL, Self: w.Viewer.user()}
	for _, u := range w.Users {
		if u.MessagingID != viewer {
			t.Users = append(t.Users, u.user())
		}
	}
	t.Messages, t.Older = w.Messages.messages(w.ID, viewer)
	return t
}

// Folder names a list of conversations.
type Folder string

// Folders.
const (
	FolderInbox    Folder = "INBOX"
	FolderRequests Folder = "PENDING" // from people the account has not accepted
	FolderSpam     Folder = "SPAM"
)

// List returns the first conversations of a folder, with Partial messages.
// Inbox must have been called.
func (c *Client) List(ctx context.Context, folder Folder) ([]Thread, error) {
	var data struct {
		Mailbox *struct {
			Threads struct {
				Edges []struct {
					Node struct {
						Thread *wireThread `json:"as_ig_direct_thread"`
					} `json:"node"`
				} `json:"edges"`
			} `json:"threads_by_folder"`
		} `json:"fetch__SlideMailbox"`
	}
	err := c.query(ctx, "IGDThreadListOffMsysPaginationQuery", docFolder, map[string]any{
		"count":                   20,
		"cursor":                  nil,
		"folder":                  folder,
		"newer_than_timestamp_ms": nil,
		"id":                      c.messagingID(),
		flag + "IGDPinnedThreadsRenderEnabledGKrelayprovider": true,
		flag + "IGDMaxUnreadMessagesCountrelayprovider":       5,
		flag + "PolarisAIGMAccountLabelEnabledrelayprovider":  false,
		flag + "IGDThreadListActionsEnabledGKrelayprovider":   true,
	}, &data)
	if err != nil {
		return nil, err
	}
	if data.Mailbox == nil {
		return nil, errors.New("instagram: the folder answer has no mailbox")
	}
	var threads []Thread
	for _, e := range data.Mailbox.Threads.Edges {
		if t := e.Node.Thread; t != nil {
			threads = append(threads, t.thread(c.messagingID()))
		}
	}
	return threads, nil
}

// Accept accepts a message request: the conversation moves to the inbox, and
// the other person can see that. Only then can it be answered.
func (c *Client) Accept(ctx context.Context, threadID string) error {
	var data struct {
		Accepted *struct {
			ID string `json:"id"`
		} `json:"ig_direct_accept_message_request"`
	}
	err := c.query(ctx, "useIGDirectAcceptMessageRequestMutation", docAccept, map[string]any{
		"thread_fbid":          threadID,
		"ig_inbox_folder":      nil,
		"offline_threading_id": NewClientID(),
	}, &data)
	if err != nil {
		return err
	}
	if data.Accepted == nil {
		return errors.New("instagram: the message request was not accepted")
	}
	return nil
}

// Thread returns a conversation with its latest messages. It does not mark
// them as read.
func (c *Client) Thread(ctx context.Context, id string) (Thread, error) {
	var data struct {
		Thread *struct {
			Direct *wireThread `json:"as_ig_direct_thread"`
		} `json:"get_slide_thread_nullable"`
	}
	err := c.query(ctx, "IGDThreadDetailQuery", docThread, map[string]any{
		"min_uq_seq_id": nil,
		"thread_fbid":   id,
		flag + "IGDEnableOffMsysChatThemesQErelayprovider":   false,
		flag + "IGDInitialMessagePageCountrelayprovider":     20,
		flag + "PolarisAIGMAccountLabelEnabledrelayprovider": false,
	}, &data)
	if err != nil {
		return Thread{}, err
	}
	if data.Thread == nil || data.Thread.Direct == nil {
		return Thread{}, errors.New("instagram: the conversation is not available")
	}
	c.learnMessagingID(data.Thread.Direct.Viewer.MessagingID)
	return data.Thread.Direct.thread(c.messagingID()), nil
}

// Older returns the messages before cursor, a Thread's or an earlier call's
// older value, and where to continue ("" at the beginning).
func (c *Client) Older(ctx context.Context, threadID, cursor string) (list []Message, older string, err error) {
	var data struct {
		Thread *struct {
			Direct *wireThread `json:"as_ig_direct_thread"`
		} `json:"fetch__SlideThread"`
	}
	err = c.query(ctx, "IGDMessageListOffMsysQuery", docMessages, map[string]any{
		"id":                    threadID,
		"after":                 cursor,
		"before":                nil,
		"first":                 20,
		"last":                  nil,
		"newer_than_message_id": nil,
		"older_than_message_id": nil,
		flag + "IGDInitialMessagePageCountrelayprovider": 20,
	}, &data)
	if err != nil {
		return nil, "", err
	}
	if data.Thread == nil || data.Thread.Direct == nil {
		return nil, "", errors.New("instagram: the conversation is not available")
	}
	list, older = data.Thread.Direct.Messages.messages(threadID, c.messagingID())
	return list, older, nil
}

// Profile is what a profile page shows.
type Profile struct {
	ID        string        `json:"id"`
	Username  string        `json:"username"`
	Name      string        `json:"name"`
	Biography string        `json:"biography"`
	Links     []ProfileLink `json:"links"`
	Followers int           `json:"followers"`
	Following int           `json:"following"`
	Posts     int           `json:"posts"`
	Private   bool          `json:"private"`
	Verified  bool          `json:"verified"`
	Business  bool          `json:"business"`
}

// ProfileLink is a link on a profile.
type ProfileLink struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Profile returns the profile of a user, by profile id.
func (c *Client) Profile(ctx context.Context, userID string) (*Profile, error) {
	var data struct {
		User *struct {
			ID        string        `json:"id"`
			Username  string        `json:"username"`
			Name      string        `json:"full_name"`
			Biography string        `json:"biography"`
			Links     []ProfileLink `json:"bio_links"`
			Followers int           `json:"follower_count"`
			Following int           `json:"following_count"`
			Posts     int           `json:"media_count"`
			Private   bool          `json:"is_private"`
			Verified  bool          `json:"is_verified"`
			Business  bool          `json:"is_business"`
		} `json:"user"`
	}
	err := c.query(ctx, "PolarisProfilePageContentQuery", docProfile, map[string]any{
		"enable_integrity_filters": true,
		"id":                       userID,
		flag + "PolarisCannesGuardianExperienceEnabledrelayprovider": true,
		flag + "PolarisCASB976ProfileEnabledrelayprovider":           false,
		flag + "PolarisWebSchoolsEnabledrelayprovider":               false,
		flag + "PolarisRepostsConsumptionEnabledrelayprovider":       true,
	}, &data)
	if err != nil {
		return nil, err
	}
	if data.User == nil {
		return nil, errors.New("instagram: the profile is not available")
	}
	p := Profile(*data.User)
	if p.Links == nil {
		p.Links = []ProfileLink{}
	}
	return &p, nil
}

// ErrExpired means a file's signed URL is no longer valid.
var ErrExpired = errors.New("instagram: the file's address has expired")

// mediaHTTP downloads files. It never carries the session's cookies.
var mediaHTTP = &http.Client{
	Timeout: 4 * time.Minute,
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("too many redirects")
		}
		return checkMediaURL(r.URL)
	},
}

// checkMediaURL allows Instagram's file servers only: the URLs come out of
// messages, and wax must not fetch other addresses for whoever wrote one.
func checkMediaURL(u *url.URL) error {
	host := u.Hostname()
	if u.Scheme == "https" && u.Port() == "" && u.User == nil &&
		(strings.HasSuffix(host, ".fbcdn.net") || strings.HasSuffix(host, ".cdninstagram.com")) {
		return nil
	}
	return errors.New("instagram: the file is not on Instagram's servers")
}

// Download opens a file of a Media, Share or User. The caller closes it.
func (c *Client) Download(ctx context.Context, fileURL string) (body io.ReadCloser, contentType string, err error) {
	u, err := url.Parse(fileURL)
	if err != nil {
		return nil, "", errors.New("instagram: unreadable file address")
	}
	if err := checkMediaURL(u); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the signed URL
		}
		return nil, "", fmt.Errorf("instagram: download: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.Header.Get("Content-Type"), nil
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		err = ErrExpired
	default:
		err = fmt.Errorf("instagram: download answered %d", resp.StatusCode)
	}
	resp.Body.Close()
	return nil, "", err
}
