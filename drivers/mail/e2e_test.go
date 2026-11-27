package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestThroughPhei runs the real plugin binary under phei's plugin host:
// mails go out over SMTP, replies come in over IMAP, phei reads them
// against the question, and the person learns by mail how it went.
func TestThroughPhei(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "phei-driver-mail"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-mail")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	throughPhei(t, dir)
}

// TestInProcess is the same with the driver in phei's process, where the
// race detector sees it.
func TestInProcess(t *testing.T) { throughPhei(t, "") }

// throughPhei runs a question past phei with the plugin in dir, or the
// driver in process when dir is empty.
func throughPhei(t *testing.T, dir string) {
	f := newFake(t)
	var drvCfg map[string]any
	_ = json.Unmarshal(f.config(nil), &drvCfg)
	cfg := &config.Config{
		PluginDir: dir,
		Defaults:  config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			ID: "alice", Addresses: map[string]string{"mail": "alice@example.com"},
			Routes: []config.Route{{Driver: "mail"}},
		}},
		Drivers: map[string]any{"mail": drvCfg},
	}
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("phei's log:\n%s", logs.String())
		}
	})
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	b = broker.New(cfg, host, func(id, _ string, _ time.Time) string { return "https://phei.example.com/q/" + id }, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if dir == "" {
		if err := host.Register(ctx, &Driver{}); err != nil {
			t.Fatal(err)
		}
	} else if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, info, ok := host.Get("mail"); !ok || !info.Capabilities.FreeText || info.Capabilities.EditInPlace || info.Capabilities.Secure {
		t.Fatalf("mail not served as expected: %+v", info)
	}

	bctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")

	// A run: the start, and its end in the same thread.
	run, _ := b.StartRun(bctx, "s1", "Deploy", "", "")
	_, _ = b.EndRun(bctx, "s1", run.ID, broker.RunSuccess, "All green.")
	eventually(t, "run mails", func() bool { return len(f.mails("alice@example.com")) == 2 })
	runMails := f.mails("alice@example.com")
	if irt, _ := runMails[1].h.MsgIDList("In-Reply-To"); len(irt) != 1 || irt[0] != "phei.run."+run.ID+"@example.com" {
		t.Fatalf("the end is not in the start's thread: %v", irt)
	}

	q, _ := b.Ask(bctx, "s1", broker.AskRequest{Prompt: "Which environment?", Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}})
	var qmail sentMail
	eventually(t, "question mail", func() bool {
		for _, m := range f.mails("alice@example.com") {
			if m.h.Get("X-Phei-Question") == q.ID {
				qmail = m
				return true
			}
		}
		return false
	})
	if !strings.Contains(qmail.text, "2. Production") || !strings.Contains(qmail.text, "https://phei.example.com/q/"+q.ID) {
		t.Fatalf("question mail:\n%s", qmail.text)
	}

	// Mail that is not for phei stays unread.
	f.receive([]byte("From: bob@example.com\r\nTo: phei@example.com\r\nSubject: lunch?\r\n\r\n12:30?"))
	// A reply phei cannot read: the reason, by mail.
	f.receive(reply("Alice <alice@example.com>", qmail, "the big one\n\nOn Mon, phei wrote:\n> Which environment?"))
	eventually(t, "explanation", func() bool {
		for _, m := range f.mails("alice@example.com") {
			if strings.Contains(m.text, "phei did not take that") && strings.Contains(m.text, "2. Production") {
				return true
			}
		}
		return false
	})
	// A stranger cannot answer, even with the question's headers.
	f.receive(reply("mallory@example.com", qmail, "1"))
	// Alice answers by number.
	f.receive(reply("Alice <alice@example.com>", qmail, "2\n\nOn Mon, phei wrote:\n> Which environment?"))

	got, _ := b.Await(bctx, "s1", q.ID, 10*time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "mail" || got.Answer.By != "alice" || string(got.Answer.Value) != `"prod"` {
		t.Fatalf("question: %+v %+v", got, got.Answer)
	}
	eventually(t, "confirmation", func() bool {
		for _, m := range f.mails("alice@example.com") {
			if strings.Contains(m.text, "Thanks, phei passed your answer on: Production") && m.h.Get("Auto-Submitted") == "auto-replied" {
				return true
			}
		}
		return false
	})
	if n := len(f.mails("mallory@example.com")); n != 0 {
		t.Fatalf("mallory got %d mails", n)
	}

	// phei marked what it took read, and left bob's mail and mallory's
	// reply for people to see.
	c, err := imapclient.DialInsecure(f.imapAddr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Login("phei@example.com", "imap-secret").Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	unseen, err := c.Search(&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}, nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if n := unseen.AllSeqNums(); len(n) != 2 || n[0] != 1 || n[1] != 3 {
		t.Fatalf("unread: %v (want bob's and mallory's, 1 and 3)", n)
	}
}
