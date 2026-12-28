package teams

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/pkg/driver"
)

// Leader spawning: the leader of a standing team starts interactive sessions
// on the team's agents through the stack's spawner, each working on a task
// of its own in a git worktree of the leader's repository. Per team, the
// human is asked first (SpawnAsk, the default) or not (SpawnFree), and at
// most Max spawned tasks are unfinished at a time. The approval is the
// human's alone: it is asked under a session of phei's own that is in no
// team, so no leader can answer or forward it.

// Spawn modes.
const (
	SpawnAsk  = "ask"
	SpawnFree = "free"
)

// spawnMaxLimit caps SpawnPolicy.Max.
const spawnMaxLimit = 20

// SpawnPolicy is how a team's leader may start sessions.
type SpawnPolicy struct {
	Mode string `json:"mode"`
	Max  int    `json:"max"`
}

func (p SpawnPolicy) withDefaults() SpawnPolicy {
	if p.Mode == "" {
		p.Mode = SpawnAsk
	}
	if p.Max == 0 {
		p.Max = 3
	}
	return p
}

func (p SpawnPolicy) check() error {
	if p.Mode != SpawnAsk && p.Mode != SpawnFree {
		return fmt.Errorf("%w: spawn mode is %q or %q", ErrInvalid, SpawnAsk, SpawnFree)
	}
	if p.Max < 1 || p.Max > spawnMaxLimit {
		return fmt.Errorf("%w: spawn max is 1 to %d", ErrInvalid, spawnMaxLimit)
	}
	return nil
}

// Model tiers a spawned session can run on. The stack maps each to a model and
// effort; the leader picks the cheapest that can do the task reliably and tries
// a failed task again one tier up.
const (
	TierSmall   = "small"
	TierDefault = "default"
	TierLarge   = "large"
)

// SpawnTiers in ascending order.
var SpawnTiers = []string{TierSmall, TierDefault, TierLarge}

// SpawnOpts are Spawn's optional choices: the tier (empty: the agent's
// default) and the failed task of the same team the new one tries again.
type SpawnOpts struct {
	Tier          string
	EscalatedFrom string
	Spec          *TaskSpec // the structured task (handoff.go)
	Budget        int64     // tokens; 0 none (budget.go)
	Compare       string    // the A/B comparison it is part of (compare.go)
}

// SpawnRequest asks the spawner to start a session of Agent for team Team
// working on task Task, with Prompt as its first message, in a new git
// worktree of Root.
type SpawnRequest struct {
	Agent  string `json:"agent"`
	Team   string `json:"team"`
	Task   string `json:"task"`
	Prompt string `json:"prompt"`
	Root   string `json:"root"`
	// Title is the task's title: the stack names the session after it.
	Title string `json:"title,omitempty"`
	// Tier is the model tier to start the session on; empty is the agent's default.
	Tier string `json:"tier,omitempty"`
}

// SpawnFunc starts the session; an error means it was not started.
type SpawnFunc func(context.Context, SpawnRequest) error

