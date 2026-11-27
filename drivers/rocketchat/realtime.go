package rocketchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// realtime follows the bot's messages over Rocket.Chat's realtime API
// (DDP over a WebSocket): it logs in with the bot's token and subscribes to
// the messages of every room the bot is in.
type realtime struct {
	url   string // ws(s)://host/websocket
	token string
	// idle is how long the connection may be silent before it is
	// considered dead; the server pings well within it.
	idle time.Duration
}

// errLogin is a refused login: retrying will not help until the config
// changes.
var errLogin = errors.New("rocket.chat refused the login")

func wsURL(server string) string {
	switch {
	case strings.HasPrefix(server, "https://"):
		server = "wss://" + strings.TrimPrefix(server, "https://")
	case strings.HasPrefix(server, "http://"):
		server = "ws://" + strings.TrimPrefix(server, "http://")
	}
	return strings.TrimSuffix(server, "/") + "/websocket"
}

type ddp struct {
	Msg        string          `json:"msg"`
	ID         string          `json:"id,omitempty"`
	Method     string          `json:"method,omitempty"`
	Name       string          `json:"name,omitempty"`
	Params     []any           `json:"params,omitempty"`
	Version    string          `json:"version,omitempty"`
	Support    []string        `json:"support,omitempty"`
	Collection string          `json:"collection,omitempty"`
	Fields     json.RawMessage `json:"fields,omitempty"`
	Error      json.RawMessage `json:"error,omitempty"`
	Subs       []string        `json:"subs,omitempty"`
}

// run holds one connection until it fails or ctx ends, calling ready once
// subscribed and onMessage for every message.
func (rt *realtime) run(ctx context.Context, ready func(), onMessage func(rcMessage)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, rt.url, nil)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)

	send := func(m ddp) error {
		b, _ := json.Marshal(m)
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	read := func() (ddp, error) {
		rctx, rcancel := context.WithTimeout(ctx, rt.idle)
		defer rcancel()
		_, b, err := conn.Read(rctx)
		if err != nil {
			return ddp{}, err
		}
		var m ddp
		if err := json.Unmarshal(b, &m); err != nil {
			return ddp{}, fmt.Errorf("realtime: %w", err)
		}
		return m, nil
	}

	if err := send(ddp{Msg: "connect", Version: "1", Support: []string{"1"}}); err != nil {
		return err
	}
	if err := send(ddp{Msg: "method", Method: "login", ID: "login", Params: []any{map[string]string{"resume": rt.token}}}); err != nil {
		return err
	}
	if err := send(ddp{Msg: "sub", ID: "messages", Name: "stream-room-messages", Params: []any{"__my_messages__", false}}); err != nil {
		return err
	}
	// Ping now and then, so a dead connection shows.
	go func() {
		t := time.NewTicker(rt.idle / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = send(ddp{Msg: "ping"})
			}
		}
	}()

	for {
		m, err := read()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		switch m.Msg {
		case "ping":
			if err := send(ddp{Msg: "pong", ID: m.ID}); err != nil {
				return err
			}
		case "result":
			if m.ID == "login" && len(m.Error) > 0 {
				return fmt.Errorf("%w: %s", errLogin, m.Error)
			}
		case "ready":
			ready()
		case "nosub":
			return fmt.Errorf("realtime: subscription refused: %s", m.Error)
		case "error":
			return fmt.Errorf("realtime: %s", m.Error)
		case "changed":
			if m.Collection != "stream-room-messages" {
				continue
			}
			var f struct {
				Args []json.RawMessage `json:"args"`
			}
			if json.Unmarshal(m.Fields, &f) != nil || len(f.Args) == 0 {
				continue
			}
			var msg rcMessage
			if json.Unmarshal(f.Args[0], &msg) == nil {
				onMessage(msg)
			}
		}
	}
}
