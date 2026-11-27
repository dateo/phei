package rocketchat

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
// questions go out as DMs, typed replies come back over the realtime API,
// phei reads them, and the person sees how it went.
func TestThroughPhei(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	f := newFake(t)
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "phei-driver-rocketchat"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-rocketchat")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	var drvCfg map[string]any
	_ = json.Unmarshal(f.config(botToken), &drvCfg)
	cfg := &config.Config{
		PluginDir: dir,
		Defaults:  config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			ID: "alice", Addresses: map[string]string{"rocketchat": "alice"},
			Routes: []config.Route{{Driver: "rocketchat"}},
		}},
		Drivers: map[string]any{"rocketchat": drvCfg},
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
	if _, info, ok := host.Get("rocketchat"); !ok || !info.Capabilities.EditInPlace || info.Capabilities.Buttons {
		t.Fatalf("rocketchat not served as expected: %+v", info)
	}
	eventually(t, "subscription", func() bool { return f.subscribed() == 1 })

	bctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")
	q, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Which environment?", Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}})
	var qmsg string
	eventually(t, "question sent", func() bool {
		for _, c := range f.requests("/api/v1/chat.sendMessage") {
			if strings.Contains(c.Body["message"].(map[string]any)["msg"].(string), "`phei "+q.ID+"`") {
				qmsg = "m1"
				return true
			}
		}
		return false
	})
	alice := rcUser{ID: "alice-id", Username: "alice"}

	// A reply phei cannot read: the reason, in the thread.
	f.push(rcMessage{ID: "u1", RID: "dm-alice", TMID: qmsg, Msg: "the big one", U: alice})
	eventually(t, "explanation", func() bool {
		for _, c := range f.requests("/api/v1/chat.sendMessage") {
			m := c.Body["message"].(map[string]any)
			if m["tmid"] == qmsg && strings.Contains(m["msg"].(string), "2. Production") {
				return true
			}
		}
		return false
	})
	// A stranger in the thread cannot answer.
	f.push(rcMessage{ID: "u2", RID: "dm-alice", TMID: qmsg, Msg: "1", U: rcUser{ID: "m", Username: "mallory"}})
	// Alice answers by number.
	f.push(rcMessage{ID: "u3", RID: "dm-alice", TMID: qmsg, Msg: "2", U: alice})

	got, _ := b.Await(bctx, "s1", q.ID, 5*time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "rocketchat" || got.Answer.By != "alice" || string(got.Answer.Value) != `"prod"` {
		t.Fatalf("question: %+v %+v", got, got.Answer)
	}
	eventually(t, "reaction and settled message", func() bool {
		r := f.requests("/api/v1/chat.react")
		return len(r) == 1 && r[0].Body["messageId"] == "u3" &&
			strings.Contains(f.text(qmsg), "✅ Answered by alice via rocketchat: *Production*")
	})
	for _, c := range f.requests("/api/v1/chat.react") {
		if c.Body["messageId"] == "u2" {
			t.Fatal("mallory's reply was taken")
		}
	}
}