// HTTPSpawner POSTs the request as JSON to url, with token as bearer; any
// 2xx means the session was started. client nil is http.DefaultClient.
func HTTPSpawner(url, token string, client *http.Client) SpawnFunc {
	if client == nil {
		client = http.DefaultClient
	}
	return func(ctx context.Context, r SpawnRequest) error {
		body, _ := json.Marshal(r)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return fmt.Errorf("spawner: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		return nil
	}
}

// spawnSession is the session phei asks a team's spawn approvals under.
func spawnSession(team string) string { return "phei-spawn-" + team }

// HumanOnly tells a question only the human may answer, never an agent's
// token: a spawn approval, or what to do with a task over its budget.
func HumanOnly(q broker.QuestionView) bool {
	return strings.HasPrefix(q.SessionID, "phei-spawn-") || strings.HasPrefix(q.SessionID, "phei-budget-")
}

// unfinishedSpawn tells a spawned task that holds one of its team's places.
func unfinishedSpawn(t *Task) bool {
	return t.SpawnAgent != "" && (t.Status == TaskApproval || t.Status == TaskSpawning || t.Status == TaskAssigned)
}

// Spawn has the leader sid of a standing team start a session of agent on
// a new task. It returns at once; the human's approval (SpawnAsk) and the
// start happen in the background, and a failure reaches the leader as the
// task's result.
func (m *Manager) Spawn(principal, sid, agent, title, instructions string, opts SpawnOpts) (Task, error) {
	title, instructions, agent = strings.TrimSpace(title), strings.TrimSpace(instructions), strings.TrimSpace(agent)
	spec, err := opts.Spec.clean()
	if err != nil {
		return Task{}, err
	}
	instructions = instructionsWith(instructions, spec)
	if title == "" || instructions == "" {
		return Task{}, fmt.Errorf("%w: a task needs a title and instructions or a spec", ErrInvalid)
	}
	if err := checkBudget(opts.Budget); err != nil {
		return Task{}, err
	}
	if opts.Tier == TierDefault {
		opts.Tier = ""
	}
	if opts.Tier != "" && !slices.Contains(SpawnTiers, opts.Tier) {
		return Task{}, fmt.Errorf("%w: tier is one of %s", ErrInvalid, strings.Join(SpawnTiers, ", "))
	}
	if m.Spawner == nil {
		return Task{}, fmt.Errorf("%w: this phei cannot start sessions (no spawner configured)", ErrInvalid)
	}
	t, ok := m.TeamOf(sid)
	if !ok || !t.Standing() || t.Leader() != sid {
		return Task{}, fmt.Errorf("%w: only the leader of a standing team can start sessions", ErrForbidden)
	}
	if strings.HasPrefix(agent, "worker:") || !slices.Contains(t.Agents, agent) {
		return Task{}, fmt.Errorf("%w: %s is not one of team %s's agents (%s)", ErrInvalid, agent, t.Name, strings.Join(t.Agents, ", "))
	}
	root := m.InfoOf(sid).GitRoot
	if root == "" {
		return Task{}, fmt.Errorf("%w: the spawned session works in a git worktree of your repository; start the leader in a repository", ErrInvalid)
	}
	if opts.EscalatedFrom != "" {
		from := m.Task(opts.EscalatedFrom)
		if from.ID == "" || from.TeamID != t.ID || from.Status != TaskFailed {
			return Task{}, fmt.Errorf("%w: escalated_from must be a failed task of team %s", ErrInvalid, t.Name)
		}
	}
	policy := t.Spawn.withDefaults()
	m.failVanished(t.ID)
	s, _ := m.session(principal, sid)
	now := time.Now()
	task := &Task{ID: newID("k"), TeamID: t.ID, Principal: principal, From: sid, FromAgent: s.Agent,
		Title: title, Instructions: instructions, Status: TaskSpawning, SpawnAgent: agent, Root: root,
		Tier: opts.Tier, EscalatedFrom: opts.EscalatedFrom, Spec: spec, Budget: opts.Budget, Compare: opts.Compare, Created: now, Updated: now}
	if policy.Mode == SpawnAsk {
		task.Status = TaskApproval
	}
	m.mu.Lock()
	n := 0
	for _, other := range m.tasks {
		if other.TeamID == t.ID && unfinishedSpawn(other) {
			n++
		}
	}
	if n >= policy.Max {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: team %s already has %d of %d spawned sessions unfinished; wait for a result", ErrInvalid, t.Name, n, policy.Max)
	}
	m.tasks[task.ID] = task
	m.saveTask(task)
	m.mu.Unlock()
	view := *task
	if policy.Mode == SpawnAsk {
		if err := m.askSpawn(t, view); err != nil {
			m.failSpawn(view.ID, "phei could not ask the user: "+err.Error())
			return m.Task(view.ID), nil
		}
		return view, nil
	}
	go m.startSpawn(view.ID)
	return view, nil
}

// askSpawn asks the human whether task's session may start, and acts on
// the answer when it comes.
func (m *Manager) askSpawn(t Team, task Task) error {
	sys := spawnSession(t.ID)
	if _, err := m.b.OpenSession(sys, task.Principal, "phei"); err != nil {
		return err
	}
	q, err := m.b.Ask(context.Background(), sys, broker.AskRequest{
		Prompt: fmt.Sprintf("%s (leader of team %s) wants to start a session on %s%s: %s\n\n%s\n\nAllow?",
			m.Label(task.From), t.Name, task.SpawnAgent, tierNote(task.Tier), task.Title, task.Instructions),
		Kind: driver.KindConfirm, Timeout: m.SpawnWait,
	})
	if err != nil {
		return err
	}
	go func() {
		got, err := m.b.Await(context.Background(), sys, q.ID, m.SpawnWait+time.Minute)
		switch {
		case err != nil || got.Answer == nil:
			m.failSpawn(task.ID, "the user did not answer the approval in time")
		case string(got.Answer.Value) != "true":
			m.failSpawn(task.ID, "the user declined to start the session")
		default:
			m.mu.Lock()
			if tk, ok := m.tasks[task.ID]; ok && tk.Status == TaskApproval {
				tk.Status, tk.Updated = TaskSpawning, time.Now()
				m.saveTask(tk)
			}
			m.mu.Unlock()
			m.startSpawn(task.ID)
		}
	}()
	return nil
}

// tierNote names a tier in the approval question: " (large models)".
func tierNote(tier string) string {
	if tier == "" {
		return ""
	}
	return " (" + tier + " models)"
}

// startSpawn has the spawner start the session of a spawning task.
func (m *Manager) startSpawn(id string) {
	m.mu.Lock()
	tk, ok := m.tasks[id]
	if !ok || tk.Status != TaskSpawning {
		m.mu.Unlock()
		return
	}
	task := *tk
	m.mu.Unlock()
	if t := m.team(task.TeamID); !slices.Contains(t.Agents, task.SpawnAgent) {
		m.failSpawn(id, task.SpawnAgent+" is no longer one of the team's agents")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := m.Spawner(ctx, SpawnRequest{Agent: task.SpawnAgent, Team: task.TeamID, Task: task.ID, Prompt: spawnPrompt(task, m.Label(task.From)), Root: task.Root,
		Title: task.Title, Tier: task.Tier})
	if err != nil {
		m.failSpawn(id, "the session could not be started: "+err.Error())
		return
	}
	m.log.Info("spawned a session", "team", task.TeamID, "task", id, "agent", task.SpawnAgent)
	time.AfterFunc(m.SpawnStartWait, func() { m.spawnStarted(id) })
}

// spawnStarted fails a task whose started session never took it.
func (m *Manager) spawnStarted(id string) {
	m.mu.Lock()
	tk, ok := m.tasks[id]
	stuck := ok && tk.Status == TaskSpawning
	m.mu.Unlock()
	if stuck {
		m.failSpawn(id, fmt.Sprintf("the started session did not take the task within %s", m.SpawnStartWait))
	}
}

func spawnPrompt(t Task, leader string) string {
	budget := ""
	if t.Budget > 0 {
		budget = fmt.Sprintf(" Your budget is %s tokens: at 100 %% your session is stopped.", tokens(t.Budget))
	}
	return fmt.Sprintf("%s\n\n%s\n\n(Task %s from %s, your team's leader. You work in a git worktree of your own; commit there, "+
		"the leader merges. When done, report with team_task: action done or failed, task %s, and a report: summary, branch, "+
		"commit, changed, verified (the check you ran) with its output as evidence, and open_questions.%s)",
		t.Title, t.Instructions, t.ID, leader, t.ID, budget)
}

// failSpawn fails a spawned task that is not yet done and tells the team's
// leader: the one that asked, or whoever leads now.
func (m *Manager) failSpawn(id, why string) {
	m.mu.Lock()
	tk, ok := m.tasks[id]
	if !ok || !unfinishedSpawn(tk) {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	tk.Status, tk.Result, tk.Updated, tk.FinishedAt = TaskFailed, why, now, now
	m.saveTask(tk)
	task := *tk
	m.mu.Unlock()
	m.log.Info("spawned task failed", "team", task.TeamID, "task", id, "why", why)
	to := task.From
	if s, ok := m.session(task.Principal, to); !ok || !m.alive(s) {
		to = m.team(task.TeamID).Leader()
	}
	if to == "" {
		return
	}
	sys := spawnSession(task.TeamID)
	if _, err := m.b.OpenSession(sys, task.Principal, "phei"); err != nil {
		return
	}
	_, _ = m.b.SendAgentMessage(sys, to, broker.AgentMessage{Kind: broker.MsgResult, TaskID: id,
		Text: fmt.Sprintf("Task %s (%s) on %s failed: %s", id, task.Title, task.SpawnAgent, why)})
}

// restoreSpawn settles a spawned task loaded after a restart: an open
// approval's answer can no longer be awaited, and a started session gets
// its time to take the task again. Called from New.
func (m *Manager) restoreSpawn(t *Task) {
	switch t.Status {
	case TaskApproval:
		now := time.Now()
		t.Status, t.Result, t.Updated, t.FinishedAt = TaskFailed, "phei restarted while the approval was open; ask again", now, now
		m.saveTask(t)
	case TaskSpawning:
		id := t.ID
		time.AfterFunc(m.SpawnStartWait, func() { m.spawnStarted(id) })
	}
}

// CancelOrphanedApprovals withdraws the spawn approvals still open in the
// broker's restored questions: their tasks failed with the restart
// (restoreSpawn), and no answer would start anything. Called once the
// broker's state is restored; returns how many it withdrew.
func (m *Manager) CancelOrphanedApprovals(ctx context.Context) int {
	m.mu.Lock()
	principals := map[string]bool{}
	for _, t := range m.teams {
		principals[t.Principal] = true
	}
	for _, t := range m.tasks {
		principals[t.Principal] = true
	}
	m.mu.Unlock()
	n := 0
	for p := range principals {
		qs, _ := m.b.Inbox(p)
		for _, q := range qs {
			if !HumanOnly(q) {
				continue
			}
			if _, err := m.b.OpenSession(q.SessionID, p, "phei"); err != nil {
				continue
			}
			if _, err := m.b.Cancel(ctx, q.SessionID, q.ID); err == nil {
				n++
			}
		}
	}
	return n
}

// TakeSpawned assigns sid, a session of principal started for team with
// $PHEI_TASK id, the spawned task it was started for: a task still waiting
// for its session, or one whose session is gone (a /clear, or a resume
// after the agent's restart).
func (m *Manager) TakeSpawned(principal, sid, team, id string) (Task, error) {
	s, ok := m.session(principal, sid)
	if !ok {
		return Task{}, fmt.Errorf("%w: session %q", ErrNotFound, sid)
	}
	m.mu.Lock()
	tk, ok := m.tasks[id]
	if !ok || tk.Principal != principal || tk.SpawnAgent == "" || tk.TeamID != team || tk.SpawnAgent != s.Agent {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: no task %s spawned for %s in this team", ErrNotFound, id, s.Agent)
	}
	assignee, status := tk.Assignee, tk.Status
	m.mu.Unlock()
	switch {
	case status == TaskSpawning, status == TaskAssigned && assignee == sid:
	case status == TaskAssigned:
		if prev, ok := m.session(principal, assignee); ok && m.alive(prev) {
			return Task{}, fmt.Errorf("%w: task %s is worked on by %s", ErrInvalid, id, m.Label(assignee))
		}
	default:
		return Task{}, fmt.Errorf("%w: task %s is %s", ErrInvalid, id, status)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if tk.Status != status || tk.Assignee != assignee { // changed meanwhile
		return Task{}, fmt.Errorf("%w: task %s changed; try again", ErrInvalid, id)
	}
	if tk.Assignee != sid {
		tk.Attempts++
	}
	now := time.Now()
	tk.Status, tk.Assignee, tk.Updated, tk.TakenAt = TaskAssigned, sid, now, now
	m.saveTask(tk)
	return *tk, nil
}

// MarkSpawned notes that sid was started with $PHEI_TASK, whether or not it
// got its task: it never takes the lead through the leader agent.
func (m *Manager) MarkSpawned(sid string) {
	m.mu.Lock()
	m.spawnedFor[sid] = true
	m.mu.Unlock()
}

// spawned tells a session started for a spawned task. m.mu held.
func (m *Manager) spawned(sid string) bool {
	if m.spawnedFor[sid] {
		return true
	}
	for _, t := range m.tasks {
		if t.Assignee == sid && t.SpawnAgent != "" && t.Status == TaskAssigned {
			return true
		}
	}
	return false
}

// failSpawnOf fails the spawned tasks sid works on.
func (m *Manager) failSpawnOf(sid, why string) {
	m.mu.Lock()
	var ids []string
	for _, t := range m.tasks {
		if t.Assignee == sid && t.SpawnAgent != "" && t.Status == TaskAssigned {
			ids = append(ids, t.ID)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.failSpawn(id, why)
	}
}

// CancelSpawn has the team's leader (or the session that spawned it) cancel
// an unfinished spawned task, freeing its place; its session, if any, is
// told and keeps running as an ordinary team session.
func (m *Manager) CancelSpawn(principal, sid, id string) (Task, error) {
	m.mu.Lock()
	tk, ok := m.tasks[id]
	if !ok || tk.Principal != principal || !unfinishedSpawn(tk) {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: no unfinished spawned task %s", ErrNotFound, id)
	}
	team, from := tk.TeamID, tk.From
	m.mu.Unlock()
	if sid != from && m.team(team).Leader() != sid {
		return Task{}, fmt.Errorf("%w: only the team leader can cancel a spawned task", ErrForbidden)
	}
	m.mu.Lock()
	if !unfinishedSpawn(tk) {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s ended meanwhile", ErrInvalid, id)
	}
	now := time.Now()
	tk.Status, tk.Result, tk.Updated, tk.FinishedAt = TaskCancelled, "cancelled by the team leader", now, now
	m.saveTask(tk)
	task := *tk
	m.mu.Unlock()
	if task.Assignee != "" {
		_, _ = m.b.SendAgentMessage(sid, task.Assignee, broker.AgentMessage{Kind: broker.MsgNote, TaskID: id,
			Text: fmt.Sprintf("Your leader cancelled task %s (%s); stop working on it.", id, task.Title)})
	}
	return task, nil
}

// failVanished fails team's spawned tasks whose session gave no sign of
// life for SpawnGone, so they no longer hold a place.
func (m *Manager) failVanished(team string) {
	m.mu.Lock()
	held := map[string]string{} // task → its session
	var principal string
	for _, t := range m.tasks {
		if t.TeamID == team && t.SpawnAgent != "" && t.Status == TaskAssigned {
			held[t.ID], principal = t.Assignee, t.Principal
		}
	}
	m.mu.Unlock()
	for id, sid := range held {
		if s, ok := m.session(principal, sid); !ok || time.Since(s.LastSeen) > m.SpawnGone {
			m.failSpawn(id, fmt.Sprintf("its session gave no sign of life for %s", m.SpawnGone))
		}
	}
}
