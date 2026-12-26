// Command ig-probe tries the Instagram client on a real session: it loads the
// inbox, prints counts and then the messages that arrive. IG_COOKIE is the
// Cookie request header of a signed-in instagram.com tab and IG_USER_AGENT
// that browser's user agent. Message texts are only printed with -text, and a
// message is only sent with -to and -send.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	"github.com/mdenesfe/wax/internal/instagram"
)

func main() {
	showText := flag.Bool("text", false, "print names and message texts")
	to := flag.String("to", "", "conversation id to send to")
	send := flag.String("send", "", "text to send to the -to conversation")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *showText, *to, *send); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, showText bool, to, send string) error {
	if (to == "") != (send == "") {
		return errors.New("-to and -send belong together")
	}
	hide := func(s string) string {
		if showText {
			return s
		}
		return fmt.Sprintf("(%d characters)", len([]rune(s)))
	}
	cookies := map[string]string{}
	for part := range strings.SplitSeq(os.Getenv("IG_COOKIE"), ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			cookies[k] = v
		}
	}
	c, err := instagram.New(instagram.Config{
		Cookies:     cookies,
		UserAgent:   os.Getenv("IG_USER_AGENT"),
		Logger:      slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})),
		OnConnected: func() { fmt.Println("realtime: connected") },
		OnMessage: func(m instagram.Message) error {
			fmt.Printf("message: thread=%s type=%s from=%s text=%s\n", m.ThreadID, m.Type, hide(m.Sender.Username), hide(m.Text))
			return nil
		},
	})
	if err != nil {
		return err
	}
	if err := c.Load(ctx); err != nil {
		return err
	}
	fmt.Println("page: loaded, account", hide(c.Username()))
	threads, err := c.Inbox(ctx)
	if err != nil {
		return err
	}
	fmt.Println("inbox:", len(threads), "conversations")
	for _, t := range threads {
		fmt.Printf("  %s group=%t messages=%d title=%s\n", t.ID, t.Group, len(t.Messages), hide(t.Title))
	}
	if send != "" {
		id, err := c.SendText(ctx, to, send, instagram.NewClientID())
		if err != nil {
			return err
		}
		fmt.Println("sent:", id)
	}
	return c.Run(ctx)
}
