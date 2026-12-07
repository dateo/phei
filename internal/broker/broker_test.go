package broker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/pkg/driver"
)

// recorder is a driver that remembers what it was sent.
type recorder struct {
	driver.Base
	name string
	edit bool

	mu     sync.Mutex
	sent   []driver.Delivery
	closed []driver.Close
}

func (r *recorder) Describe(context.Context) (driver.Info, error) {
	return driver.Info{Name: r.name, Capabilities: driver.Capabilities{EditInPlace: r.edit}}, nil
}

func (r *recorder) Deliver(_ context.Context, d driver.Delivery) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, d)
	return d.QuestionID + d.RunID, nil
}

func (r *recorder) Close(_ context.Context, _ string, c driver.Close) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, c)
	return nil
}

func (r *recorder) count() (sent, closed int) {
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
	info, _ := r.Describe(context.Background())
	return r, info, true
}

func setup(t *testing.T) (*Broker, drivers) {
	t.Helper()
	cfg := &config.Config{
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{
			{ID: "alice", Addresses: map[string]string{"chat": "U-ALICE"}, Routes: []config.Route{
				{Driver: "chat"},
				{Driver: "mail", After: 50 * time.Millisecond, Events: []string{"ask"}},
			}},
			{ID: "bob", Routes: []config.Route{{Driver: "chat"}}},
		},
	}
	ds := drivers{"chat": {name: "chat"}, "mail": {name: "mail"}}
	return New(cfg, ds, nil, nil), ds
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A session id that comes back after SessionEnd (claude --resume, or a second
// process of the session whose first one ended) is open again.
func TestOpenSessionReopensAClosedSession(t *testing.T) {
	b, _ := setup(t)
	stored := func() (Session, bool) {
		for _, s := range b.Sessions("alice") {
			if s.ID == "cc-1" {
				return s, true
			}
		}
		return Session{}, false
	}
	if _, err := b.OpenSession("cc-1", "alice", "claude-2"); err != nil {
		t.Fatal(err)
	}
	b.CloseSession("cc-1")
	if s, ok := stored(); !ok || !s.Closed {
		t.Fatalf("after close: %+v %v", s, ok)
	}
	s, err := b.OpenSession("cc-1", "alice", "claude-2")
	if err != nil || s.Closed {
		t.Fatalf("touched again: %+v %v", s, err)
	}
	if s, ok := stored(); !ok || s.Closed {
		t.Fatalf("stored: %+v %v", s, ok)
	}
	if _, err := b.OpenSession("cc-1", "bob", "x"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another user may not reopen it: %v", err)
	}
}

func TestSessionsAreIsolatedByUser(t *testing.T) {
	b, _ := setup(t)
	ctx := context.Background()
	if _, err := b.OpenSession("s1", "alice", "claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.OpenSession("s2", "bob", "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.OpenSession("s1", "bob", "x"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("taking over alice's session: got %v", err)
	}
	q, err := b.Ask(ctx, "s1", AskRequest{Prompt: "deploy?", Kind: driver.KindConfirm})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Await(ctx, "s2", q.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob awaiting alice's question: got %v", err)
	}
	if _, err := b.Answer(ctx, q.ID, "bob", "inbox", json.RawMessage("true")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob answering alice's question: got %v", err)
	}
	if qs, _ := b.Inbox("bob"); len(qs) != 0 {
		t.Fatalf("bob's inbox shows %d questions", len(qs))
	}

	// A reconnected session of alice may await it.
	if _, err := b.OpenSession("s3", "alice", "claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Await(ctx, "s3", q.ID, 0); err != nil {
		t.Fatalf("alice's second session: %v", err)
	}
}

func TestFirstAnswerWinsAndClosesEverywhere(t *testing.T) {
	b, ds := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")
	q, _ := b.Ask(ctx, "s1", AskRequest{Prompt: "which env?", Options: []driver.Option{{Label: "staging"}, {Label: "prod"}}})
	if q.Kind != driver.KindChoice {
		t.Fatalf("kind = %s, want choice from options", q.Kind)
	}
	if _, err := b.Answer(ctx, q.ID, "alice", "inbox", json.RawMessage(`"qa"`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("answer outside the options: got %v", err)
	}
	if _, err := b.AnswerFromDriver(ctx, "chat", driver.Answer{QuestionID: q.ID, Identity: "U-ALICE", Value: json.RawMessage(`"staging"`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Answer(ctx, q.ID, "alice", "inbox", json.RawMessage(`"prod"`)); !errors.Is(err, ErrSettled) {
		t.Fatalf("second answer: got %v", err)
	}
	v, _ := b.Await(ctx, "s1", q.ID, time.Second)
	if v.Status != StatusAnswered || string(v.Answer.Value) != `"staging"` || v.Answer.Via != "chat" || v.Answer.By != "alice" {
		t.Fatalf("got %+v %+v", v, v.Answer)
	}
	eventually(t, func() bool { _, c := ds["chat"].count(); return c == 1 })
}

func TestTypedAnswers(t *testing.T) {
	b, _ := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")
	q, _ := b.Ask(ctx, "s1", AskRequest{Prompt: "where?", Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}})
	typed := func(text string) (QuestionView, error) {
		return b.AnswerFromDriver(ctx, "chat", driver.Answer{QuestionID: q.ID, Identity: "U-ALICE", Text: text})
	}
	if _, err := typed("3"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "2. Production") {
		t.Fatalf("out of range: %v", err)
	}
	if v, err := typed("2"); err != nil || string(v.Answer.Value) != `"prod"` {
		t.Fatalf("by number: %v %+v", err, v.Answer)
	}
	if v, err := typed("1"); !errors.Is(err, ErrSettled) || v.Answer == nil || v.Answer.Via != "chat" {
		t.Fatalf("after settling: %v %+v", err, v)
	}
}

func TestStrangersCannotAnswerThroughADriver(t *testing.T) {
	b, _ := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")
	q, _ := b.Ask(ctx, "s1", AskRequest{Prompt: "ok?", Kind: driver.KindConfirm})
	_, err := b.AnswerFromDriver(ctx, "chat", driver.Answer{QuestionID: q.ID, Identity: "U-MALLORY", Value: json.RawMessage("true")})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v", err)
	}
}

func TestTimeoutUsesDefault(t *testing.T) {
	b, _ := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")
	q, err := b.Ask(ctx, "s1", AskRequest{Prompt: "go on?", Kind: driver.KindConfirm, Default: json.RawMessage("false"), Timeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := b.Await(ctx, "s1", q.ID, time.Second)
	if v.Status != StatusAnswered || !v.Answer.Defaulted || string(v.Answer.Value) != "false" {
		t.Fatalf("got %+v", v)
	}
}

func TestEscalatesOnlyWhileOpen(t *testing.T) {
	b, ds := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")

	q1, _ := b.Ask(ctx, "s1", AskRequest{Prompt: "a?", Kind: driver.KindText})
	eventually(t, func() bool { s, _ := ds["mail"].count(); return s == 1 })

	q2, _ := b.Ask(ctx, "s1", AskRequest{Prompt: "b?", Kind: driver.KindText})
	if _, err := b.Answer(ctx, q2.ID, "alice", "inbox", json.RawMessage(`"x"`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if s, _ := ds["mail"].count(); s != 1 {
		t.Fatalf("mail got %d deliveries, want only q1's", s)
	}
	_ = q1
}

func TestRunLifecycleAndAbandon(t *testing.T) {
	b, ds := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")
	r, err := b.StartRun(ctx, "s1", "migrate db", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Progress(ctx, "s1", r.ID, "tables done", "1/2", 50); err != nil {
		t.Fatal(err)
	}
	r2, _ := b.StartRun(ctx, "s1", "reindex", "", "")
	if _, err := b.EndRun(ctx, "s1", r.ID, RunSuccess, "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.EndRun(ctx, "s1", r.ID, RunSuccess, "again"); !errors.Is(err, ErrSettled) {
		t.Fatalf("ending twice: got %v", err)
	}
	b.CloseSession("s1")
	_, runs := b.Inbox("alice")
	for _, rv := range runs {
		if rv.ID == r2.ID && rv.Status != RunAbandoned {
			t.Fatalf("run of a closed session is %s", rv.Status)
		}
	}
	// chat has no edit-in-place: start + end per run, progress is not
	// routed to it (routes without events skip progress).
	eventually(t, func() bool { s, _ := ds["chat"].count(); return s == 4 })
}

// A route with team_runs: false (a phone) leaves out the runs of team
// sessions: their turns are the team's business. Other runs still go there.
func TestTeamRunsStayOffARouteThatLeavesThemOut(t *testing.T) {
	no := false
	cfg := &config.Config{
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{ID: "alice", Routes: []config.Route{
			{Driver: "chat"},
			{Driver: "phone", TeamRuns: &no},
		}}},
	}
	ds := drivers{"chat": {name: "chat"}, "phone": {name: "phone"}}
	b := New(cfg, ds, nil, nil)
	b.SetTeamSessions(func(sid string) bool { return sid == "member" })
	ctx := context.Background()
	for _, sid := range []string{"member", "solo"} {
		if _, err := b.OpenSession(sid, "alice", "claude-1"); err != nil {
			t.Fatal(err)
		}
		r, err := b.StartRun(ctx, sid, "work", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.EndRun(ctx, sid, r.ID, RunSuccess, "done"); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { n, _ := ds["chat"].count(); return n == 4 })
	eventually(t, func() bool { n, _ := ds["phone"].count(); return n == 2 })
	time.Sleep(50 * time.Millisecond)
	ds["phone"].mu.Lock()
	defer ds["phone"].mu.Unlock()
	for _, d := range ds["phone"].sent {
		if d.Session.ID != "solo" {
			t.Fatalf("a team run reached the phone: %+v", d)
		}
	}
}
