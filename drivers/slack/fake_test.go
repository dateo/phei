package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

const (
	botToken = "xoxb-test"
	appToken = "xapp-test"
	alice    = "U_ALICE"
)

type call struct {
	Method string
	Auth   string
	Body   map[string]any
	Form   url.Values
}

// fake is Slack: the Web API methods the plugin calls, and Socket Mode,
// into which a test pushes envelopes as Slack would.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	calls    []call
	messages map[string]slackMessage // by channel/ts
	blocks   map[string]json.RawMessage
	next     int
	conns    []*websocket.Conn
	acks     map[string]json.RawMessage // envelope id → payload ("null" if none)
	opens    int
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, messages: map[string]slackMessage{}, blocks: map[string]json.RawMessage{}, acks: map[string]json.RawMessage{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/socket" {
		f.socket(w, r)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	raw, _ := io.ReadAll(r.Body)
	c := call{Method: method, Auth: r.Header.Get("Authorization")}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &c.Body)
	} else {
		c.Form, _ = url.ParseQuery(string(raw))
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v map[string]any) { v["ok"] = true; _ = json.NewEncoder(w).Encode(v) }
	want := "Bearer " + botToken
	if method == "apps.connections.open" {
		want = "Bearer " + appToken
	}
	if c.Auth != want {
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
		return
	}
	switch method {
	case "apps.connections.open":
		f.mu.Lock()
		f.opens++
		f.mu.Unlock()
		reply(map[string]any{"url": "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/socket"})
	case "chat.postMessage":
		ch, _ := c.Body["channel"].(string)
		if strings.HasPrefix(ch, "U") {
			ch = "D_" + strings.TrimPrefix(ch, "U_")
		}
		f.mu.Lock()
		f.next++
		ts := fmt.Sprintf("1700000000.%06d", f.next)
		f.messages[ch+"/"+ts] = slackMessage{Channel: ch, TS: ts, Text: c.Body["text"].(string), BotID: "B_PHEI"}
		f.blocks[ch+"/"+ts], _ = json.Marshal(c.Body["blocks"])
		f.mu.Unlock()
		reply(map[string]any{"channel": ch, "ts": ts})
	case "chat.update":
		key := c.Body["channel"].(string) + "/" + c.Body["ts"].(string)
		f.mu.Lock()
		m := f.messages[key]
		m.Text = c.Body["text"].(string)
		f.messages[key] = m
		f.blocks[key], _ = json.Marshal(c.Body["blocks"])
		f.mu.Unlock()
		reply(map[string]any{})
	case "conversations.history":
		key := c.Form.Get("channel") + "/" + c.Form.Get("latest")
		f.mu.Lock()
		m, ok := f.messages[key]
		m.Blocks = f.blocks[key]
		f.mu.Unlock()
		if !ok {
			reply(map[string]any{"messages": []any{}})
			return
		}
		reply(map[string]any{"messages": []any{m}})
	default:
		reply(map[string]any{})
	}
}

func (f *fake) socket(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conns = append(f.conns, c)
	f.mu.Unlock()
	_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"hello","num_connections":1}`))
	for {
		_, b, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var ack struct {
			EnvelopeID string          `json:"envelope_id"`
			Payload    json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(b, &ack) == nil && ack.EnvelopeID != "" {
			f.mu.Lock()
			if ack.Payload == nil {
				ack.Payload = json.RawMessage("null")
			}
			f.acks[ack.EnvelopeID] = ack.Payload
			f.mu.Unlock()
		}
	}
}

var envelopes int

// push sends an envelope over the live connection and returns its id.
func (f *fake) push(typ string, payload any) string {
	f.mu.Lock()
	envelopes++
	id := fmt.Sprintf("env-%d", envelopes)
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"envelope_id": id, "type": typ, "payload": payload})
	for _, c := range conns {
		_ = c.Write(context.Background(), websocket.MessageText, b)
	}
	return id
}

func (f *fake) disconnect() {
	f.mu.Lock()
	conns := f.conns
	f.conns = nil
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"disconnect","reason":"refresh_requested"}`))
	}
}

func (f *fake) ack(t *testing.T, id string) json.RawMessage {
	t.Helper()
	var out json.RawMessage
	eventually(t, "ack of "+id, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		out = f.acks[id]
		return out != nil
	})
	return out
}

func (f *fake) requests(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fake) blocksOf(channel, ts string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.blocks[channel+"/"+ts])
}

func (f *fake) connected() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *fake) config(bot string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"bot_token": bot, "app_token": appToken, "api_url": f.srv.URL + "/api"})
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

func (f *fake) listen(d *Driver) <-chan driver.Answer {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f.t.Cleanup(cancel)
	before := f.connected()
	ch, err := d.Answers(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	eventually(f.t, "socket", func() bool { return f.connected() > before })
	return ch
}

// click is a button press (or a select) on the question message.
func click(qid, channel, ts, actionID, value string) map[string]any {
	act := map[string]any{"action_id": actionID, "block_id": blockPrefix + qid, "value": value}
	if actionID == actSelect {
		act = map[string]any{"action_id": actionID, "block_id": blockPrefix + qid, "selected_option": map[string]any{"value": value}}
	}
	return map[string]any{
		"type": "block_actions", "trigger_id": "trig-1", "user": map[string]any{"id": alice},
		"container": map[string]any{"type": "message", "channel_id": channel, "message_ts": ts},
		"actions":   []any{act},
	}
}

// submit is a submitted answer form.
func submit(m meta, values map[string]map[string]any) map[string]any {
	md, _ := json.Marshal(m)
	return map[string]any{
		"type": "view_submission", "user": map[string]any{"id": alice},
		"view": map[string]any{"callback_id": modalID, "private_metadata": string(md), "state": map[string]any{"values": values}},
	}
}

func message(channel, ts, threadTS, user, text string) map[string]any {
	ev := map[string]any{"type": "message", "channel": channel, "channel_type": "im", "user": user, "text": text, "ts": ts}
	if threadTS != "" {
		ev["thread_ts"] = threadTS
	}
	return map[string]any{"type": "event_callback", "event_id": "Ev" + ts, "event": ev}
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
			t.Fatalf("%s lacks %q", s, w)
		}
	}
}
