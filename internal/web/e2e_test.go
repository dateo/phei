package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

func hash(tok string) string {
	s := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(s[:])
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// start runs a whole phei (minus the CLI) on an httptest server.
func start(t *testing.T) (*httptest.Server, *Server) {
	t.Helper()
	cfg := &config.Config{
		Secret:   "test",
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{
			{ID: "alice", TokenSHA256: []string{hash("tok-alice")}, Routes: []config.Route{{Driver: "inbox"}}},
			{ID: "bob", TokenSHA256: []string{hash("tok-bob")}, Routes: []config.Route{{Driver: "inbox"}}},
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
	if err := host.Register(context.Background(), drivers.Inbox{}); err != nil {
		t.Fatal(err)
	}
	m := mcpserver.New(b, "test", "", nil).MCP()
	ts := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return m }))
	t.Cleanup(ts.Close)
	cfg.PublicURL = ts.URL
	return ts, ws
}

func connect(t *testing.T, url, token, agent string) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: agent, Version: "1"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) map[string]any {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("%s: %v", tool, res.Content[0].(*mcp.TextContent).Text)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func api(t *testing.T, method, url, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rd)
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

func TestTwoUsersManySessions(t *testing.T) {
	ts, ws := start(t)
	alice1 := connect(t, ts.URL, "tok-alice", "claude-code")
	alice2 := connect(t, ts.URL, "tok-alice", "cursor")
	bob := connect(t, ts.URL, "tok-bob", "codex")

	run := call(t, alice1, "notify_start", map[string]any{"title": "upgrade cluster"})
	call(t, alice1, "notify_progress", map[string]any{"run_id": run["run_id"], "message": "node 1 drained", "percent": 30})
	call(t, bob, "notify_start", map[string]any{"title": "write report"})

	q := call(t, alice2, "ask_user", map[string]any{
		"prompt": "Reboot node 2 now?", "kind": "confirm", "wait_seconds": 0,
	})
	if q["status"] != "pending" {
		t.Fatalf("ask: %v", q)
	}
	id := q["question_id"].(string)

	// bob's agent cannot see alice's question, bob cannot answer it.
	res, _ := bob.CallTool(context.Background(), &mcp.CallToolParams{Name: "await_answer", Arguments: map[string]any{"question_id": id, "wait_seconds": 0}})
	if !res.IsError {
		t.Fatal("bob awaited alice's question")
	}
	if code, _ := api(t, "POST", ts.URL+"/api/questions/"+id+"/answer", "tok-bob", map[string]any{"value": true}); code != 404 {
		t.Fatalf("bob answering: %d", code)
	}

	// alice's inbox has her question and her run, bob's has only his run.
	code, inbox := api(t, "GET", ts.URL+"/api/inbox", "tok-alice", nil)
	if code != 200 || len(inbox["questions"].([]any)) != 1 || len(inbox["runs"].([]any)) != 1 {
		t.Fatalf("alice inbox %d %v", code, inbox)
	}
	_, inbox = api(t, "GET", ts.URL+"/api/inbox", "tok-bob", nil)
	if len(inbox["questions"].([]any)) != 0 || len(inbox["runs"].([]any)) != 1 {
		t.Fatalf("bob inbox %v", inbox)
	}

	// alice answers through a signed link; any of her sessions can await it.
	link := ws.Link(id, "alice", time.Now().Add(time.Hour))
	apiURL := strings.Replace(link, "/q/", "/api/link/", 1)
	apiURL = strings.Replace(apiURL, "?", "/answer?", 1)
	if code, out := api(t, "POST", apiURL, "", map[string]any{"value": true}); code != 200 {
		t.Fatalf("link answer %d %v", code, out)
	}
	tampered := strings.Replace(apiURL, "p=alice", "p=bob", 1)
	if code, _ := api(t, "POST", tampered, "", map[string]any{"value": false}); code != 403 {
		t.Fatalf("tampered link: %d", code)
	}
	got := call(t, alice1, "await_answer", map[string]any{"question_id": id, "wait_seconds": 1})
	if got["status"] != "answered" || got["answer"] != true || got["via"] != "link" {
		t.Fatalf("await: %v", got)
	}
}

func TestUnauthenticatedMCPIsRefused(t *testing.T) {
	ts, _ := start(t)
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("got %d", resp.StatusCode)
	}
}
