package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mdenesfe/wax/internal/igmanager"
	"github.com/mdenesfe/wax/internal/instagram"
	"github.com/mdenesfe/wax/internal/store"
)

// maxInstagramText is the longest text a message may have, in characters.
const maxInstagramText = 1000

// signInStream is how long one response streams a sign-in window; the
// interface then asks again. It stays below the server's write timeout.
const signInStream = 4 * time.Minute

type instagramSignInJSON struct {
	ID     string `json:"id"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// instagramSignInEvent is one line of a sign-in's stream: a picture of the
// window, or its result.
type instagramSignInEvent struct {
	JPEG   []byte                  `json:"jpeg_base64,omitempty"`
	Result *igmanager.SignInResult `json:"result,omitempty"`
}

type instagramInputRequest struct {
	Events []instagram.Input `json:"events"`
}

type instagramSendRequest struct {
	Text string `json:"text"`
	// ClientID makes the send idempotent: a repeated send with the same id
	// answers the message sent the first time.
	ClientID string `json:"client_id,omitempty"`
}

// instagramHookRequest names where an account's events go: when a sign-in
// starts, or later.
type instagramHookRequest struct {
	Name          string `json:"name"`
	WebhookURL    string `json:"webhook_url"`
	WebhookSecret string `json:"webhook_secret"`
}

func (req instagramHookRequest) validate() error {
	if err := (instanceRequest{WebhookURL: req.WebhookURL}).validate(); err != nil {
		return err
	}
	if len(req.Name) > 64 || strings.ContainsFunc(req.Name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return badRequest("name must have at most 64 characters, without control characters")
	}
	return nil
}

func (req instagramHookRequest) hook() store.InstagramHook {
	return store.InstagramHook{Name: req.Name, URL: req.WebhookURL, Secret: []byte(req.WebhookSecret)}
}

// instagram wraps the handlers of the Instagram routes: without a sign-in
// browser the server does not offer them.
func (s *Server) instagram(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.ig == nil {
			writeError(w, http.StatusNotFound, errors.New("Instagram is not enabled on this server"))
			return
		}
		h(w, r)
	}
}

func (s *Server) failInstagram(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, igmanager.ErrNotFound), errors.Is(err, instagram.ErrExpired):
		writeError(w, http.StatusNotFound, errors.New("not found"))
	case errors.Is(err, igmanager.ErrBusy), errors.Is(err, igmanager.ErrOffline):
		writeError(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, instagram.ErrInput):
		writeError(w, http.StatusBadRequest, err)
	default:
		s.upstream(w, r, err)
	}
}

func (s *Server) listInstagram(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.ig.Accounts(tenantOf(r)))
}

func (s *Server) deleteInstagram(w http.ResponseWriter, r *http.Request) {
	if err := s.ig.Remove(r.Context(), tenantOf(r), r.PathValue("account")); err != nil {
		if !errors.Is(err, igmanager.ErrNotFound) {
			s.fail(w, err)
			return
		}
		s.failInstagram(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listInstagramChats(w http.ResponseWriter, r *http.Request) {
	list, err := s.ig.Chats(tenantOf(r), r.PathValue("account"))
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) listInstagramMessages(w http.ResponseWriter, r *http.Request) {
	list, err := s.ig.Messages(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("chat"))
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// updateInstagram changes where an account's events go. Absent fields keep
// their value; an empty webhook_url turns the webhook off.
func (s *Server) updateInstagram(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		Name          *string `json:"name"`
		WebhookURL    *string `json:"webhook_url"`
		WebhookSecret *string `json:"webhook_secret"`
	}
	if err := decode(r, &patch); err != nil {
		s.fail(w, err)
		return
	}
	tenant, id := tenantOf(r), r.PathValue("account")
	cur, err := s.store.InstagramAccount(r.Context(), tenant, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			err = igmanager.ErrNotFound
		}
		s.failInstagram(w, r, err)
		return
	}
	req := instagramHookRequest{Name: cur.Hook.Name, WebhookURL: cur.Hook.URL, WebhookSecret: string(cur.Hook.Secret)}
	if patch.Name != nil {
		req.Name = *patch.Name
	}
	if patch.WebhookURL != nil {
		req.WebhookURL = *patch.WebhookURL
	}
	if patch.WebhookSecret != nil {
		req.WebhookSecret = *patch.WebhookSecret
	}
	if err := req.validate(); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.ig.SetHook(r.Context(), tenant, id, req.hook()); err != nil {
		s.failInstagram(w, r, err)
		return
	}
	for _, a := range s.ig.Accounts(tenant) {
		if a.ID == id {
			writeJSON(w, http.StatusOK, a)
			return
		}
	}
	s.failInstagram(w, r, igmanager.ErrNotFound)
}

func (s *Server) loadOlderInstagram(w http.ResponseWriter, r *http.Request) {
	if err := s.ig.LoadOlder(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("chat")); err != nil {
		s.failInstagram(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) instagramProfile(w http.ResponseWriter, r *http.Request) {
	p, err := s.ig.Profile(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("user"))
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) instagramUserPicture(w http.ResponseWriter, r *http.Request) {
	f, err := s.ig.UserPicture(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("user"))
	s.serveInstagramFile(w, r, f, err)
}

func (s *Server) instagramChatPicture(w http.ResponseWriter, r *http.Request) {
	f, err := s.ig.ChatPicture(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("chat"))
	s.serveInstagramFile(w, r, f, err)
}

func (s *Server) instagramMedia(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		s.fail(w, badRequest("the media number is not a number"))
		return
	}
	f, err := s.ig.MediaFile(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("chat"), r.PathValue("mid"), n, r.URL.Query().Get("preview") == "true")
	s.serveInstagramFile(w, r, f, err)
}

func (s *Server) instagramSharePicture(w http.ResponseWriter, r *http.Request) {
	f, err := s.ig.SharePicture(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("chat"), r.PathValue("mid"))
	s.serveInstagramFile(w, r, f, err)
}

// serveInstagramFile passes a download on. Only pictures, videos and sound
// are: the interface runs on the same origin, so nothing that a browser
// would execute may come from here.
func (s *Server) serveInstagramFile(w http.ResponseWriter, r *http.Request, f *igmanager.File, err error) {
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	defer f.Close()
	kind, _, err := mime.ParseMediaType(f.ContentType)
	major, _, _ := strings.Cut(kind, "/")
	if err != nil || kind == "image/svg+xml" || major != "image" && major != "video" && major != "audio" {
		s.upstream(w, r, errors.New("instagram file of an unexpected type"))
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = io.Copy(w, f)
}

func (s *Server) sendInstagram(w http.ResponseWriter, r *http.Request) {
	var req instagramSendRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if strings.TrimSpace(req.Text) == "" || utf8.RuneCountInString(req.Text) > maxInstagramText {
		s.fail(w, badRequest("text must have 1 to 1000 characters"))
		return
	}
	if len(req.ClientID) > 128 {
		s.fail(w, badRequest("client_id must have at most 128 characters"))
		return
	}
	m, err := s.ig.Send(r.Context(), tenantOf(r), r.PathValue("account"), r.PathValue("chat"), req.Text, req.ClientID)
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

// startInstagramSignIn opens a window. The body is optional: it names the
// webhook of the account the sign-in adds.
func (s *Server) startInstagramSignIn(w http.ResponseWriter, r *http.Request) {
	var req instagramHookRequest
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			s.fail(w, err)
			return
		}
		if err := req.validate(); err != nil {
			s.fail(w, err)
			return
		}
	}
	si, err := s.ig.StartSignIn(r.Context(), tenantOf(r), req.hook())
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, instagramSignInJSON{ID: si.ID, Width: instagram.SignInWidth, Height: instagram.SignInHeight})
}

// watchInstagramSignIn streams the window as JSON lines until the sign-in
// ends.
func (s *Server) watchInstagramSignIn(w http.ResponseWriter, r *http.Request) {
	si, err := s.ig.SignIn(tenantOf(r), r.PathValue("signin"))
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // proxies must not collect the lines
	out, flush := json.NewEncoder(w), http.NewResponseController(w)
	end := time.NewTimer(signInStream)
	defer end.Stop()
	for {
		jpeg, changed, _ := si.Frame() // a failed window ends the sign-in, see Done
		if jpeg != nil {
			if out.Encode(instagramSignInEvent{JPEG: jpeg}) != nil || flush.Flush() != nil {
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-end.C:
			return
		case <-si.Done():
			res := si.Result()
			_ = out.Encode(instagramSignInEvent{Result: &res})
			return
		case <-changed:
		}
	}
}

// inputInstagramSignIn passes clicks and keys to the window. They include
// the password being typed: never log the body.
func (s *Server) inputInstagramSignIn(w http.ResponseWriter, r *http.Request) {
	si, err := s.ig.SignIn(tenantOf(r), r.PathValue("signin"))
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	var req instagramInputRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if len(req.Events) > 200 {
		s.fail(w, badRequest("too many events"))
		return
	}
	for _, in := range req.Events {
		if err := si.Input(r.Context(), in); err != nil {
			s.failInstagram(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) cancelInstagramSignIn(w http.ResponseWriter, r *http.Request) {
	si, err := s.ig.SignIn(tenantOf(r), r.PathValue("signin"))
	if err != nil {
		s.failInstagram(w, r, err)
		return
	}
	si.Cancel()
	w.WriteHeader(http.StatusNoContent)
}
