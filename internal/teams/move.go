package teams

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// Move hands an unfinished spawned task to another agent of its team, as
// the user (marathon's rebalancing under usage pressure). The task ends as
// cancelled, pointing to its successor; a new task with the same work, tier
// and role starts on agent without asking again, since the user decided. A
// session already working on it is told to stop, push what it has and send
// the leader what is done: the successor is told to look for that work.
func (m *Manager) Move(principal, id, agent, why string) (Task, error) {
	agent, why = strings.TrimSpace(agent), cleanLine(why, 300)
	m.mu.Lock()
	old, ok := m.tasks[id]
	if !ok || old.Principal != principal || !holdsPlace(old) {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: no unfinished spawned task %s", ErrNotFound, id)
	}
	tm := m.teams[old.TeamID]
	if tm == nil {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s has no team", ErrNotFound, id)
	}
	t := tm.clone()
	switch {
	case old.Compare != "":
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s is part of an A/B comparison, which runs on fixed tiers", ErrInvalid, id)
	case agent == old.SpawnAgent:
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s already runs on %s", ErrInvalid, id, agent)
	case strings.HasPrefix(agent, "worker:") || !slices.Contains(t.Agents, agent):
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: %s is not one of team %s's agents (%s)", ErrInvalid, agent, t.Name, strings.Join(t.Agents, ", "))
	}
	if old.Role != "" && t.Playbook != nil {
		for _, r := range t.Playbook.Spec.Roles {
			if r.Name == old.Role && !slices.Contains(r.Agents, agent) {
				m.mu.Unlock()
				return Task{}, fmt.Errorf("%w: %s is not in role %s (%s)", ErrInvalid, agent, r.Name, strings.Join(r.Agents, ", "))
			}
		}
	}
	// End the old task first, so its place is free for the new one.
	before := *old
	now := time.Now()
	old.Status, old.Updated, old.FinishedAt = TaskCancelled, now, now
	m.saveTask(old)
	m.mu.Unlock()

	started := before.Status == TaskAssigned
	instructions := strings.TrimSpace(before.Instructions)
	if started {
		instructions += fmt.Sprintf("\n\nThis task moved here from %s's session (task %s), which had started on it. "+
			"That session was told to push what it has and send your leader what is done: look for its work before you start over.",
			before.SpawnAgent, before.ID)
	}
	next := &Task{Principal: before.Principal, From: before.From, FromAgent: before.FromAgent, Title: before.Title, Instructions: instructions,
		SpawnAgent: agent, Root: before.Root, Tier: before.Tier, EscalatedFrom: before.EscalatedFrom, Spec: before.Spec, Budget: before.Budget,
		Trial: before.Trial, ReviewOf: before.ReviewOf, MovedFrom: before.ID, Parent: before.Parent}
	nt, err := m.launch(t, next, before.Role, true, true)
	m.mu.Lock()
	if err != nil {
		// Put the old task back as it was: nothing was told to anyone yet.
		*old = before
		m.saveTask(old)
		m.mu.Unlock()
		return Task{}, fmt.Errorf("phei could not start the task on %s: %w", agent, err)
	}
	reason := ""
	if why != "" {
		reason = " (" + why + ")"
	}
	old.Result, old.MovedTo = fmt.Sprintf("moved to %s as task %s%s", agent, nt.ID, reason), nt.ID
	m.saveTask(old)
	if tk := m.tasks[nt.ID]; tk != nil {
		tk.Rule = strings.TrimSpace(before.Rule + " · moved from " + before.SpawnAgent)
		m.saveTask(tk)
		nt = *tk
	}
	// A review moved to another agent is still the review of its task.
	if rev := before.ReviewOf; rev != "" {
		if of := m.tasks[rev]; of != nil && of.Review == before.ID {
			of.Review = nt.ID
			m.saveTask(of)
		}
	}
	gone := *old
	m.mu.Unlock()

	if started && before.Assignee != "" {
		sys := spawnSession(t.ID)
		if _, err := m.b.OpenSession(sys, principal, "phei"); err == nil {
			_, _ = m.b.SendAgentMessage(sys, before.Assignee, broker.AgentMessage{Kind: broker.MsgNote, TaskID: before.ID,
				Text: fmt.Sprintf("Stop now: the user moved task %s (%s) to %s as task %s%s. Commit and push what you have, "+
					"send your leader in one message what is done and what is left, then end your session.", before.ID, before.Title, agent, nt.ID, reason)})
		}
	}
	m.tellLeader(gone, fmt.Sprintf("The user moved task %s (%s) from %s to %s; it goes on as task %s%s.",
		before.ID, before.Title, before.SpawnAgent, agent, nt.ID, reason))
	return nt, nil
}
