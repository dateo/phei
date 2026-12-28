package teams

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTailOf(t *testing.T) {
	if got := tailOf("short", 10); got != "short" {
		t.Fatalf("short: %q", got)
	}
	// A cut inside a rune starts at the next one.
	if got := tailOf("aé"+strings.Repeat("b", 4), 5); got != "bbbb" {
		t.Fatalf("cut: %q", got)
	}
}

// TestRecordCheckIsTheUsers: another user can't check a user's task.
func TestRecordCheckIsTheUsers(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "w1")
	m.Join("alice", "w1", "", "lead", true)
	task, _ := m.Delegate("alice", "lead", "", "Add an index", "x", TaskOpts{})
	m.NextTask(t.Context(), "w1", time.Second)
	m.Complete("w1", task.ID, true, "done", nil)
	if _, err := m.RecordCheck("bob", task.ID, TaskCheck{State: CheckPass}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob checked alice's task: %v", err)
	}
	if got, err := m.RecordCheck("alice", task.ID, TaskCheck{State: CheckNotRunnable}); err != nil || got.Check.State != CheckNotRunnable || got.Check.Ran.IsZero() {
		t.Fatalf("alice: %+v %v", got.Check, err)
	}
}
