package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/coder/websocket"
)

// envelope is what Socket Mode delivers. Each one with an id must be
// acknowledged within three seconds, for interactions possibly with a
// response payload.
type envelope struct {
	EnvelopeID string          `json:"envelope_id"`
	Type       string          `json:"type"`
	Payload    json.RawMessage `json:"payload"`
	Reason     string          `json:"reason,omitempty"`
}

// ackFunc acknowledges an envelope; payload may be nil.
type ackFunc func(payload any) error

// errSocketAuth means Slack refused the app token.
var errSocketAuth = errors.New("slack refused the app token")

// socketRun holds one Socket Mode connection until it fails, Slack asks to
// reconnect, or ctx ends.
func socketRun(ctx context.Context, a *api, ping time.Duration, ready func(), handle func(envelope, ackFunc)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	u, err := a.connect(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", errSocketAuth, err)
	}
	conn, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)

	// Slack sends nothing while nothing happens: ping to notice a dead link.
	go func() {
		t := time.NewTicker(ping)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, ping)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()

	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		var env envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		switch env.Type {
		case "hello":
			ready()
			continue
		case "disconnect":
			return fmt.Errorf("slack asked to reconnect (%s)", env.Reason)
		}
		if env.EnvelopeID == "" {
			continue
		}
		id := env.EnvelopeID
		ack := func(payload any) error {
			m := map[string]any{"envelope_id": id}
			if payload != nil {
				m["payload"] = payload
			}
			b, _ := json.Marshal(m)
			wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer wcancel()
			return conn.Write(wctx, websocket.MessageText, b)
		}
		handle(env, ack)
	}
}
