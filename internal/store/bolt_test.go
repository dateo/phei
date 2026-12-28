package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/dateo/phei/internal/teams"
	"sync"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/tokens"
	"github.com/dateo/phei/internal/usage"
	"github.com/dateo/phei/pkg/driver"
)

// recorder is a channel that remembers what it was sent; it outlives the
// brokers of a test, like a Slack channel outlives a phei restart.
type recorder struct {
	driver.Base
	name string

	mu     sync.Mutex
	sent   []driver.Delivery
	closed []string
}

func (r *recorder) Describe(context.Context) (driver.Info, error) {
	return driver.Info{Name: r.name}, nil
}

func (r *recorder) Deliver(_ context.Context, d driver.Delivery) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, d)
	return r.name + ":" + d.QuestionID + d.RunID, nil
}

func (r *recorder) Close(_ context.Context, ref string, _ driver.Close) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, ref)
	return nil
}

func (r *recorder) counts() (sent, closed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent), len(r.closed)
}

type drivers map[string]*recorder

func (d drivers) Get(name string) (driver.Driver, driver.Info, bool) {
	r, ok := d[name]
	if !ok {
		return nil, driver.Info{}, false
	}
	return r, driver.Info{Name: name}, true
}

type env struct {
	t    *testing.T
	path string
	cfg  *config.Config
	ds   drivers
}

func newEnv(t *testing.T) *env {
	return &env{
		t:    t,
		path: filepath.Join(t.TempDir(), "phei.db"),
		cfg: &config.Config{
			Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond, RunGrace: time.Hour, Retention: time.Hour},
			Users: []config.User{{ID: "alice", Routes: []config.Route{
				{Driver: "chat"},
				{Driver: "mail", After: 150 * time.Millisecond, Events: []string{"ask"}},
			}}},
		},
		ds: drivers{"chat": {name: "chat"}, "mail": {name: "mail"}},
	}
}

// start is one life of phei: a broker restored from the state file.
func (e *env) start() *broker.Broker {
	e.t.Helper()
	st, err := Open(e.path)
	if err != nil {
		e.t.Fatal(err)
	}
	b := broker.New(e.cfg, e.ds, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := b.Restore(st); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { b.Close() })
	return b
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in time", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRestartKeepsOpenQuestionsAndRuns(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b1 := e.start()
	if _, err := b1.OpenSession("s1", "alice", "claude-code"); err != nil {
		t.Fatal(err)
	}
	q, err := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "Ship?", Kind: driver.KindConfirm})
	if err != nil {
		t.Fatal(err)
	}
	run, _ := b1.StartRun(ctx, "s1", "release", "", "")
	eventually(t, "question delivered", func() bool { s, _ := e.ds["chat"].counts(); return s == 2 })
	b1.Close()

	b2 := e.start()
	qs, runs := b2.Inbox("alice")
	if len(qs) != 1 || qs[0].ID != q.ID || qs[0].Agent != "claude-code" || len(runs) != 1 || runs[0].Status != broker.RunActive {
		t.Fatalf("after restart: %+v %+v", qs, runs)
	}

	// The agent reconnects with a new session and carries on.
	if _, err := b2.OpenSession("s2", "alice", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.Progress(ctx, "s2", run.ID, "half way", "", 50); err != nil {
		t.Fatalf("progress on a restored run: %v", err)
	}
	if _, err := b2.AnswerWithComment(ctx, q.ID, "alice", "inbox", json.RawMessage("true"), "go ahead"); err != nil {
		t.Fatal(err)
	}
	got, err := b2.Await(ctx, "s2", q.ID, time.Second)
	if err != nil || got.Status != broker.StatusAnswered || got.Settled == nil {
		t.Fatalf("await: %v %+v", err, got)
	}
	// The message sent before the restart is closed by its old ref.
	eventually(t, "old message closed", func() bool {
		r := e.ds["chat"]
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.closed) == 1 && r.closed[0] == "chat:"+q.ID
	})
	b2.Close()

	// The answer itself survives the next restart too.
	b3 := e.start()
	if _, err := b3.OpenSession("s3", "alice", "x"); err != nil {
		t.Fatal(err)
	}
	got, err = b3.Await(ctx, "s3", q.ID, 0)
	if err != nil || got.Status != broker.StatusAnswered || string(got.Answer.Value) != "true" || got.Answer.Comment != "go ahead" {
		t.Fatalf("after second restart: %v %+v", err, got)
	}
}

