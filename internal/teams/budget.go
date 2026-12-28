package teams

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/pkg/driver"
)

// Token budgets for team tasks (dateo/marathon#108). A task may carry a
// budget in tokens; whoever counts what its sessions used (marathon's
// broker, from its agents' usage reports) reports it with ReportUsage. At
// BudgetWarnAt the delegating session is told; at the budget the task is
// stopped: the reporter interrupts its sessions, the delegator is told, and
// the human is asked whether to raise the budget, cancel the task or leave
// it to the leader. SetBudget raises (or lowers) it and lets the task go on.

const (
	// BudgetWarnAt is the share of its budget at which a task's delegator is warned.
	BudgetWarnAt = 0.8
	// BudgetMax caps a budget, against typos.
	BudgetMax int64 = 10_000_000_000

	BudgetWarned  = "warned"
	BudgetStopped = "stopped"

	budgetRaise = "raise"
	budgetDrop  = "cancel"
	budgetLeave = "leader"
)

func checkBudget(n int64) error {
	if n < 0 || n > BudgetMax {
		return fmt.Errorf("%w: a budget is 0 (none) to %d tokens", ErrInvalid, BudgetMax)
	}
	return nil
}

// budgetState is what a task with budget and used tokens is in.
func budgetState(budget, used int64) string {
	switch {
	case budget <= 0:
		return ""
	case used >= budget:
		return BudgetStopped
	case float64(used) >= BudgetWarnAt*float64(budget):
		return BudgetWarned
	}
	return ""
}

func budgetSession(team string) string { return "phei-budget-" + team }

// tokens writes n as "180k" or "1.2M".
func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1_000:
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprint(n)
}

// Usage is what a task's sessions did, as whoever runs them counts it: the
// tokens they used, how often their context was compacted, and the command
// that failed most often.
type Usage struct {
	Used        int64    `json:"used"`
	Compactions int      `json:"compactions"`
	Failing     *Failing `json:"failing,omitempty"`
}

// Failing is a command that failed Count times in one session.
type Failing struct {
	Command string `json:"command"`
	Count   int    `json:"count"`
}

