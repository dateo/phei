package whatsapp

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
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/web"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// TestThroughPhei runs the real plugin binary under phei: questions go out
// through the Graph API, and Meta's webhook calls come in at phei's
// /inbound/whatsapp, where taps and replies become answers.
func TestThroughPhei(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "phei-driver-whatsapp"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-whatsapp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	throughPhei(t, dir)
}

// TestInProcess is the same with the driver in phei's process, where the
// race detector sees it.
func TestInProcess(t *testing.T) { throughPhei(t, "") }

func throughPhei(t *testing.T, dir string) {
	f := newFake(t)
	var drvCfg map[string]any
	_ = json.Unmarshal(f.config(""), &drvCfg)
	cfg := &config.Config{
		Secret:    "test",
		PublicURL: "https://phei.example.com",
		PluginDir: dir,
		Defaults:  config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			// As people write numbers; WhatsApp sends 4915111111111.
			ID: "alice", Addresses: map[string]string{"whatsapp": "+49 151 11111111"},
			Routes: []config.Route{{Driver: "whatsapp"}},
		}},
		Drivers: map[string]any{"whatsapp": drvCfg},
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
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if dir == "" {
		if err := host.Register(ctx, &Driver{}); err != nil {
			t.Fatal(err)
		}
	} else if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Only /inbound is used here; any MCP server will do.
	bare := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	srv := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return bare }))
	t.Cleanup(srv.Close)

	// Meta checks the webhook URL once.
	resp, err := http.Get(srv.URL + "/inbound/whatsapp/?hub.mode=subscribe&hub.verify_token=" + verifyToken + "&hub.challenge=42")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "42" {
		t.Fatalf("verification: %s %q", resp.Status, body)
	}
	post := func(req driver.InboundRequest) {
		t.Helper()
		hr, _ := http.NewRequest(http.MethodPost, srv.URL+"/inbound/whatsapp/", bytes.NewReader(req.Body))
		for k, v := range req.Header {
			hr.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("webhook: %s", resp.Status)
		}
	}

	bctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")
	q, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Ship 1.4.2?", Kind: driver.KindConfirm})
	eventually(t, "question sent", func() bool {
		for _, m := range f.messages() {
			if get(m, "interactive", "footer", "text") == "phei "+q.ID {
				b, _ := get(m, "interactive", "body", "text").(string)
				return get(m, "to") == alice && strings.Contains(b, "Answer in phei: https://phei.example.com/q/"+q.ID)
			}
		}
		return false
	})

	// A stranger with a made-up button id cannot answer, nor learn anything.
	n := len(f.messages())
	post(incoming(tapFrom("4915199999999", "wamid.in1", "button_reply", "phei|"+q.ID+"|n")))
	// Alice taps Yes.
	post(incoming(tapFrom(alice, "wamid.in2", "button_reply", "phei|"+q.ID+"|y")))
	got, _ := b.Await(bctx, "s1", q.ID, 10*time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "whatsapp" || got.Answer.By != "alice" || string(got.Answer.Value) != "true" {
		t.Fatalf("question: %+v %+v", got, got.Answer)
	}
	eventually(t, "the ✅", func() bool {
		for _, m := range f.messages()[n:] {
			if get(m, "type") == "reaction" && get(m, "reaction", "message_id") == "wamid.in2" {
				return true
			}
		}
		return false
	})
	time.Sleep(50 * time.Millisecond)
	for _, m := range f.messages()[n:] {
		if get(m, "to") != alice {
			t.Fatalf("the stranger got %v", m)
		}
	}

	// A typed answer to a text question.
	q2, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Release name?", Kind: driver.KindText})
	eventually(t, "second question", func() bool {
		b, _ := get(f.last(), "text", "body").(string)
		return strings.HasSuffix(b, "phei "+q2.ID)
	})
	post(incoming(textFrom(alice, "wamid.in3", "Mighty Marathon", "")))
	got, _ = b.Await(bctx, "s1", q2.ID, 10*time.Second)
	if got.Status != broker.StatusAnswered || string(got.Answer.Value) != `"Mighty Marathon"` {
		t.Fatalf("typed: %+v %+v", got, got.Answer)
	}
}
