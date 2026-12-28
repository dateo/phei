package teams

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// Tasks for the leader: the human gives a standing team a task (Assign), its
// leader splits it with team_spawn and team_task, and the tasks it hands out
// meanwhile carry the lead task as their Parent. With no leader session, phei
// starts the leader agent for it, in a worktree of the folder the human gave;
// that session takes the lead, pinned. The outcome reaches the human as a
// report.

// Assign gives team's leader a task from the human. root is the folder
// (a git repository) to start the leader in when no leader session runs.
func (m *Manager) Assign(principal, team, title string, spec *TaskSpec, root string) (Task, error) {
	title, root = strings.TrimSpace(title), strings.TrimSpace(root)
	spec, err := spec.clean()
	if err != nil {
		return Task{}, err
	}
	if title == "" || spec == nil {
		return Task{}, fmt.Errorf("%w: a task for the leader needs a title, a goal and done_when", ErrInvalid)
	}
	m.mu.Lock()
	tp := m.find(principal, team)
	var t Team
	if tp != nil {
		t = tp.clone()
	}
	m.mu.Unlock()
	switch {
	case tp == nil:
		return Task{}, fmt.Errorf("%w: team %q", ErrNotFound, team)
	case !t.Standing():
		return Task{}, fmt.Errorf("%w: only a standing team takes tasks for its leader", ErrInvalid)
	}
	now := time.Now()
	task := &Task{ID: newID("k"), TeamID: t.ID, Principal: principal, Title: title, Instructions: instructionsWith("", spec),
		Spec: spec, Lead: true, Created: now, Updated: now}
	leader := t.Leader()
	if s, ok := m.session(principal, leader); leader != "" && ok && m.alive(s) {
		task.To, task.Status = leader, TaskOpen
		m.addTask(task)
		m.fromHuman(*task, leader, leadText(*task, t.Name, true))
		return *task, nil
	}
	agent := t.LeaderAgent
	if agent == "" {
		if i := slices.IndexFunc(t.Agents, func(a string) bool { return !strings.HasPrefix(a, "worker:") }); i >= 0 {
			agent = t.Agents[i]
		}
	}
	switch {
	case agent == "":
		return Task{}, fmt.Errorf("%w: team %s has no agent that can lead", ErrInvalid, t.Name)
	case m.Spawner == nil:
		return Task{}, fmt.Errorf("%w: no session leads team %s, and this phei cannot start one (no spawner configured)", ErrInvalid, t.Name)
	case !strings.HasPrefix(root, "/"):
		return Task{}, fmt.Errorf("%w: no session leads team %s: give the folder (a git repository) to start %s in", ErrInvalid, t.Name, agent)
	}
	task.SpawnAgent, task.Root, task.Status = agent, root, TaskSpawning
	m.addTask(task)
	go m.startSpawn(task.ID)
	return *task, nil
}

func (m *Manager) addTask(task *Task) {
	m.mu.Lock()
	m.tasks[task.ID] = task
	m.saveTask(task)
	m.signal()
	m.mu.Unlock()
}

// leadText is the lead task as its leader gets it; running tells a leader
// session that has it as a message rather than as its first prompt.
func leadText(t Task, team string, running bool) string {
	take := ""
	if running {
		take = fmt.Sprintf("Take it with team_task (action take, task %s). ", t.ID)
	}
	return fmt.Sprintf("Task %s from the human for team %s, which you lead: %s\n\n%s\n\n%sSplit it across the team: "+
		"team_spawn and team_task (delegate) while you work on it link those tasks to this one. Merge their results, "+
		"then report with team_task (action done or failed, task %s) and a report: summary, branch, commit, changed, "+
		"verified (the check you ran) with its output as evidence, and open_questions. The human gets your report.",
		t.ID, team, t.Title, t.Instructions, take, t.ID)
}

