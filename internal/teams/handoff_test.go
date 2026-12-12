package teams

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// TestStructuredHandoff: a task delegated with a spec carries it and its text;
// done needs the check that was run; the leader gets the rendered report.
func TestStructuredHandoff(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "w1")
	m.Join("alice", "w1", "", "lead", true)

	if _, err := m.Delegate("alice", "lead", "", "Index", "", TaskOpts{Spec: &TaskSpec{Goal: "Add an index"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a spec without done_when: %v", err)
	}
	spec := &TaskSpec{Goal: "  Add a users.email index  ", Scope: []string{"shop/db", " "}, Constraints: []string{"no downtime"},
		DoneWhen: "go test ./db/... passes"}
	task, err := m.Delegate("alice", "lead", "", "Index", "", TaskOpts{Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if task.Spec == nil || task.Spec.Goal != "Add a users.email index" || len(task.Spec.Scope) != 1 ||
		!strings.Contains(task.Instructions, "Done when: go test ./db/... passes") || !strings.Contains(task.Instructions, "- no downtime") {
		t.Fatalf("task %+v %+v", task, task.Spec)
	}
	if _, ok := m.NextTask(context.Background(), "w1", time.Second); !ok {
		t.Fatal("not taken")
	}
	if _, err := m.Complete("w1", task.ID, true, "", &TaskReport{Summary: "Added it"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("done without the check: %v", err)
	}
	if _, err := m.Complete("w1", task.ID, true, "", &TaskReport{Verified: "go test"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a report without a summary: %v", err)
	}
	done, err := m.Complete("w1", task.ID, true, "", &TaskReport{Summary: "Added the index", Branch: "db", Commit: "abc123",
		Changed: []string{"db/migrations/0042.sql"}, Verified: "go test ./db/...", Evidence: "ok  shop/db 0.4s",
		OpenQuestions: []string{"Backfill now or at night?"}})
	if err != nil || done.Status != TaskDone || done.Report == nil || done.Report.Commit != "abc123" {
		t.Fatalf("done: %+v %v", done, err)
	}
	res := messages(b, "lead")
	if len(res) != 1 || res[0].Kind != broker.MsgResult {
		t.Fatalf("leader got %+v", res)
	}
	for _, want := range []string{"Added the index", "Where: db abc123", "Verified: go test ./db/...", "ok  shop/db", "- Backfill now or at night?"} {
		if !strings.Contains(res[0].Text, want) || !strings.Contains(done.Result, want) {
			t.Errorf("result lacks %q:\n%s", want, res[0].Text)
		}
	}
}

// A failed task needs no check, only why; a task without a spec needs none either.
func TestReportRules(t *testing.T) {
	if _, err := (&TaskReport{Summary: "Blocked on the API key"}).clean(false, &TaskSpec{DoneWhen: "x"}); err != nil {
		t.Fatalf("failed without a check: %v", err)
	}
	if _, err := (&TaskReport{Summary: "Done"}).clean(true, nil); err != nil {
		t.Fatalf("done without a spec: %v", err)
	}
	long := make([]string, handoffItems+1)
	for i := range long {
		long[i] = "x"
	}
	if _, err := (&TaskReport{Summary: "s", Changed: long}).clean(false, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("too many items: %v", err)
	}
	r, _ := (&TaskReport{Summary: "s", Evidence: strings.Repeat("y", handoffEvidence+50)}).clean(false, nil)
	if len(r.Evidence) > handoffEvidence+len("…") {
		t.Fatalf("evidence not trimmed: %d", len(r.Evidence))
	}
}