// ReportUsage records what task id's sessions did. stop says the task is
// over its budget or a circuit breaker stopped it (breaker.go): the reporter
// should interrupt its sessions. The delegator is told once per step
// (warned, stopped, tripped), not on every report.
func (m *Manager) ReportUsage(principal, id string, u Usage) (task Task, stop bool, err error) {
	if u.Used < 0 || u.Compactions < 0 || u.Failing != nil && u.Failing.Count < 0 {
		return Task{}, false, fmt.Errorf("%w: counts are not negative", ErrInvalid)
	}
	if u.Failing != nil {
		u.Failing.Command = cleanLine(u.Failing.Command, 200)
		if u.Failing.Command == "" || u.Failing.Count == 0 {
			u.Failing = nil
		}
	}
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || t.Principal != principal {
		m.mu.Unlock()
		return Task{}, false, fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	if t.Status != TaskAssigned {
		m.mu.Unlock()
		return *t, false, nil
	}
	was, now := t.BudgetState, budgetState(t.Budget, u.Used)
	if now == BudgetWarned && was == BudgetStopped {
		now = BudgetStopped // stays stopped until the budget is raised
	}
	t.BudgetUsed, t.BudgetState = u.Used, now
	t.Compactions, t.Failing = u.Compactions, u.Failing
	tripped := t.Breaker == "" && m.trip(t)
	if was != now || tripped {
		t.Updated = time.Now()
	}
	m.saveTask(t)
	task = *t
	m.mu.Unlock()
	stop = task.BudgetState == BudgetStopped || task.Breaker != ""
	if tripped {
		m.tellDelegator(task, fmt.Sprintf("Task %s (%s) was stopped: %s. That is often a task too big for one session, or a loop "+
			"that more turns will not fix. Split it into smaller tasks, cancel it, or let it go on with team_task (action resume); "+
			"the user was asked too.", task.ID, task.Title, task.Breaker))
		m.askStopped(task, fmt.Sprintf("Task %s of team %%s was stopped: %s.", task.ID, task.Breaker),
			"Let it go on", func() { _, _ = m.Resume(task.Principal, "", task.ID) })
	}
	if was == now {
		return task, stop, nil
	}
	share := int(100 * float64(u.Used) / float64(task.Budget))
	switch now {
	case BudgetWarned:
		m.tellDelegator(task, fmt.Sprintf("Task %s (%s) used %d %% of its budget: %s of %s tokens. At 100 %% it is stopped; "+
			"raise it with team_task (action budget) if it needs more.", task.ID, task.Title, share, tokens(u.Used), tokens(task.Budget)))
	case BudgetStopped:
		m.tellDelegator(task, fmt.Sprintf("Task %s (%s) used its budget: %s of %s tokens. Its session was stopped. "+
			"Raise the budget with team_task (action budget) to let it go on, or cancel it; the user was asked too.",
			task.ID, task.Title, tokens(u.Used), tokens(task.Budget)))
		raised := task.Budget + task.Budget/2
		m.askStopped(task, fmt.Sprintf("Task %s of team %%s used its token budget (%s of %s) and was stopped.",
			task.ID, tokens(task.BudgetUsed), tokens(task.Budget)),
			"Raise it to "+tokens(raised)+" and go on", func() { _, _ = m.SetBudget(task.Principal, "", task.ID, raised) })
	}
	return task, stop, nil
}

// tellDelegator sends a note about task to the session that handed it on.
func (m *Manager) tellDelegator(task Task, text string) {
	from := task.Assignee
	if from == "" {
		from = task.From
	}
	_, _ = m.b.SendAgentMessage(from, task.From, broker.AgentMessage{Kind: broker.MsgNote, TaskID: task.ID, Text: text})
}

// askStopped asks the human what to do with a stopped task: go on (goOn),
// cancel it, or leave it to the leader. why holds %s for the team's name.
func (m *Manager) askStopped(task Task, why, goOnLabel string, goOn func()) {
	t := m.team(task.TeamID)
	sys := budgetSession(t.ID)
	err := func() error {
		if _, err := m.b.OpenSession(sys, task.Principal, "phei"); err != nil {
			return err
		}
		q, err := m.b.Ask(context.Background(), sys, broker.AskRequest{
			Prompt: fmt.Sprintf(why, t.Name) + " " + task.Title + "\n\nWhat now?",
			Kind:   driver.KindChoice, Timeout: m.SpawnWait,
			Options: []driver.Option{
				{ID: budgetRaise, Label: goOnLabel},
				{ID: budgetDrop, Label: "Cancel the task"},
				{ID: budgetLeave, Label: "Leave it to the leader"},
			},
		})
		if err != nil {
			return err
		}
		go func() {
			got, err := m.b.Await(context.Background(), sys, q.ID, m.SpawnWait+time.Minute)
			if err != nil || got.Answer == nil {
				return // the leader decides
			}
			var choice string
			_ = json.Unmarshal(got.Answer.Value, &choice)
			switch choice {
			case budgetRaise:
				goOn()
			case budgetDrop:
				m.cancelOverBudget(task.ID)
			}
		}()
		return nil
	}()
	if err != nil {
		m.tellDelegator(task, "phei could not ask the user about task "+task.ID+": "+err.Error())
	}
}

// SetBudget gives task id a new budget: from its delegator or the team's
// leader (sid), or from the human (sid ""). A stopped task goes on, and its
// worker is told.
func (m *Manager) SetBudget(principal, sid, id string, budget int64) (Task, error) {
	if err := checkBudget(budget); err != nil {
		return Task{}, err
	}
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || t.Principal != principal {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	team, from := t.TeamID, t.From
	m.mu.Unlock()
	if sid != "" && sid != from && m.team(team).Leader() != sid {
		return Task{}, fmt.Errorf("%w: only the team leader or the task's delegator can change its budget", ErrForbidden)
	}
	m.mu.Lock()
	if t.Status == TaskDone || t.Status == TaskFailed || t.Status == TaskCancelled {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s is %s", ErrInvalid, id, t.Status)
	}
	if budget > 0 && budget <= t.BudgetUsed {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s already used %s tokens; give it more than that", ErrInvalid, id, tokens(t.BudgetUsed))
	}
	was := t.BudgetState
	t.Budget, t.BudgetState, t.Updated = budget, budgetState(budget, t.BudgetUsed), time.Now()
	if t.Breaker != "" {
		was = "" // still stopped by a breaker: the worker goes on only after resume
	}
	m.saveTask(t)
	task := *t
	m.mu.Unlock()
	if was == BudgetStopped && task.Assignee != "" {
		by := "The user"
		if sid != "" {
			by = m.Label(sid)
		}
		limit := "no limit"
		if budget > 0 {
			limit = tokens(budget) + " tokens"
		}
		from := sid
		if from == "" {
			from = task.From
		}
		_, _ = m.b.SendAgentMessage(from, task.Assignee, broker.AgentMessage{Kind: broker.MsgNote, TaskID: id,
			Text: fmt.Sprintf("%s raised the budget of task %s (%s) to %s (%s used). Carry on where you stopped.",
				by, id, task.Title, limit, tokens(task.BudgetUsed))})
	}
	return task, nil
}

// cancelOverBudget cancels a task the human gave up on, and tells its worker and delegator.
func (m *Manager) cancelOverBudget(id string) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || t.Status != TaskAssigned && t.Status != TaskOpen {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	t.Status, t.Result, t.Updated, t.FinishedAt = TaskCancelled, "cancelled by the user after it was stopped", now, now
	m.saveTask(t)
	task := *t
	m.mu.Unlock()
	if task.Assignee != "" {
		_, _ = m.b.SendAgentMessage(task.From, task.Assignee, broker.AgentMessage{Kind: broker.MsgNote, TaskID: id,
			Text: fmt.Sprintf("The user cancelled task %s (%s) after it was stopped. Stop working on it.", id, task.Title)})
	}
	m.tellDelegator(task, fmt.Sprintf("The user cancelled task %s (%s) after it was stopped.", id, task.Title))
}
