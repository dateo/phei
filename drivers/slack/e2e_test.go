package slack

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// TestThroughPhei runs the real plugin binary under phei's plugin host:
// a form answered in its modal (first refused, then taken), and a
// confirmation answered by a thread reply.
func TestThroughPhei(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	f := newFake(t)
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "phei-driver-slack"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-slack")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	var drvCfg map[string]any
	_ = json.Unmarshal(f.config(botToken), &drvCfg)
	cfg := &config.Config{
		PluginDir: dir,
		Defaults:  config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			ID: "alice", Addresses: map[string]string{"slack": alice},
			Routes: []config.Route{{Driver: "slack"}},
		}},
		Drivers: map[string]any{"slack": drvCfg},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	b = broker.New(cfg, host, nil, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "socket", func() bool { return f.connected() == 1 })

	bctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")

	// A form: the modal's answer is typed by the plugin, checked by phei.
	form, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Release details?", Kind: driver.KindForm,
		Schema: json.RawMessage(`{"properties":{"version":{"type":"string"},"replicas":{"type":"integer"}},"required":["version"]}`)})
	eventually(t, "form question", func() bool { return len(f.requests("chat.postMessage")) == 1 })
	var channel, ts string
	f.mu.Lock()
	for k := range f.messages {
		channel, ts, _ = strings.Cut(k, "/")
	}
	f.mu.Unlock()
	f.push("interactive", click(form.ID, channel, ts, actOpen, form.ID))
	eventually(t, "modal", func() bool { return len(f.requests("views.open")) == 1 })
	view := f.requests("views.open")[0].Body["view"].(map[string]any)
	var m meta
	_ = json.Unmarshal([]byte(view["private_metadata"].(string)), &m)
	id := f.push("interactive", submit(m, map[string]map[string]any{
		"f_version":  {inValue: map[string]any{"value": "1.4.2"}},
		"f_replicas": {inValue: map[string]any{"value": "3"}},
	}))
	if string(f.ack(t, id)) != "null" {
		t.Fatalf("accepted form not closed: %s", f.ack(t, id))
	}
	got, _ := b.Await(bctx, "s1", form.ID, 5*time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "slack" || string(got.Answer.Value) != `{"replicas":3,"version":"1.4.2"}` {
		t.Fatalf("form: %+v %+v", got, got.Answer)
	}
	eventually(t, "settled message", func() bool { return strings.Contains(f.blocksOf(channel, ts), "Answered by alice via slack") })
	// Submitting again: the form says it is settled.
	id = f.push("interactive", submit(m, map[string]map[string]any{"f_version": {inValue: map[string]any{"value": "2"}}}))
	if !strings.Contains(string(f.ack(t, id)), "already answered by alice via slack") {
		t.Fatalf("second submit: %s", f.ack(t, id))
	}

	// A confirmation answered in its thread.
	q, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Proceed?", Kind: driver.KindConfirm})
	eventually(t, "question", func() bool { return len(f.requests("chat.postMessage")) == 2 })
	var qts string
	f.mu.Lock()
	for k, msg := range f.messages {
		if strings.Contains(msg.Text, "Proceed?") {
			_, qts, _ = strings.Cut(k, "/")
		}
	}
	f.mu.Unlock()
	f.push("events_api", message(channel, "9.1", qts, alice, "👍"))
	got, _ = b.Await(bctx, "s1", q.ID, 5*time.Second)
	if got.Status != broker.StatusAnswered || string(got.Answer.Value) != "true" {
		t.Fatalf("confirm: %+v", got.Answer)
	}
	eventually(t, "reaction", func() bool { return len(f.requests("reactions.add")) == 1 })
}