func TestExpiredWhileDownTakesTheDefault(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b1 := e.start()
	_, _ = b1.OpenSession("s1", "alice", "a")
	q, err := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "Proceed?", Kind: driver.KindConfirm, Default: json.RawMessage("false"), Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	b1.Close()
	time.Sleep(80 * time.Millisecond)

	b2 := e.start()
	_, _ = b2.OpenSession("s2", "alice", "a")
	got, _ := b2.Await(ctx, "s2", q.ID, time.Second)
	if got.Status != broker.StatusAnswered || got.Answer == nil || !got.Answer.Defaulted || string(got.Answer.Value) != "false" {
		t.Fatalf("got %+v", got)
	}
}

func TestEscalationSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b1 := e.start()
	_, _ = b1.OpenSession("s1", "alice", "a")

	// Escalated before the restart: not again after it.
	early, _ := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "early?"})
	eventually(t, "first escalation", func() bool { s, _ := e.ds["mail"].counts(); return s == 1 })
	// Not escalated yet when phei goes down: escalates after it.
	late, _ := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "late?"})
	eventually(t, "late question saved", func() bool { s, _ := e.ds["chat"].counts(); return s == 2 })
	b1.Close()

	e.start()
	eventually(t, "escalation after restart", func() bool { s, _ := e.ds["mail"].counts(); return s == 2 })
	time.Sleep(200 * time.Millisecond)
	r := e.ds["mail"]
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) != 2 || r.sent[0].QuestionID != early.ID || r.sent[1].QuestionID != late.ID {
		t.Fatalf("mail got %d deliveries", len(r.sent))
	}
}

func TestRunsOfAgentsThatDoNotReturnAreAbandoned(t *testing.T) {
	e := newEnv(t)
	e.cfg.Defaults.RunGrace = 100 * time.Millisecond
	ctx := context.Background()
	b1 := e.start()
	_, _ = b1.OpenSession("s1", "alice", "a")
	gone, _ := b1.StartRun(ctx, "s1", "gone", "", "")
	back, _ := b1.StartRun(ctx, "s1", "back", "", "")
	b1.Close()

	b2 := e.start()
	_, _ = b2.OpenSession("s2", "alice", "a")
	if _, err := b2.Progress(ctx, "s2", back.ID, "still here", "", 10); err != nil {
		t.Fatal(err)
	}
	status := func(id string) string {
		_, runs := b2.Inbox("alice")
		for _, r := range runs {
			if r.ID == id {
				return r.Status
			}
		}
		return ""
	}
	eventually(t, "idle run abandoned", func() bool { return status(gone.ID) == broker.RunAbandoned })
	if s := status(back.ID); s != broker.RunActive {
		t.Fatalf("run that reported again is %s", s)
	}
}

func TestPruneForgetsOldState(t *testing.T) {
	e := newEnv(t)
	e.cfg.Defaults.Retention = time.Millisecond
	ctx := context.Background()
	b1 := e.start()
	_, _ = b1.OpenSession("s1", "alice", "a")
	q, _ := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "x?"})
	open, _ := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "still open?"})
	r, _ := b1.StartRun(ctx, "s1", "done", "", "")
	_, _ = b1.Answer(ctx, q.ID, "alice", "inbox", json.RawMessage(`"y"`))
	_, _ = b1.EndRun(ctx, "s1", r.ID, broker.RunSuccess, "ok")
	time.Sleep(10 * time.Millisecond)
	b1.Prune()
	b1.Close()

	st, err := Open(e.path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runs, questions, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 || len(questions) != 1 || questions[0].Question.ID != open.ID {
		t.Fatalf("left: %d runs, %d questions", len(runs), len(questions))
	}
}

func TestSecondProcessIsLockedOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := Open(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("got %v", err)
	}
}

func TestTokensPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := tokens.New(st, nil)
	secret, tok, err := m.Create("alice", "laptop", 0)
	if err != nil {
		t.Fatal(err)
	}
	gone, _, _ := m.Create("alice", "old", 0)
	old, _ := m.Lookup(gone)
	_ = m.Revoke("alice", old.ID)
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err = tokens.New(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Lookup(secret); !ok || got.ID != tok.ID {
		t.Fatalf("token lost: %v %+v", ok, got)
	}
	if _, ok := m.Lookup(gone); ok {
		t.Fatal("revoked token came back")
	}
}

func TestSettingsPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := settings.New(st)
	if _, err := m.SetQuestionMode("alice", settings.ModeLocal); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, _ = Open(path)
	defer st.Close()
	m, err = settings.New(st)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Get("alice").QuestionMode; got != settings.ModeLocal {
		t.Fatalf("alice: %s", got)
	}
	if got := m.Get("bob").QuestionMode; got != settings.ModeMirror {
		t.Fatalf("default: %s", got)
	}
}

func TestUsagePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.db")
	st, _ := Open(path)
	m, _ := usage.New(st)
	if _, err := m.Add("alice", "", usage.Report{ClientSession: "s", Model: "m", InputTokens: 42}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, _ = Open(path)
	defer st.Close()
	m, err := usage.New(st)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Summarize("alice", time.Now().Add(-time.Hour)).Total.InputTokens; got != 42 {
		t.Fatalf("after reopening: %d", got)
	}
}

// TestRestartReleasesHeldQuestions: a question held for a team leader goes
// out to the human when phei restarts, and its hold says so.
func TestRestartReleasesHeldQuestions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b1 := e.start()
	if _, err := b1.OpenSession("s1", "alice", "claude-code"); err != nil {
		t.Fatal(err)
	}
	q, err := b1.Ask(ctx, "s1", broker.AskRequest{Prompt: "Ship?", Kind: driver.KindConfirm, HoldFor: "lead"})
	if err != nil || q.HeldBy != "lead" || q.Hold.By != "lead" {
		t.Fatalf("held: %+v %v", q, err)
	}
	b1.Close()

	b2 := e.start()
	qs, _ := b2.Inbox("alice")
	if len(qs) != 1 || qs[0].HeldBy != "" || qs[0].Hold.By != "lead" || qs[0].Hold.How != broker.HoldRestart || qs[0].Hold.Until.IsZero() {
		t.Fatalf("after restart: %+v", qs)
	}
}

func TestPlaybooksSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pb := teams.Playbook{ID: "pb_1", Principal: "alice", Name: "feature", Version: 3,
		Spec:    teams.PlaybookSpec{Roles: []teams.Role{{Name: "lead", Agents: []string{"claude-2"}}}},
		History: []teams.PlaybookVersion{{Version: 2, Name: "feature"}}}
	if err := a.PutPlaybook(pb); err != nil {
		t.Fatal(err)
	}
	a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	got, err := b.LoadPlaybooks()
	if err != nil || len(got) != 1 || got[0].Version != 3 || got[0].Spec.Roles[0].Agents[0] != "claude-2" || len(got[0].History) != 1 {
		t.Fatalf("after reopen: %+v %v", got, err)
	}
	if err := b.DeletePlaybook("pb_1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.LoadPlaybooks(); len(got) != 0 {
		t.Fatalf("after delete: %+v", got)
	}
}
