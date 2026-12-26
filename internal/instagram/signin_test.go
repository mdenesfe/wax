package instagram

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeBrowser answers the DevTools commands a sign-in window uses.
type fakeBrowser struct {
	mu      sync.Mutex
	calls   []string // methods, with the interesting parameter
	cookies string
}

func (f *fakeBrowser) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != "localhost" {
		http.Error(w, "Host header is specified and is not an IP address or localhost.", http.StatusInternalServerError)
		return
	}
	if r.URL.Path == "/json/version" {
		fmt.Fprint(w, `{"User-Agent":"Browser/1","webSocketDebuggerUrl":"ws://localhost/devtools/browser/x"}`)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	for {
		_, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var m struct {
			ID     int
			Method string
			Params map[string]any
		}
		_ = json.Unmarshal(b, &m)
		result := `{}`
		f.mu.Lock()
		call := m.Method
		for _, k := range []string{"text", "key", "url"} {
			if v, ok := m.Params[k].(string); ok {
				call += " " + k + "=" + v
			}
		}
		f.calls = append(f.calls, call)
		switch m.Method {
		case "Target.createBrowserContext":
			result = `{"browserContextId":"profile"}`
		case "Target.createTarget":
			result = `{"targetId":"tab"}`
		case "Target.attachToTarget":
			result = `{"sessionId":"s1"}`
		case "Storage.getCookies":
			result = `{"cookies":[` + f.cookies + `]}`
		}
		f.mu.Unlock()
		_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":%s}`, m.ID, result))
		if m.Method == "Page.navigate" {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"method":"Page.screencastFrame","sessionId":"s1","params":{"data":"anBlZw==","sessionId":7}}`))
		}
	}
}

func TestSignInWindow(t *testing.T) {
	f := &fakeBrowser{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ctx := t.Context()
	s, err := openSignIn(ctx, strings.TrimPrefix(srv.URL, "http://"), "https://signin.test/")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.UserAgent != "Browser/1" {
		t.Errorf("user agent %q", s.UserAgent)
	}

	deadline := time.After(5 * time.Second)
	for {
		jpeg, changed, err := s.Frame()
		if err != nil {
			t.Fatal(err)
		}
		if string(jpeg) == "jpeg" {
			break
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatal("no picture")
		}
	}

	for _, in := range []Input{{Type: "down", X: 5, Y: 6}, {Type: "text", Text: "ü"}, {Type: "key", Key: "Enter"}} {
		if err := s.Input(ctx, in); err != nil {
			t.Errorf("%+v: %v", in, err)
		}
	}
	for _, in := range []Input{{Type: "key", Key: "F12"}, {Type: "navigate"}} {
		if err := s.Input(ctx, in); !errors.Is(err, ErrInput) {
			t.Errorf("%+v: got %v, want ErrInput", in, err)
		}
	}
	f.mu.Lock()
	calls := strings.Join(f.calls, "\n")
	f.mu.Unlock()
	for _, want := range []string{"Page.navigate url=https://signin.test/", "Input.insertText text=ü", "Input.dispatchKeyEvent text=\r key=Enter"} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call %q in\n%s", want, calls)
		}
	}

	// Cookies set before the sign-in are not a session.
	set := func(list string) { f.mu.Lock(); f.cookies = list; f.mu.Unlock() }
	set(`{"name":"csrftoken","value":"c","domain":".instagram.com"}`)
	if c, err := s.Cookies(ctx); c != nil || err != nil {
		t.Errorf("signed out: %v, %v", c, err)
	}
	set(`{"name":"csrftoken","value":"c","domain":".instagram.com"},{"name":"sessionid","value":"s","domain":".instagram.com"},
		{"name":"ds_user_id","value":"42","domain":".instagram.com"},{"name":"other","value":"x","domain":".notinstagram.com"}`)
	c, err := s.Cookies(ctx)
	if err != nil || len(c) != 3 || c["sessionid"] != "s" {
		t.Errorf("signed in: %v, %v", c, err)
	}

	s.Close()
	if err := s.Input(ctx, Input{Type: "move"}); err == nil {
		t.Error("input accepted after Close")
	}
}
