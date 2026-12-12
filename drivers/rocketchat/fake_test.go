package rocketchat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dateo/phei/pkg/driver"
)

const (
	botID    = "bot-1"
	botToken = "pat-1"
)

type call struct {
	Path string
	Auth string
	Body map[string]any
}

// fake is a Rocket.Chat server: the REST calls the plugin makes, and the
// realtime API, into which a test pushes messages as if people wrote them.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	calls    []call
	messages map[string]rcMessage // sent by the bot, by id
	next     int
	conns    []*websocket.Conn
	logins   int
	subs     int
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, messages: map[string]rcMessage{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/websocket" {
		f.realtime(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.calls = append(f.calls, call{r.URL.Path, r.Header.Get("X-User-Id") + "/" + r.Header.Get("X-Auth-Token"), body})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("X-Auth-Token") != botToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"success":false,"error":"You must be logged in"}`)
		return
	}
	switch r.URL.Path {
	case "/api/v1/dm.create":
		fmt.Fprintf(w, `{"room":{"_id":"dm-%s","rid":"dm-%s","t":"d"},"success":true}`, body["username"], body["username"])
	case "/api/v1/users.info":
		id := r.URL.Query().Get("userId")
		name, ok := strings.CutSuffix(id, "-id")
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"success":false,"error":"User not found."}`)
			return
		}
		fmt.Fprintf(w, `{"user":{"_id":%q,"username":%q},"success":true}`, id, name)
	case "/api/v1/chat.sendMessage":
		m := body["message"].(map[string]any)
		f.mu.Lock()
		f.next++
		id := fmt.Sprintf("m%d", f.next)
		tmid, _ := m["tmid"].(string)
		f.messages[id] = rcMessage{ID: id, RID: m["rid"].(string), Msg: m["msg"].(string), TMID: tmid, U: rcUser{ID: botID, Username: "phei"}}
		f.mu.Unlock()
		fmt.Fprintf(w, `{"message":{"_id":%q},"success":true}`, id)
	case "/api/v1/chat.update":
		f.mu.Lock()
		m := f.messages[body["msgId"].(string)]
		m.Msg = body["text"].(string)
		f.messages[m.ID] = m
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"success":true}`)
	case "/api/v1/chat.react":
		_, _ = io.WriteString(w, `{"success":true}`)
	case "/api/v1/chat.getMessage":
		f.mu.Lock()
		m, ok := f.messages[r.URL.Query().Get("msgId")]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"success":false,"error":"not found"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"message": m, "success": true})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// realtime speaks enough DDP: connect, login with a resume token, the
// message subscription, pings.
func (f *fake) realtime(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx := r.Context()
	write := func(v any) {
		b, _ := json.Marshal(v)
		_ = c.Write(ctx, websocket.MessageText, b)
	}
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m ddp
		_ = json.Unmarshal(b, &m)
		switch {
		case m.Msg == "connect":
			write(map[string]any{"msg": "connected", "session": "s"})
		case m.Msg == "method" && m.Method == "login":
			tok, _ := m.Params[0].(map[string]any)["resume"].(string)
			if tok != botToken {
				write(map[string]any{"msg": "result", "id": m.ID, "error": map[string]any{"error": 403, "reason": "You've been logged out by the server"}})
				continue
			}
			f.mu.Lock()
			f.logins++
			f.mu.Unlock()
			write(map[string]any{"msg": "result", "id": m.ID, "result": map[string]any{"id": botID}})
		case m.Msg == "sub" && m.Name == "stream-room-messages" && m.Params[0] == "__my_messages__":
			f.mu.Lock()
			f.subs++
			f.conns = append(f.conns, c)
			f.mu.Unlock()
			write(map[string]any{"msg": "ready", "subs": []string{m.ID}})
		case m.Msg == "ping":
			write(map[string]any{"msg": "pong"})
		}
	}
}

// push delivers a message to every subscribed connection, as Rocket.Chat
// does when someone writes in a room the bot is in.
func (f *fake) push(m rcMessage) {
	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"msg": "changed", "collection": "stream-room-messages", "id": "id",
		"fields": map[string]any{"eventName": "__my_messages__", "args": []any{m}}})
	for _, c := range conns {
		_ = c.Write(context.Background(), websocket.MessageText, b)
	}
}

// drop closes every realtime connection, as a restarting server would.
func (f *fake) drop() {
	f.mu.Lock()
	conns := f.conns
	f.conns = nil
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

func (f *fake) subscribed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subs
}

func (f *fake) requests(path string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fake) text(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messages[id].Msg
}

func (f *fake) config(token string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"server_url": f.srv.URL, "user_id": botID, "token": token})
	return b
}

func (f *fake) driver() *Driver {
	f.t.Helper()
	d := &Driver{HTTP: f.srv.Client(), Backoff: 20 * time.Millisecond}
	if err := d.Configure(context.Background(), f.config(botToken)); err != nil {
		f.t.Fatal(err)
	}
	return d
}

// listen starts the answer stream and waits for the subscription.
func (f *fake) listen(d *Driver) <-chan driver.Answer {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f.t.Cleanup(cancel)
	before := f.subscribed()
	ch, err := d.Answers(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	eventually(f.t, "subscription", func() bool { return f.subscribed() > before })
	return ch
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in time", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func receive(t *testing.T, ch <-chan driver.Answer) driver.Answer {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	return driver.Answer{}
}

func none(t *testing.T, ch <-chan driver.Answer) {
	t.Helper()
	select {
	case a := <-ch:
		t.Fatalf("unexpected answer %+v", a)
	case <-time.After(150 * time.Millisecond):
	}
}

func contains(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Fatalf("%q lacks %q", s, w)
		}
	}
}
