package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Size of the sign-in window in CSS pixels, the unit of Input coordinates.
const (
	SignInWidth  = 420
	SignInHeight = 720
)

// SignIn is a browser window on Instagram's own sign-in page. The person
// signing in sees its picture and sends clicks and keys; wax only takes the
// session's cookies once Instagram has set them. Each window has its own
// browser profile, which is discarded when the window closes.
type SignIn struct {
	UserAgent string

	conn    *websocket.Conn
	cancel  context.CancelFunc
	context string // browser profile
	page    string // DevTools session of the tab

	mu      sync.Mutex
	nextID  int
	waiting map[int]chan cdpMessage
	err     error
	frame   []byte
	changed chan struct{} // closed when frame or err changes
}

type cdpMessage struct {
	ID        int             `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Input is something the person did in the sign-in window.
type Input struct {
	Type string  `json:"type"` // move, down, up, wheel, text or key
	X    float64 `json:"x,omitempty"`
	Y    float64 `json:"y,omitempty"`
	DY   float64 `json:"dy,omitempty"`   // wheel
	Text string  `json:"text,omitempty"` // text
	Key  string  `json:"key,omitempty"`  // key: one of inputKeys
}

// inputKeys are the keys that do something other than type a character,
// with their Windows virtual key codes.
var inputKeys = map[string]int{
	"Backspace": 8, "Tab": 9, "Enter": 13, "Escape": 27, "End": 35, "Home": 36,
	"ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39, "ArrowDown": 40, "Delete": 46,
}

// ErrInput reports an Input that is not valid.
var ErrInput = errors.New("instagram: invalid input")

// OpenSignIn opens a sign-in window in the browser whose DevTools port is at
// address (host:port). The window lives until Close or the end of ctx.
func OpenSignIn(ctx context.Context, address string) (*SignIn, error) {
	// The front page has the same form. The login page's own address answers
	// some servers with 429 while the front page still opens.
	return openSignIn(ctx, address, "https://www.instagram.com/")
}

func openSignIn(ctx context.Context, address, pageURL string) (*SignIn, error) {
	openCtx, done := context.WithTimeout(ctx, 20*time.Second)
	defer done()
	req, err := http.NewRequestWithContext(openCtx, http.MethodGet, "http://"+address+"/json/version", nil)
	if err != nil {
		return nil, err
	}
	// Chromium answers only to the names of its own machine.
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("instagram: sign-in browser: %w", err)
	}
	defer resp.Body.Close()
	var version struct {
		UserAgent string `json:"User-Agent"`
		URL       string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&version); err != nil {
		return nil, fmt.Errorf("instagram: sign-in browser: %w", err)
	}
	u, err := url.Parse(version.URL)
	if err != nil {
		return nil, fmt.Errorf("instagram: sign-in browser: %w", err)
	}
	conn, _, err := websocket.Dial(openCtx, "ws://"+address+u.Path, &websocket.DialOptions{Host: "localhost"})
	if err != nil {
		return nil, fmt.Errorf("instagram: sign-in browser: %w", err)
	}
	conn.SetReadLimit(16 << 20)

	runCtx, cancel := context.WithCancel(ctx)
	s := &SignIn{UserAgent: version.UserAgent, conn: conn, cancel: cancel,
		waiting: map[int]chan cdpMessage{}, changed: make(chan struct{})}
	go s.read(runCtx)
	if err := s.open(openCtx, pageURL); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *SignIn) open(ctx context.Context, pageURL string) error {
	var profile struct {
		ID string `json:"browserContextId"`
	}
	// The profile goes away with this connection.
	if err := s.call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &profile); err != nil {
		return err
	}
	s.context = profile.ID
	var target struct {
		ID string `json:"targetId"`
	}
	if err := s.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": s.context}, &target); err != nil {
		return err
	}
	var attached struct {
		ID string `json:"sessionId"`
	}
	if err := s.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target.ID, "flatten": true}, &attached); err != nil {
		return err
	}
	s.page = attached.ID
	for _, c := range []struct {
		method string
		params map[string]any
	}{
		{"Page.enable", nil},
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": SignInWidth, "height": SignInHeight, "deviceScaleFactor": 2, "mobile": false}},
		{"Emulation.setScrollbarsHidden", map[string]any{"hidden": true}},
		{"Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}},
		{"Page.startScreencast", map[string]any{"format": "jpeg", "quality": 75}},
		{"Page.navigate", map[string]any{"url": pageURL}},
	} {
		if err := s.call(ctx, s.page, c.method, c.params, nil); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the window and discards its profile.
func (s *SignIn) Close() {
	s.cancel()
	s.conn.CloseNow()
}

func (s *SignIn) read(ctx context.Context) {
	for {
		_, b, err := s.conn.Read(ctx)
		if err != nil {
			s.fail(fmt.Errorf("instagram: sign-in browser: %w", err))
			return
		}
		var m cdpMessage
		if err := json.Unmarshal(b, &m); err != nil {
			s.fail(fmt.Errorf("instagram: sign-in browser: %w", err))
			return
		}
		switch {
		case m.ID != 0:
			s.mu.Lock()
			ch := s.waiting[m.ID]
			delete(s.waiting, m.ID)
			s.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		case m.Method == "Page.screencastFrame":
			var f struct {
				Data      []byte `json:"data"`
				SessionID int    `json:"sessionId"`
			}
			if json.Unmarshal(m.Params, &f) != nil {
				continue
			}
			s.mu.Lock()
			s.frame = f.Data
			s.wake()
			s.mu.Unlock()
			// The next frame comes after this one is acknowledged.
			if _, err := s.send(ctx, m.SessionID, "Page.screencastFrameAck", map[string]any{"sessionId": f.SessionID}); err != nil {
				s.fail(err)
				return
			}
		}
	}
}

// wake tells Frame callers to look again; s.mu is held.
func (s *SignIn) wake() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *SignIn) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return
	}
	s.err = err
	for id, ch := range s.waiting {
		delete(s.waiting, id)
		close(ch)
	}
	s.wake()
}

// send writes a command; the answer arrives on the returned channel, which
// is closed instead if the connection ends.
func (s *SignIn) send(ctx context.Context, session, method string, params any) (<-chan cdpMessage, error) {
	ch := make(chan cdpMessage, 1)
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return nil, s.err
	}
	s.nextID++
	m := struct {
		ID        int    `json:"id"`
		Method    string `json:"method"`
		Params    any    `json:"params,omitempty"`
		SessionID string `json:"sessionId,omitempty"`
	}{s.nextID, method, params, session}
	s.waiting[m.ID] = ch
	s.mu.Unlock()
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if err := s.conn.Write(ctx, websocket.MessageText, b); err != nil {
		return nil, fmt.Errorf("instagram: sign-in browser: %w", err)
	}
	return ch, nil
}

func (s *SignIn) call(ctx context.Context, session, method string, params map[string]any, out any) error {
	if params == nil {
		params = map[string]any{}
	}
	ch, err := s.send(ctx, session, method, params)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case m, ok := <-ch:
		if !ok {
			return s.err
		}
		if m.Error != nil {
			return fmt.Errorf("instagram: sign-in browser: %s: %s", method, m.Error.Message)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(m.Result, out)
	}
}

// Frame returns the window's current picture (JPEG, nil before the first
// one) and a channel that is closed when there is a newer one.
func (s *SignIn) Frame() (jpeg []byte, changed <-chan struct{}, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame, s.changed, s.err
}

// Input passes a click, scroll or key press to the page.
func (s *SignIn) Input(ctx context.Context, in Input) error {
	mouse := func(kind string, extra map[string]any) error {
		p := map[string]any{"type": kind, "x": in.X, "y": in.Y}
		for k, v := range extra {
			p[k] = v
		}
		return s.call(ctx, s.page, "Input.dispatchMouseEvent", p, nil)
	}
	switch in.Type {
	case "move":
		return mouse("mouseMoved", nil)
	case "down":
		return mouse("mousePressed", map[string]any{"button": "left", "clickCount": 1})
	case "up":
		return mouse("mouseReleased", map[string]any{"button": "left", "clickCount": 1})
	case "wheel":
		return mouse("mouseWheel", map[string]any{"deltaX": 0, "deltaY": in.DY})
	case "text":
		return s.call(ctx, s.page, "Input.insertText", map[string]any{"text": in.Text}, nil)
	case "key":
		code, ok := inputKeys[in.Key]
		if !ok {
			return fmt.Errorf("%w: unknown key", ErrInput)
		}
		p := map[string]any{"type": "keyDown", "key": in.Key, "code": in.Key, "windowsVirtualKeyCode": code}
		if in.Key == "Enter" {
			p["text"] = "\r" // submits forms
		}
		if err := s.call(ctx, s.page, "Input.dispatchKeyEvent", p, nil); err != nil {
			return err
		}
		return s.call(ctx, s.page, "Input.dispatchKeyEvent",
			map[string]any{"type": "keyUp", "key": in.Key, "code": in.Key, "windowsVirtualKeyCode": code}, nil)
	}
	return fmt.Errorf("%w: unknown type", ErrInput)
}

// Cookies returns the session's cookies, or nil while nobody is signed in.
func (s *SignIn) Cookies(ctx context.Context) (map[string]string, error) {
	var jar struct {
		Cookies []struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Domain string `json:"domain"`
		} `json:"cookies"`
	}
	if err := s.call(ctx, "", "Storage.getCookies", map[string]any{"browserContextId": s.context}, &jar); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range jar.Cookies {
		if d := strings.TrimPrefix(c.Domain, "."); d == "instagram.com" || strings.HasSuffix(d, ".instagram.com") {
			out[c.Name] = c.Value
		}
	}
	for _, name := range sessionCookies {
		if out[name] == "" {
			return nil, nil
		}
	}
	return out, nil
}
