package teams

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// unbudgeted: lead delegates a task without a budget, w1 takes it.
func unbudgeted(t *testing.T) (*mailbox, *Manager, Task) {
	t.Helper()
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "w1", "sub")
	m.Join("alice", "w1", "", "lead", true)
	m.Join("alice", "sub", "", "lead", false)
	task, _ := m.Delegate("alice", "lead", "", "Port the API", "Port it.", TaskOpts{})
	if _, ok := m.NextTask(context.Background(), "w1", time.Second); !ok {
		t.Fatal("not taken")
	}
	return &mailbox{b: b}, m, task
}

// A task without a budget stops at its third compaction; resume lets it go
// on and allows three more.
func TestBreakerCompactions(t *testing.T) {
	mb, m, task := unbudgeted(t)
	if _, stop, _ := m.ReportUsage("alice", task.ID, Usage{Used: 1e9, Compactions: 2}); stop {
		t.Fatal("stopped at 2 compactions, or by tokens without a budget")
	}
	got, stop, _ := m.ReportUsage("alice", task.ID, Usage{Compactions: 3})
	if !stop || got.Breaker != "its context was compacted 3 times" || mb.count("lead", "was stopped: its context was compacted 3 times") != 1 {
		t.Fatalf("at 3: %+v %v %+v", got, stop, mb.log["lead"])
	}
	if _, stop, _ = m.ReportUsage("alice", task.ID, Usage{Compactions: 3}); !stop || mb.count("lead", "was stopped") != 1 {
		t.Fatal("not stopped any more, or told twice")
	}
	if _, err := m.Resume("alice", "sub", task.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member resumed it: %v", err)
	}
	if _, err := m.Resume("alice", "lead", task.ID); err != nil {
		t.Fatal(err)
	}
	if mb.count("w1", "go on after it was stopped") != 1 {
		t.Fatalf("worker not told: %+v", mb.log["w1"])
	}
	if _, stop, _ = m.ReportUsage("alice", task.ID, Usage{Compactions: 5}); stop {
		t.Fatal("stopped again before three more compactions")
	}
	if got, stop, _ = m.ReportUsage("alice", task.ID, Usage{Compactions: 6}); !stop {
		t.Fatalf("not stopped at 6: %+v", got)
	}
	if _, err := m.Resume("alice", "lead", "k_nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown task: %v", err)
	}
}

// The same command failing four times stops the task; the human lets it go on.
func TestBreakerFailingCommand(t *testing.T) {
	mb, m, task := unbudgeted(t)
	if _, stop, _ := m.ReportUsage("alice", task.ID, Usage{Failing: &Failing{Command: "go test ./...", Count: 3}}); stop {
		t.Fatal("stopped at 3 failures")
	}
	got, stop, _ := m.ReportUsage("alice", task.ID, Usage{Failing: &Failing{Command: "go test ./...", Count: 4}})
	if !stop || got.Breaker != "`go test ./...` failed 4 times" {
		t.Fatalf("at 4: %+v %v", got, stop)
	}
	q := budgetQuestion(t, mb.b)
	if q.Options[0].Label != "Let it go on" || !HumanOnly(q) {
		t.Fatalf("question %+v", q)
	}
	if _, err := mb.b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage(`"raise"`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "not resumed", func() bool { return m.Task(task.ID).Breaker == "" })
	if _, stop, _ = m.ReportUsage("alice", task.ID, Usage{Failing: &Failing{Command: "go test ./...", Count: 7}}); stop {
		t.Fatal("stopped again before four more failures")
	}
}

// Over its budget and tripped: resume waits for the budget.
func TestBreakerAndBudget(t *testing.T) {
	_, m, task := budgetTask(t)
	m.ReportUsage("alice", task.ID, Usage{Used: 2000, Compactions: 3})
	if _, err := m.Resume("alice", "lead", task.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("resumed over its budget: %v", err)
	}
	m.SetBudget("alice", "lead", task.ID, 5000)
	if _, stop, _ := m.ReportUsage("alice", task.ID, Usage{Used: 2000, Compactions: 3}); !stop {
		t.Fatal("a raised budget lifted the breaker")
	}
	if _, err := m.Resume("alice", "lead", task.ID); err != nil {
		t.Fatal(err)
	}
	if _, stop, _ := m.ReportUsage("alice", task.ID, Usage{Used: 2000, Compactions: 3}); stop {
		t.Fatal("still stopped")
	}
}
