package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	pingInterval = 10 * time.Second
	pongTimeout  = 30 * time.Second
	openTimeout  = 10 * time.Second
	writeTimeout = 20 * time.Second
	readLimit    = 32 << 20
)

// statusUnauthorized is the close code of a connection whose session cookie
// was not accepted.
const statusUnauthorized websocket.StatusCode = 4003

var (
	errStreamEnded = errors.New("instagram: gateway ended the stream")
	errDrain       = errors.New("instagram: gateway asked to reconnect")
	errPongTimeout = errors.New("instagram: gateway stopped answering")
)

// serveStream dials url, opens one stream with the first payload init, and
// passes every payload received to handle until the connection ends. A
// payload is acknowledged only after handle returned without an error: what
// was not acknowledged is sent again after a reconnect. handle runs on the
// reading goroutine and must return well within pongTimeout.
func serveStream(ctx context.Context, url string, header http.Header, init []byte, handle func([]byte) error) error {
	dialCtx, cancelDial := context.WithTimeout(ctx, openTimeout)
	defer cancelDial()
	conn, resp, err := websocket.Dial(dialCtx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return fmt.Errorf("%w: gateway status %d", ErrLoggedOut, resp.StatusCode)
		}
		return fmt.Errorf("instagram: dial gateway: %w", err)
	}
	conn.SetReadLimit(readLimit)
	defer conn.CloseNow()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	const stream = 0
	write := func(frames ...frame) error {
		var b []byte
		for _, f := range frames {
			var err error
			if b, err = f.appendTo(b); err != nil {
				return err
			}
		}
		wctx, done := context.WithTimeout(ctx, writeTimeout)
		defer done()
		return conn.Write(wctx, websocket.MessageBinary, b)
	}

	var lastSeen atomic.Int64
	lastSeen.Store(time.Now().UnixNano())
	pingDone := make(chan struct{})
	defer func() { cancel(nil); <-pingDone }()
	go func() {
		defer close(pingDone)
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if time.Since(time.Unix(0, lastSeen.Load())) > pongTimeout {
				cancel(errPongTimeout)
				return
			}
			if err := write(frame{typ: framePing}); err != nil {
				cancel(fmt.Errorf("instagram: ping: %w", err))
				return
			}
		}
	}()

	if err := write(
		frame{typ: frameOpen, stream: stream},
		frame{typ: frameData, stream: stream, wantAck: true, body: init},
	); err != nil {
		return fmt.Errorf("instagram: open stream: %w", err)
	}
	openTimer := time.AfterFunc(openTimeout, func() {
		cancel(errors.New("instagram: gateway did not open the stream"))
	})
	defer openTimer.Stop()

	for {
		typ, msg, err := conn.Read(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			if websocket.CloseStatus(err) == statusUnauthorized {
				return fmt.Errorf("%w: gateway closed the connection", ErrLoggedOut)
			}
			return fmt.Errorf("instagram: read gateway: %w", err)
		}
		lastSeen.Store(time.Now().UnixNano())
		if typ != websocket.MessageBinary {
			continue
		}
		for len(msg) > 0 {
			var f frame
			if f, msg, err = parseFrame(msg); err != nil {
				// Skipping it could lose a message; a reconnect replays it.
				return err
			}
			switch f.typ {
			case framePing:
				err = write(frame{typ: framePong})
			case frameOpen:
				if err = checkOpened(f.body); err == nil {
					openTimer.Stop()
				}
			case frameData, frameDataExtended:
				if f.stream != stream {
					break
				}
				if err = handle(f.body); err == nil && f.wantAck {
					err = write(frame{typ: frameAck, stream: f.stream, ackID: f.ackID})
				}
			case frameEnd, frameEndReason:
				if f.stream == stream {
					err = fmt.Errorf("%w (reason %d)", errStreamEnded, f.reason)
				}
			case frameDrain:
				err = fmt.Errorf("%w (reason %d)", errDrain, f.reason)
			}
			if err != nil {
				return err
			}
		}
	}
}

// checkOpened reads the gateway's answer to an open frame.
func checkOpened(params []byte) error {
	var answer struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(params, &answer); err != nil {
		return fmt.Errorf("instagram: stream answer: %w", err)
	}
	if answer.Code != http.StatusOK {
		return fmt.Errorf("instagram: gateway refused the stream with code %d", answer.Code)
	}
	return nil
}
