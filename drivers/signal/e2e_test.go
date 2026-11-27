package signal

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
// questions and runs go out through signal-cli, replies and reactions come
// back over its event stream, phei reads them, and the person sees how it
// went.
func TestThroughPhei(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "phei-driver-signal"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-signal")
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
	_ = json.Unmarshal(f.config(), &drvCfg)
	cfg := &config.Config{
		PluginDir: dir,
		Defaults:  config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			ID: "alice", Addresses: map[string]string{"signal": alice},
			Routes: []config.Route{{Driver: "signal"}},
		}},
		Drivers: map[string]any{"signal": drvCfg},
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
	if dir == "" {
		if err := host.Register(ctx, &Driver{}); err != nil {
			t.Fatal(err)
		}
	} else if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, info, ok := host.Get("signal"); !ok || !info.Capabilities.EditInPlace || !info.Capabilities.Secure || info.Capabilities.Buttons {
		t.Fatalf("signal not served as expected: %+v", info)
	}
	eventually(t, "subscription", func() bool { return f.subscribers() == 1 })

	bctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")

	// A run, edited in place to its end.
	run, _ := b.StartRun(bctx, "s1", "Deploy", "", "")
	_, _ = b.Progress(bctx, "s1", run.ID, "halfway", "", 50)
	_, _ = b.EndRun(bctx, "s1", run.ID, broker.RunSuccess, "All green.")
	var runTS int64
	eventually(t, "the run's end", func() bool {
		runTS = f.firstSent()
		return strings.Contains(f.text(runTS), "✅ Done") && strings.Contains(f.text(runTS), "All green.")
	})

	q, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Which environment?", Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}})
	var qts int64
	eventually(t, "question sent", func() bool { qts = f.sentWith("phei " + q.ID); return qts != 0 })

	// A reply phei cannot read: the reason, quoting it.
	f.push(from(alice, "uuid-a", "the big one", 101, nil))
	eventually(t, "explanation", func() bool {
		for _, c := range f.requests("send") {
			if strings.Contains(c.Params["message"].(string), "2. Production") && c.Params["quoteTimestamp"] == float64(101) {
				return true
			}
		}
		return false
	})
	// A stranger quoting the question cannot answer it.
	f.push(from("+4915199999999", "uuid-m", "1", 102, &quote{ID: qts, AuthorNumber: phei}))
	// Alice can.
	f.push(from(alice, "uuid-a", "2", 103, &quote{ID: qts, AuthorNumber: phei}))

	got, _ := b.Await(bctx, "s1", q.ID, 10*time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "signal" || got.Answer.By != "alice" || string(got.Answer.Value) != `"prod"` {
		t.Fatalf("question: %+v %+v", got, got.Answer)
	}
	eventually(t, "reaction and settled message", func() bool {
		r := f.requests("sendReaction")
		return len(r) == 1 && r[0].Params["targetTimestamp"] == float64(103) &&
			strings.Contains(f.text(qts), "✅ Answered by alice via signal: Production")
	})
	for _, c := range f.requests("send") {
		if c.Params["recipient"].([]any)[0] == "+4915199999999" {
			t.Fatalf("the stranger was answered: %v", c.Params)
		}
	}

	// A yes/no question, answered with 👍.
	q2, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Ship it?", Kind: driver.KindConfirm})
	var q2ts int64
	eventually(t, "second question", func() bool { q2ts = f.sentWith("phei " + q2.ID); return q2ts != 0 })
	f.push(envelope{SourceNumber: alice, SourceUUID: "uuid-a", Timestamp: 104, DataMessage: &dataMessage{Timestamp: 104,
		Reaction: &reaction{Emoji: "👍", TargetAuthorNumber: phei, TargetSentTimestamp: q2ts}}})
	got, _ = b.Await(bctx, "s1", q2.ID, 10*time.Second)
	if got.Status != broker.StatusAnswered || string(got.Answer.Value) != "true" {
		t.Fatalf("reaction answer: %+v %+v", got, got.Answer)
	}
}

// firstSent is the timestamp of the first message sent.
func (f *fake) firstSent() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var first int64
	for ts := range f.texts {
		if first == 0 || ts < first {
			first = ts
		}
	}
	return first
}

// sentWith is the timestamp of the message containing s, or 0.
func (f *fake) sentWith(s string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ts, text := range f.texts {
		if strings.Contains(text, s) {
			return ts
		}
	}
	return 0
}
