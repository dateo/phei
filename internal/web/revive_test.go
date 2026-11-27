package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/store"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// instance is one life of phei over a state file, as `phei serve` builds
// it; revive says whether sessions are revived.
func instance(t *testing.T, st *store.Bolt, revive bool) http.Handler {
	t.Helper()
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond, RunGrace: time.Hour},
		Users: []config.User{
			{ID: "alice", TokenSHA256: []string{hash("tok-alice")}, Routes: []config.Route{{Driver: "inbox"}}},
			{ID: "bob", TokenSHA256: []string{hash("tok-bob")}, Routes: []config.Route{{Driver: "inbox"}}},
		}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := New(cfg, host, nil, log)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	if err := b.Restore(st); err != nil {
		t.Fatal(err)
	}
	_ = host.Register(context.Background(), drivers.Inbox{})
	m := mcpserver.New(b, "test", "", nil)
	if revive {
		ws.SetMCPWrap(func(h http.Handler) http.Handler { return m.Revive(h, st) })
	}
	return ws.Handler(m.HTTPFactory())
}

// restartable serves one phei after another at the same URL.
func restartable(t *testing.T) (*httptest.Server, func(http.Handler)) {
	var current atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func(h http.Handler) { current.Store(h) }
}

func openStore(t *testing.T) *store.Bolt {
	st, err := store.Open(filepath.Join(t.TempDir(), "phei.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestAgentsKeepTheirSessionAcrossARestart(t *testing.T) {
	st := openStore(t)
	srv, serve := restartable(t)
	serve(instance(t, st, true))

	agent := connect(t, srv.URL, "tok-alice", "claude-code")
	sid := agent.ID()
	run := call(t, agent, "notify_start", map[string]any{"title": "long job"})
	// A real phei flushes its state on shutdown; here, wait for the writer.
	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, _, _ := st.Load()
		if len(runs) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run never reached the state file")
		}
		time.Sleep(10 * time.Millisecond)
	}

	serve(instance(t, st, true)) // phei restarts

	got := call(t, agent, "notify_progress", map[string]any{"run_id": run["run_id"], "message": "still going", "percent": 50})
	if got["status"] != "active" || got["percent"] != float64(50) {
		t.Fatalf("after the restart: %v", got)
	}
	if agent.ID() != sid {
		t.Fatalf("session changed from %s to %s", sid, agent.ID())
	}
	// And again, with the revived session now live.
	if q := call(t, agent, "ask_user", map[string]any{"prompt": "ok?", "kind": "confirm", "wait_seconds": 0}); q["status"] != "pending" {
		t.Fatalf("ask: %v", q)
	}
}

func TestWithoutRevivalTheSessionIsLost(t *testing.T) {
	st := openStore(t)
	srv, serve := restartable(t)
	serve(instance(t, st, false))
	agent := connect(t, srv.URL, "tok-alice", "claude-code")
	call(t, agent, "notify_start", map[string]any{"title": "x"})
	serve(instance(t, st, false))
	_, err := agent.CallTool(context.Background(), &mcp.CallToolParams{Name: "notify_start", Arguments: map[string]any{"title": "y"}})
	if !errors.Is(err, mcp.ErrSessionMissing) {
		t.Fatalf("expected the session to be gone, got %v", err)
	}
}

func TestOnlyItsUserRevivesASession(t *testing.T) {
	st := openStore(t)
	srv, serve := restartable(t)
	serve(instance(t, st, true))
	agent := connect(t, srv.URL, "tok-alice", "claude-code")
	sid := agent.ID()
	serve(instance(t, st, true))

	// bob presents alice's session id after the restart.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer tok-bob")
	req.Header.Set("Mcp-Session-Id", sid)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob got %d", resp.StatusCode)
	}
	// alice's agent still gets it back.
	if got := call(t, agent, "check_messages", map[string]any{}); got["note"] != "Nothing from the human." {
		t.Fatalf("alice: %v", got)
	}
}

func TestEndedSessionsStayEnded(t *testing.T) {
	st := openStore(t)
	srv, serve := restartable(t)
	serve(instance(t, st, true))
	agent := connect(t, srv.URL, "tok-alice", "claude-code")
	sid := agent.ID()
	if _, ok, _ := st.GetSession(sid); !ok {
		t.Fatal("session not recorded")
	}
	agent.Close() // DELETE
	if _, ok, _ := st.GetSession(sid); ok {
		t.Fatal("a closed session is still revivable")
	}
}