// fromHuman sends sid a message about task on the human's behalf.
func (m *Manager) fromHuman(task Task, sid, text string) {
	sys := spawnSession(task.TeamID)
	if _, err := m.b.OpenSession(sys, task.Principal, "phei"); err != nil {
		return
	}
	_, _ = m.b.SendAgentMessage(sys, sid, broker.AgentMessage{Kind: broker.MsgTask, TaskID: task.ID, Text: text})
}

// reportLead tells the human how their task for the leader ended.
func (m *Manager) reportLead(task Task) {
	sys := spawnSession(task.TeamID)
	if _, err := m.b.OpenSession(sys, task.Principal, "phei"); err != nil {
		return
	}
	title := fmt.Sprintf("Team %s: %s %s", m.team(task.TeamID).Name, task.Title, task.Status)
	_, _ = m.b.Report(context.Background(), sys, title, cmpOr(task.Result, task.Status), "normal")
}

// leadTaskOf is the lead task sid works on, the one it took last; "" for none. m.mu held.
func (m *Manager) leadTaskOf(sid string) string {
	var best *Task
	for _, t := range m.tasks {
		if t.Lead && t.Status == TaskAssigned && t.Assignee == sid && (best == nil || t.TakenAt.After(best.TakenAt)) {
			best = t
		}
	}
	if best == nil {
		return ""
	}
	return best.ID
}

// holdsPlace tells a spawned task that counts against its team's spawn
// limit: a lead task's session is the leader, not one of its places.
func holdsPlace(t *Task) bool { return unfinishedSpawn(t) && !t.Lead }

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Start has the human start a session on agent for an open task nobody
// took: the task becomes a spawned one, without asking, in a worktree of
// root ("" for the root its delegator works in, or its own). A lead task
// started this way makes the session the team's leader.
func (m *Manager) Start(principal, id, agent, root string) (Task, error) {
	agent, root = strings.TrimSpace(agent), strings.TrimSpace(root)
	m.mu.Lock()
	tk, ok := m.tasks[id]
	if !ok || tk.Principal != principal || tk.Status != TaskOpen || tk.Assignee != "" {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: no open task %s that nobody took", ErrNotFound, id)
	}
	tm := m.teams[tk.TeamID]
	if tm == nil {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s has no team", ErrNotFound, id)
	}
	t, task := tm.clone(), *tk
	m.mu.Unlock()
	switch {
	case !t.Standing():
		return Task{}, fmt.Errorf("%w: only a standing team's tasks start sessions", ErrInvalid)
	case m.Spawner == nil:
		return Task{}, fmt.Errorf("%w: this phei cannot start sessions (no spawner configured)", ErrInvalid)
	}
	if agent == "" && task.Lead {
		agent = t.LeaderAgent
	}
	if agent == "" {
		return Task{}, fmt.Errorf("%w: name one of team %s's agents (%s)", ErrInvalid, t.Name, strings.Join(t.Agents, ", "))
	}
	if strings.HasPrefix(agent, "worker:") || !slices.Contains(t.Agents, agent) {
		return Task{}, fmt.Errorf("%w: %s is not one of team %s's agents (%s)", ErrInvalid, agent, t.Name, strings.Join(t.Agents, ", "))
	}
	if root == "" {
		root = cmpOr(m.InfoOf(task.From).GitRoot, task.Root)
	}
	if !strings.HasPrefix(root, "/") {
		return Task{}, fmt.Errorf("%w: give the folder (a git repository) to start %s in", ErrInvalid, agent)
	}
	m.mu.Lock()
	if tk.Status != TaskOpen || tk.Assignee != "" {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s changed; try again", ErrInvalid, id)
	}
	tk.SpawnAgent, tk.Root, tk.To, tk.Status, tk.Updated = agent, root, "", TaskSpawning, time.Now()
	m.saveTask(tk)
	out := *tk
	m.mu.Unlock()
	go m.startSpawn(id)
	return out, nil
}
