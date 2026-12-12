package teams

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// budgetTask: lead delegates a task with a budget of 1000 tokens, w1 takes it.
func budgetTask(t *testing.T) (*broker.Broker, *Manager, Task) {
	t.Helper()
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "w1", "sub")
	m.Join("alice", "w1", "", "lead", true)
	m.Join("alice", "sub", "", "lead", false)
	if _, err := m.Delegate("alice", "lead", "", "Big", "x", TaskOpts{Budget: -1}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a negative budget: %v", err)
	}
	task, err := m.Delegate("alice", "lead", "", "Port the API", "Port it.", TaskOpts{Budget: 1000})
	if err != nil || task.Budget != 1000 {
		t.Fatalf("%+v %v", task, err)
	}
	if got, ok := m.NextTask(context.Background(), "w1", time.Second); !ok || !strings.Contains(taskText(got, "lead"), "Budget: 1k tokens") {
		t.Fatalf("taken: %+v %v", got, ok)
	}
	return b, m, task
}

// mailbox keeps the messages it took, so a test can count them more than once.
type mailbox struct {
	b   *broker.Broker
	log map[string][]broker.Message
}

func (mb *mailbox) count(sid, about string) int {
	if mb.log == nil {
		mb.log = map[string][]broker.Message{}
	}
	mb.log[sid] = append(mb.log[sid], messages(mb.b, sid)...)
	n := 0
	for _, msg := range mb.log[sid] {
		if strings.Contains(msg.Text, about) {
			n++
		}
	}
	return n
}

func budgetQuestion(t *testing.T, b *broker.Broker) broker.QuestionView {
	t.Helper()
	var q broker.QuestionView
	eventually(t, "no budget question", func() bool {
		qs, _ := b.Inbox("alice")
		for _, x := range qs {
			if x.Status == broker.StatusPending && strings.HasPrefix(x.SessionID, "phei-budget-") {
				q = x
				return true
			}
		}
		return false
	})
	return q
}

// The done-when of dateo/marathon#108 on phei's side: the leader is warned
// at 80 %, the task stops at 100 % (once told, the stop stays until the
// budget is raised), and the human's raise lets it go on.
func TestBudgetWarnsStopsAndRaises(t *testing.T) {
	b, m, task := budgetTask(t)
	mb := &mailbox{b: b}
	if _, stop, _ := m.ReportUsage("alice", task.ID, Usage{Used: 500}); stop || mb.count("lead", "") != 0 {
		t.Fatal("at 50 %: stopped or told")
	}
	if _, _, err := m.ReportUsage("bob", task.ID, Usage{Used: 500}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another user's task: %v", err)
	}
	got, stop, _ := m.ReportUsage("alice", task.ID, Usage{Used: 820})
	if stop || got.BudgetState != BudgetWarned {
		t.Fatalf("at 82 %%: %+v %v", got, stop)
	}
	m.ReportUsage("alice", task.ID, Usage{Used: 850})
	if n := mb.count("lead", "used 82 % of its budget"); n != 1 {
		t.Fatalf("the leader got %d warnings", n)
	}
	got, stop, _ = m.ReportUsage("alice", task.ID, Usage{Used: 1200})
	if !stop || got.BudgetState != BudgetStopped || mb.count("lead", "used its budget: 1k of 1k") != 1 {
		t.Fatalf("at 120 %%: %+v %v %+v", got, stop, mb.log["lead"])
	}
	if _, stop, _ = m.ReportUsage("alice", task.ID, Usage{Used: 1250}); !stop {
		t.Fatal("a stopped task went on before its budget was raised")
	}
	if _, err := m.SetBudget("alice", "sub", task.ID, 5000); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member raised it: %v", err)
	}
	if _, err := m.SetBudget("alice", "lead", task.ID, 1100); !errors.Is(err, ErrInvalid) {
		t.Fatalf("raised below what it used: %v", err)
	}

	q := budgetQuestion(t, b)
	if !strings.Contains(q.Prompt, "Port the API") || len(q.Options) != 3 || q.Options[0].ID != budgetRaise || !HumanOnly(q) {
		t.Fatalf("question %+v", q)
	}
	if _, err := b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage(`"raise"`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "not raised", func() bool { return m.Task(task.ID).Budget == 1500 })
	if v := m.Task(task.ID); v.BudgetState != BudgetWarned {
		t.Fatalf("after the raise: %+v", v)
	}
	if mb.count("w1", "raised the budget of task "+task.ID) != 1 {
		t.Fatalf("worker not told: %+v", mb.log["w1"])
	}
	if _, stop, _ = m.ReportUsage("alice", task.ID, Usage{Used: 1300}); stop {
		t.Fatal("stopped again under the new budget")
	}
}

func TestBudgetCancelAndLeader(t *testing.T) {
	b, m, task := budgetTask(t)
	mb := &mailbox{b: b}
	m.ReportUsage("alice", task.ID, Usage{Used: 1000})
	q := budgetQuestion(t, b)
	if _, err := b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage(`"cancel"`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "not cancelled", func() bool { return m.Task(task.ID).Status == TaskCancelled })
	if mb.count("w1", "Stop working on it") != 1 {
		t.Fatalf("worker not told: %+v", mb.log["w1"])
	}
	if _, stop, _ := m.ReportUsage("alice", task.ID, Usage{Used: 2000}); stop {
		t.Fatal("a cancelled task is no longer stopped by its budget")
	}

	// The leader raises another task itself; no budget at all also works.
	_, m2, t2 := budgetTask(t)
	m2.ReportUsage("alice", t2.ID, Usage{Used: 1000})
	if v, err := m2.SetBudget("alice", "lead", t2.ID, 0); err != nil || v.BudgetState != "" {
		t.Fatalf("no budget: %+v %v", v, err)
	}
	if _, stop, _ := m2.ReportUsage("alice", t2.ID, Usage{Used: 99999}); stop {
		t.Fatal("a task without budget stopped")
	}
}
