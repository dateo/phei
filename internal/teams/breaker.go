package teams

import (
	"fmt"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// Circuit breakers for team tasks (dateo/marathon#108), with or without a
// budget: a task stops when its sessions' context was compacted
// CompactLimit times (the task outgrows one session), or one command failed
// FailLimit times (a loop more turns will not fix). Resume lets it go on and
// allows as many again.

// trip sets t.Breaker when a breaker's limit is reached. Call with m.mu held.
func (m *Manager) trip(t *Task) bool {
	switch {
	case m.CompactLimit > 0 && t.Compactions >= m.CompactLimit+t.CompactAllow:
		t.Breaker = fmt.Sprintf("its context was compacted %d times", t.Compactions)
	case m.FailLimit > 0 && t.Failing != nil && t.Failing.Count >= m.FailLimit+t.FailAllow:
		t.Breaker = fmt.Sprintf("`%s` failed %d times", t.Failing.Command, t.Failing.Count)
	default:
		return false
	}
	return true
}

// Resume lets a task a breaker stopped go on: from its delegator or the
// team's leader (sid), or from the human (sid ""). The breakers allow as
// many compactions and failures again; the worker is told.
func (m *Manager) Resume(principal, sid, id string) (Task, error) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || t.Principal != principal {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	team, from := t.TeamID, t.From
	m.mu.Unlock()
	if sid != "" && sid != from && m.team(team).Leader() != sid {
		return Task{}, fmt.Errorf("%w: only the team leader or the task's delegator can resume it", ErrForbidden)
	}
	m.mu.Lock()
	switch {
	case t.Status != TaskAssigned:
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s is %s", ErrInvalid, id, t.Status)
	case t.Breaker == "":
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s was not stopped by a breaker", ErrInvalid, id)
	case t.BudgetState == BudgetStopped:
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s is also over its budget; raise it first (action budget)", ErrInvalid, id)
	}
	why := t.Breaker
	t.Breaker, t.CompactAllow, t.Updated = "", t.Compactions, time.Now()
	if t.Failing != nil {
		t.FailAllow = t.Failing.Count
	}
	m.saveTask(t)
	task := *t
	m.mu.Unlock()
	if task.Assignee != "" {
		by, from := "The user", task.From
		if sid != "" {
			by, from = m.Label(sid), sid
		}
		_, _ = m.b.SendAgentMessage(from, task.Assignee, broker.AgentMessage{Kind: broker.MsgNote, TaskID: id,
			Text: fmt.Sprintf("%s let task %s (%s) go on after it was stopped (%s). Carry on, and take another approach if the "+
				"same thing keeps failing.", by, id, task.Title, why)})
	}
	return task, nil
}
