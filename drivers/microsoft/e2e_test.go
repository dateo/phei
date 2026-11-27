package microsoft

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/web"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in time", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestThroughPhei runs the real plugin binary under phei's plugin host and
// answers from Teams and from Outlook through phei's inbound endpoint.
func TestThroughPhei(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	f := newFake(t)
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "phei-driver-microsoft"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-microsoft")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	var drvCfg map[string]any
	_ = json.Unmarshal(f.config(true), &drvCfg)
	cfg := &config.Config{
		Secret: "test", PluginDir: dir,
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			ID:        "alice",
			Addresses: map[string]string{"teams": testUser, "outlook": "alice@example.com"},
			Routes: []config.Route{
				{Driver: "inbox"},
				{Driver: "teams"},
				{Driver: "outlook", After: 300 * time.Millisecond, Events: []string{"ask"}},
			},
		}},
		Drivers: map[string]any{"microsoft": drvCfg},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := web.New(cfg, host, nil, log)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	if err := host.Register(context.Background(), drivers.Inbox{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []string{"teams", "outlook"} {
		if _, info, ok := host.Get(ch); !ok || !info.Capabilities.Inbound {
			t.Fatalf("channel %s not served: %+v", ch, info)
		}
	}
	if _, info, _ := host.Get("teams"); !info.Capabilities.EditInPlace {
		t.Fatal("teams should edit in place")
	}
	if _, info, _ := host.Get("outlook"); info.Capabilities.EditInPlace || info.Capabilities.Secure {
		t.Fatal("outlook can neither edit mail nor keep secrets")
	}
	m := mcpserver.New(b, "test", "", nil).MCP()
	srv := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return m }))
	t.Cleanup(srv.Close)

	click := func(channel, q string, v any) map[string]any {
		t.Helper()
		act := f.invoke(channel, verbAnswer, map[string]any{"phei": map[string]any{"q": q, "k": "confirm"}, "v": v})
		body, _ := json.Marshal(act)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/inbound/teams/messages", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.token(nil))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("inbound: %d %v", resp.StatusCode, out)
		}
		return out
	}

	bctx := context.Background()
	if _, err := b.OpenSession("s1", "alice", "claude-code"); err != nil {
		t.Fatal(err)
	}

	// Answered in Teams before the escalation to mail.
	q1, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Deploy?", Kind: driver.KindConfirm})
	eventually(t, "teams card", func() bool { return len(f.requests(http.MethodPost, "/activities")) == 1 })
	out := click("msteams", q1.ID, false)
	if out["type"] != cardContentType || !strings.Contains(cardText(out["value"]), "Answered by alice via teams: No") {
		t.Fatalf("invoke response: %v", out)
	}
	got, _ := b.Await(bctx, "s1", q1.ID, time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "teams" || string(got.Answer.Value) != "false" {
		t.Fatalf("q1: %+v %+v", got, got.Answer)
	}
	eventually(t, "teams card updated", func() bool { return len(f.requests(http.MethodPut, "/activities/")) == 1 })

	// Not answered in Teams: escalates to mail, answered from Outlook.
	q2, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Roll back?", Kind: driver.KindConfirm})
	eventually(t, "mail", func() bool { return len(f.requests(http.MethodPost, "/sendMail")) == 1 })
	out = click("outlook", q2.ID, true)
	if !strings.Contains(cardText(out["value"]), "Answered by alice via outlook: Yes") {
		t.Fatalf("outlook invoke response: %v", out)
	}
	got, _ = b.Await(bctx, "s1", q2.ID, time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "outlook" {
		t.Fatalf("q2: %+v", got.Answer)
	}

	// A late click on the first card learns it is settled.
	out = click("msteams", q1.ID, true)
	if !strings.Contains(cardText(out["value"]), "Answered by alice via teams: No") {
		t.Fatalf("late click: %v", out)
	}
	if n := len(f.requests(http.MethodPost, "/sendMail")); n != 1 {
		t.Fatalf("%d mails; q1 was answered before its escalation", n)
	}
}
