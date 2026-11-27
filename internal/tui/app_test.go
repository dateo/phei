package tui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/web"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

func server(t *testing.T) (*httptest.Server, *broker.Broker) {
	t.Helper()
	sum := sha256.Sum256([]byte("tok"))
	cfg := &config.Config{
		Secret:   "test",
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users:    []config.User{{ID: "alice", Name: "Alice", TokenSHA256: []string{hex.EncodeToString(sum[:])}, Routes: []config.Route{{Driver: "inbox"}}}},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	host := plugins.New(cfg, log, func(context.Context, string, driver.Answer) driver.AnswerResult { return driver.AnswerResult{} })
	t.Cleanup(host.Close)
	ws := web.New(cfg, host, nil, log)
	b := broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	if err := host.Register(context.Background(), drivers.Inbox{}); err != nil {
		t.Fatal(err)
	}
	m := mcpserver.New(b, "test", "", nil).MCP()
	ts := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return m }))
	t.Cleanup(ts.Close)
	return ts, b
}

// step runs msg through the model and every command it causes, as the
// bubbletea runtime would, minus the terminal.
func step(m *model, msg tea.Msg) {
	queue := []tea.Msg{msg}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		_, cmd := m.Update(next)
		queue = append(queue, run(cmd)...)
	}
}

func TestTUIAnswersAQuestion(t *testing.T) {
	ts, b := server(t)
	ctx := context.Background()
	if _, err := b.OpenSession("s1", "alice", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.StartRun(ctx, "s1", "upgrade cluster", "", ""); err != nil {
		t.Fatal(err)
	}
	q, err := b.Ask(ctx, "s1", broker.AskRequest{Prompt: "Which strategy?", Kind: driver.KindText})
	if err != nil {
		t.Fatal(err)
	}

	c := &Client{BaseURL: ts.URL, Token: "tok", HTTP: http.DefaultClient}
	me, err := c.Me(ctx)
	if err != nil || me.ID != "alice" {
		t.Fatalf("me: %v %+v", err, me)
	}
	m := newModel(ctx, c, me)
	step(m, tea.WindowSizeMsg{Width: 100, Height: 40})
	step(m, m.Init()())

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Questions (1)", "Which strategy?", "upgrade cluster", "claude-code"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view lacks %q:\n%s", want, view)
		}
	}

	// enter focuses the question; find the field like a user would.
	step(m, enter)
	if !m.focused {
		t.Fatal("enter did not focus the question")
	}
	for i := 0; i < 4 && !m.forms[q.ID].form.EditingText(); i++ {
		step(m, tab)
	}
	for _, k := range typed("rolling") {
		step(m, k)
	}
	step(m, enter)

	got, err := b.Await(ctx, "s1", q.ID, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != broker.StatusAnswered || string(got.Answer.Value) != `"rolling"` || got.Answer.Via != "tui" {
		t.Fatalf("got %+v %+v (status line: %q)", got, got.Answer, m.status)
	}
	if m.focused || len(m.inbox.Questions) != 0 {
		t.Fatalf("after answering: focused=%v open=%d", m.focused, len(m.inbox.Questions))
	}
}

func TestEventsComeBackAfterAnOutage(t *testing.T) {
	real, _ := server(t)
	var up atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "phei is restarting", http.StatusServiceUnavailable)
			return
		}
		// Hand over to the running phei.
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, real.URL+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				w.(http.Flusher).Flush()
			}
			if err != nil {
				return
			}
		}
	}))
	t.Cleanup(front.Close)

	c := &Client{BaseURL: front.URL, Token: "tok", HTTP: http.DefaultClient}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	states := make(chan error, 16)
	go c.Events(ctx, func(broker.Event) {}, func(err error) { states <- err })

	if err := <-states; err == nil {
		t.Fatal("connected to a server that is down")
	}
	up.Store(true)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-states:
			if err == nil {
				return // back
			}
		case <-deadline:
			t.Fatal("no reconnect")
		}
	}
}
