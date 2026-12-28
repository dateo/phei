package teams

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/pkg/driver"
)

// TestTaskTimes: a task records when it was taken and when it ended; going
// back to the team clears the take, and Updated alone says neither.
func TestTaskTimes(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "w1", "w2")
	m.Join("alice", "w1", "", "lead", true)
	m.Join("alice", "w2", "", "lead", true)
	ctx := context.Background()

	task, err := m.Delegate("alice", "lead", "", "Write the migration", "Add an index.", TaskOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !task.TakenAt.IsZero() || !task.FinishedAt.IsZero() {
		t.Fatalf("a new task has times: %+v", task)
	}
	before := time.Now()
	got, ok := m.NextTask(ctx, "w1", time.Second)
	if !ok || got.TakenAt.Before(before) || !got.FinishedAt.IsZero() {
		t.Fatalf("taken: %+v %v", got, ok)
	}

	m.Limited("w1", "429 Too Many Requests")
	if v := m.Task(task.ID); v.Status != TaskOpen || !v.TakenAt.IsZero() {
		t.Fatalf("open again but still taken: %+v", v)
	}

	got, ok = m.NextTask(ctx, "w2", time.Second)
	if !ok || got.TakenAt.IsZero() {
		t.Fatalf("taken again: %+v %v", got, ok)
	}
	done, err := m.Complete("w2", task.ID, true, "Index added.", nil)
	if err != nil || done.FinishedAt.IsZero() || done.FinishedAt.Before(done.TakenAt) || done.TakenAt.Before(got.TakenAt) {
		t.Fatalf("finished: %+v %v", done, err)
	}

	failed, _ := m.Delegate("alice", "lead", "", "Break it", "x", TaskOpts{})
	m.NextTask(ctx, "w2", time.Second) // w1 is still limited
	if v, err := m.Complete("w2", failed.ID, false, "could not", nil); err != nil || v.Status != TaskFailed || v.FinishedAt.IsZero() {
		t.Fatalf("failed: %+v %v", v, err)
	}
}

// TestLeaderTerms: every change of leader ends one term and starts the
// next, saying how it came about; the history survives a restart.
func TestLeaderTerms(t *testing.T) {
	st := &memStore{teams: map[string]Team{}, tasks: map[string]Task{}}
	b, m := setup(t, st)
	open(t, b, "alice", "a1", "a2", "a3")

	team, err := m.Join("alice", "a2", "", "a1", false)
	if err != nil {
		t.Fatal(err)
	}
	m.Join("alice", "a3", team.Name, "", false)
	m.Lead("alice", "a1", "a2")                // handover
	m.SetLeader("alice", team.ID, "a3", false) // the human
	b.CloseSession("a3")                       // the leader is gone
	got, _ := m.TeamOf("a1")

	want := []struct{ sid, how string }{{"a1", LeadFounded}, {"a2", LeadHandover}, {"a3", LeadHuman}, {"a1", LeadElected}}
	terms := got.LeaderTerms
	if len(terms) != len(want) {
		t.Fatalf("terms: %+v", terms)
	}
	for i, w := range want {
		tm := terms[i]
		if tm.SessionID != w.sid || tm.How != w.how || tm.Agent == "" || tm.Start.IsZero() {
			t.Fatalf("term %d: %+v, want %s by %s", i, tm, w.sid, w.how)
		}
		if last := i == len(want)-1; last != tm.End.IsZero() {
			t.Fatalf("term %d end: %+v", i, tm)
		}
		if i > 0 && !terms[i-1].End.Equal(tm.Start) {
			t.Fatalf("gap between terms %d and %d: %+v", i-1, i, terms)
		}
	}

	// Re-saving the same leader adds nothing.
	m.SetLeader("alice", team.ID, "a1", true)
	if again, _ := m.TeamOf("a1"); len(again.LeaderTerms) != len(want) {
		t.Fatalf("a pin started a term: %+v", again.LeaderTerms)
	}

	b2, m2 := setup(t, st)
	open(t, b2, "alice", "a1", "a2")
	if after, ok := m2.TeamOf("a1"); !ok || len(after.LeaderTerms) != len(want) {
		t.Fatalf("terms after restart: %+v %v", after.LeaderTerms, ok)
	}
}

// TestLeaderTermsAreCapped: only the last maxLeaderTerms are kept.
func TestLeaderTermsAreCapped(t *testing.T) {
	var team Team
	team.Members = []Member{{SessionID: "a", Agent: "x", Role: RoleLeader}, {SessionID: "b", Agent: "y", Role: RoleMember}}
	now := time.Now()
	for i := range maxLeaderTerms + 5 {
		team.Members[0].Role, team.Members[1].Role = team.Members[1].Role, team.Members[0].Role
		team.trackLeader(now.Add(time.Duration(i) * time.Second))
	}
	if n := len(team.LeaderTerms); n != maxLeaderTerms {
		t.Fatalf("kept %d terms", n)
	}
	if last := team.LeaderTerms[maxLeaderTerms-1]; !last.End.IsZero() || last.SessionID != team.Leader() {
		t.Fatalf("last term: %+v", last)
	}
}

// TestQuestionHolds: a held question keeps the record of its time with the
// leader after it ends, saying whether the leader answered, forwarded or
// let it run out.
func TestQuestionHolds(t *testing.T) {
	b, m := setup(t, nil)
	m.LeaderWait = 50 * time.Millisecond
	open(t, b, "alice", "lead", "sub")
	if _, err := m.Join("alice", "sub", "", "lead", false); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ask := func(prompt string, toHuman bool) broker.QuestionView {
		req := broker.AskRequest{Prompt: prompt, Kind: driver.KindConfirm}
		m.RouteAsk("sub", &req, toHuman)
		q, err := b.Ask(ctx, "sub", req)
		if err != nil {
			t.Fatal(err)
		}
		m.Held(q)
		return q
	}
	check := func(id, how string) {
		t.Helper()
		v, _ := b.Question("alice", id)
		h := v.Hold
		if h.By != "lead" || h.How != how || h.Since.IsZero() || h.Until.Before(h.Since) || h.Until.IsZero() {
			t.Fatalf("hold of %s: %+v, want %s", id, h, how)
		}
	}

	q := ask("Answered?", false)
	if q.Hold.By != "lead" || !q.Hold.Until.IsZero() {
		t.Fatalf("hold while held: %+v", q.Hold)
	}
	if _, err := m.AnswerQuestion(ctx, "alice", "lead", q.ID, json.RawMessage(`true`), ""); err != nil {
		t.Fatal(err)
	}
	check(q.ID, broker.HoldAnswered)

	q = ask("Forwarded?", false)
	if _, err := m.ForwardQuestion("alice", "lead", q.ID, ""); err != nil {
		t.Fatal(err)
	}
	check(q.ID, broker.HoldForwarded)
	// Answered by the human after the forward: the hold stays as it ended.
	if _, err := b.AnswerAsAgent(ctx, q.ID, "lead", "alice", json.RawMessage(`true`), ""); err != nil {
		t.Fatal(err)
	}
	check(q.ID, broker.HoldForwarded)

	q = ask("Nobody answers?", false)
	time.Sleep(150 * time.Millisecond)
	check(q.ID, broker.HoldTimeout)

	if q = ask("Direct?", true); q.Hold != (broker.Hold{}) {
		t.Fatalf("a question to the human has a hold: %+v", q.Hold)
	}
}
