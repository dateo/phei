package web

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dateo/phei/drivers/webpush"
	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/mcpserver"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/pkg/driver"
)

// A browser subscribes through the API, gets a question pushed, answers it
// from the notification (the answer link's API, as sw.js does), and gets
// the notification replaced.
func TestWebPushSubscribeAskAnswer(t *testing.T) {
	var mu sync.Mutex
	pushes := 0
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pushes++
		mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "vapid t=") || r.Header.Get("Content-Encoding") != "aes128gcm" {
			t.Errorf("push headers: %v", r.Header)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(service.Close)
	count := func() int { mu.Lock(); defer mu.Unlock(); return pushes }

	cfg := &config.Config{
		Secret:   "test",
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{
			{ID: "alice", TokenSHA256: []string{hash("tok-alice")}, Routes: []config.Route{{Driver: "webpush"}}},
			{ID: "bob", TokenSHA256: []string{hash("tok-bob")}},
		},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := New(cfg, host, nil, log)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	push, err := webpush.New(webpush.Options{Dir: t.TempDir(), Client: service.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ws.SetWebPush(push)
	if err := host.Register(context.Background(), push); err != nil {
		t.Fatal(err)
	}
	m := mcpserver.New(b, "test", "", nil).MCP()
	ts := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return m }))
	t.Cleanup(ts.Close)
	cfg.PublicURL = ts.URL

	call := func(token, method, path string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			j, _ := json.Marshal(body)
			rd = bytes.NewReader(j)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rd)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	resp, err := http.Get(ts.URL + "/sw.js")
	if err != nil || resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("sw.js: %v %v", resp, err)
	}
	resp.Body.Close()

	code, info := call("tok-alice", "GET", "/api/webpush", nil)
	if code != 200 || info["publicKey"] == "" || info["routed"] != true {
		t.Fatalf("info: %d %v", code, info)
	}
	if _, bobInfo := call("tok-bob", "GET", "/api/webpush", nil); bobInfo["routed"] != false {
		t.Fatalf("bob: %v", bobInfo)
	}

	key, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	sub := map[string]any{
		"endpoint": service.URL + "/push/1",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(auth),
		},
		"name": "Firefox on Linux",
	}
	if code, out := call("tok-alice", "POST", "/api/webpush/subscriptions", sub); code != 200 || out["name"] != "Firefox on Linux" {
		t.Fatalf("subscribe: %d %v", code, out)
	}
	if code, _ := call("tok-alice", "POST", "/api/webpush/subscriptions", map[string]any{"endpoint": "http://x"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad subscription: %d", code)
	}
	if code, out := call("tok-alice", "POST", "/api/webpush/test", nil); code != 200 || out["sent"] != float64(1) {
		t.Fatalf("test: %d %v", code, out)
	}

	if _, err := b.OpenSession("s1", "alice", "claude"); err != nil {
		t.Fatal(err)
	}
	q, err := b.Ask(context.Background(), "s1", broker.AskRequest{Prompt: "Deploy?", Kind: driver.KindConfirm})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return count() == 2 })

	// What sw.js posts to on "Yes".
	link := ws.Link(q.ID, "alice", q.Expires)
	answer := strings.Replace(strings.TrimPrefix(link, ts.URL), "/q/"+q.ID, "/api/link/"+q.ID+"/answer", 1)
	if code, out := call("", "POST", answer, map[string]any{"value": true}); code != 200 || out["status"] != "answered" {
		t.Fatalf("answer: %d %v", code, out)
	}
	waitFor(t, func() bool { return count() == 3 }) // the close

	subs := push.Subscriptions("alice")
	if code, _ := call("tok-bob", "DELETE", "/api/webpush/subscriptions/"+subs[0].ID, nil); code != http.StatusNotFound {
		t.Fatalf("bob removed alice's browser: %d", code)
	}
	if code, _ := call("tok-alice", "DELETE", "/api/webpush/subscriptions/"+subs[0].ID, nil); code != http.StatusNoContent {
		t.Fatalf("unsubscribe: %d", code)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
