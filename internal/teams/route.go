package teams

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// Routing in a team with a playbook (playbook.go). A spawn names an agent or
// a role, or neither: then the team's working role (the first that is not
// the lead, does not review and is not for something special) takes it. The
// role's seats limit how many of its sessions run at once, and the agent
// with the fewest unfinished spawns of the role gets the task. The tier is
// the leader's when given, else the role's, else, for a role on by_rule, the
// first rule that matches the task's spec.
//
// After a spawned task ends, the playbook acts: a done task goes to the
// review role, if there is one; a failed one, or one the review or its check
// rejected, is spawned again one tier up the escalation path, as often as
// the playbook allows.

// Review states of a done task (Task.ReviewState).
const (
	ReviewPending     = "pending"
	ReviewPassed      = "passed"
	ReviewRejected    = "rejected"
	ReviewNotReviewed = "not_reviewed"
)

type route struct{ agent, role, tier, rule, trial string }

// route picks agent, role and tier for a new spawn in team t; m.mu held.
func (m *Manager) route(t Team, agent, role, tier string, tierSet bool, spec *TaskSpec) (route, error) {
	pb := t.Playbook.Spec
	var r *Role
	for i := range pb.Roles {
		x := &pb.Roles[i]
		switch {
		case agent != "" && slices.Contains(x.Agents, agent),
			agent == "" && role != "" && x.Name == role:
			r = x
		}
	}
	switch {
	case agent != "" && r == nil: // an agent the human added by hand
		return route{agent: agent, tier: tier, rule: tierRule(tierSet)}, nil
	case agent != "" && role != "" && r.Name != role:
		return route{}, fmt.Errorf("%w: %s is in role %s, not %s", ErrInvalid, agent, r.Name, role)
	case role != "" && r == nil:
		return route{}, fmt.Errorf("%w: team %s has no role %s (%s)", ErrInvalid, t.Name, role, roleNames(pb))
	case r == nil:
		r = workRole(pb)
		if r == nil {
			return route{}, fmt.Errorf("%w: name an agent or a role (%s)", ErrInvalid, roleNames(pb))
		}
	}
	if r.Name == RoleLead {
		return route{}, fmt.Errorf("%w: the lead role does not take spawned tasks", ErrInvalid)
	}
	busy := map[string]int{}
	n := 0
	for _, other := range m.tasks {
		if other.TeamID == t.ID && holdsPlace(other) && other.Role == r.Name {
			busy[other.SpawnAgent]++
			n++
		}
	}
	if n >= r.seats() {
		return route{}, fmt.Errorf("%w: role %s has all %d seats busy; wait for a result", ErrInvalid, r.Name, r.seats())
	}
	if agent == "" {
		for _, a := range r.Agents {
			if !slices.Contains(t.Agents, a) {
				continue
			}
			if agent == "" || busy[a] < busy[agent] {
				agent = a
			}
		}
		if agent == "" {
			return route{}, fmt.Errorf("%w: none of role %s's agents is in team %s", ErrInvalid, r.Name, t.Name)
		}
	}
	out := route{agent: agent, role: r.Name, tier: tier, rule: tierRule(tierSet)}
	switch {
	case tierSet:
	case r.Tier == TierByRule:
		var i int
		out.tier, out.rule, i = matchRule(pb.Rules, spec)
		if i >= 0 && pb.Rules[i].Trial != nil && m.trialTurn(t.Playbook.ID, pb.Rules[i]) {
			tr := pb.Rules[i].Trial
			out.tier, out.trial = tr.Tier, tr.Tier
			out.rule += fmt.Sprintf(" · trial of %s, every %d tasks", tr.Tier, tr.Every)
		}
	case r.Tier != "":
		out.tier, out.rule = r.Tier, "role "+r.Name
	default:
		out.rule = "role " + r.Name
	}
	if out.tier == TierDefault {
		out.tier = ""
	}
	return out, nil
}

func tierRule(set bool) string {
	if set {
		return "set by the leader"
	}
	return ""
}

// workRole is the role a spawn without agent or role goes to.
func workRole(pb PlaybookSpec) *Role {
	for i, r := range pb.Roles {
		if r.Name != RoleLead && !r.Review && len(r.For) == 0 {
			return &pb.Roles[i]
		}
	}
	return nil
}

func reviewRole(pb PlaybookSpec) *Role {
	for i, r := range pb.Roles {
		if r.Review {
			return &pb.Roles[i]
		}
	}
	return nil
}

func roleNames(pb PlaybookSpec) string {
	var out []string
	for _, r := range pb.Roles {
		if r.Name != RoleLead {
			out = append(out, r.Name)
		}
	}
	return strings.Join(out, ", ")
}

// trialTurn tells whether the next task rule r matches runs as its trial:
// every Every-th one, counted over the teams on playbook pb; m.mu held.
// Tasks are counted by the rule's conditions (its text in Task.Rule), so
// reordering the rules keeps the count; escalations are not counted.
func (m *Manager) trialTurn(pb string, r Rule) bool {
	key := "(" + r.describe() + ")"
	n := 0
	for _, k := range m.tasks {
		if k.EscalatedFrom == "" && k.ReviewOf == "" && k.MovedFrom == "" && strings.Contains(k.Rule, key) {
			if t := m.teams[k.TeamID]; t != nil && t.Playbook != nil && t.Playbook.ID == pb {
				n++
			}
		}
	}
	return (n+1)%r.Trial.Every == 0
}

// matchRule is the tier the first matching rule gives a task, which rule it
// was and its index; without a match, the default tier and -1.
func matchRule(rules []Rule, spec *TaskSpec) (tier, rule string, index int) {
	var kind, risk string
	files := 0
	if spec != nil {
		kind, risk, files = spec.Kind, spec.Risk, len(spec.Scope)
	}
	for i, r := range rules {
		w := r.When
		if !r.Otherwise && (w.Kind != "" && w.Kind != kind || w.Risk != "" && w.Risk != risk || w.FilesLt > 0 && (files == 0 || files >= w.FilesLt)) {
			continue
		}
		return r.Tier, fmt.Sprintf("rule %d (%s) → %s", i+1, r.describe(), r.Tier), i
	}
	return "", "no rule matched → default", -1
}

func (r Rule) describe() string {
	if r.Otherwise {
		return "otherwise"
	}
	var parts []string
	if r.When.Kind != "" {
		parts = append(parts, "kind "+r.When.Kind)
	}
	if r.When.Risk != "" {
		parts = append(parts, "risk "+r.When.Risk)
	}
	if r.When.FilesLt > 0 {
		parts = append(parts, fmt.Sprintf("under %d files", r.When.FilesLt))
	}
	return strings.Join(parts, ", ")
}

// launch stores a new spawned task of team t and has its session asked for
// or started. task carries what the caller decided; with a playbook, route
// fills in agent, role and tier.
// approved skips asking the human, who already decided (Move).
func (m *Manager) launch(t Team, task *Task, role string, tierSet, approved bool) (Task, error) {
	policy := t.Spawn.withDefaults()
	if approved {
		policy.Mode = SpawnFree
	}
	m.failVanished(t.ID)
	now := time.Now()
	task.ID, task.TeamID, task.Created, task.Updated, task.Status = newID("k"), t.ID, now, now, TaskSpawning
	if policy.Mode == SpawnAsk {
		task.Status = TaskApproval
	}
	m.mu.Lock()
	if task.Parent == "" {
		task.Parent = m.leadTaskOf(task.From)
	}
	n := 0
	for _, other := range m.tasks {
		if other.TeamID == t.ID && holdsPlace(other) {
			n++
		}
	}
	if n >= policy.Max {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: team %s already has %d of %d spawned sessions unfinished; wait for a result", ErrInvalid, t.Name, n, policy.Max)
	}
	if t.Playbook != nil {
		r, err := m.route(t, task.SpawnAgent, role, task.Tier, tierSet, task.Spec)
		if err != nil {
			m.mu.Unlock()
			return Task{}, err
		}
		task.SpawnAgent, task.Role, task.Tier, task.Rule, task.Trial = r.agent, r.role, r.tier, r.rule, r.trial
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

// afterFinish lets the playbook act on a spawned task that just ended as
// done or failed: review it, settle the review it was, or escalate it. It
// returns a note for the leader's result message.
func (m *Manager) afterFinish(task Task) string {
	if task.SpawnAgent == "" || task.Compare != "" {
		return ""
	}
	if task.ReviewOf != "" {
		return m.settleReview(task)
	}
	t := m.team(task.TeamID)
	if t.Playbook == nil {
		return ""
	}
	if task.Status == TaskFailed {
		return m.escalate(t, task, "it failed")
	}
	if task.Status == TaskDone {
		return m.startReview(t, task)
	}
	return ""
}

// startReview spawns a review of done task on the team's review role.
func (m *Manager) startReview(t Team, task Task) string {
	rr := reviewRole(t.Playbook.Spec)
	if rr == nil || task.Role == rr.Name {
		return ""
	}
	inputs := []string{"the task: " + task.ID + " (" + task.Title + ")"}
	doneWhen := "the change does what the task asked and its own check passes"
	if task.Spec != nil {
		doneWhen = task.Spec.DoneWhen
	}
	if r := task.Report; r != nil {
		for _, kv := range [][2]string{{"branch", r.Branch}, {"commit", r.Commit}, {"its worker's summary", r.Summary}, {"the check its worker ran", r.Verified}} {
			if kv[1] != "" {
				inputs = append(inputs, kv[0]+": "+cleanLine(kv[1], handoffLine-40))
			}
		}
	}
	spec, err := (&TaskSpec{
		Goal: "Review task " + task.ID + " (" + task.Title + "), which its worker reported done: decide whether it really is. " +
			"Check out its commit in your worktree (git checkout --detach <commit>), run its done_when check yourself, and read the change.",
		DoneWhen: doneWhen, Inputs: inputs, Kind: "research",
	}).clean()
	if err != nil {
		return ""
	}
	instructions := instructionsWith("Report done when the task holds. Report failed when it does not, with what is wrong and what to fix: "+
		"phei then has the task tried again. Change nothing yourself.\n\nThe task asked:\n"+cleanLine(task.Instructions, handoffText), spec)
	review := &Task{Principal: task.Principal, From: task.From, FromAgent: task.FromAgent, Title: cleanLine("Review: "+task.Title, 200),
		Instructions: instructions, Root: task.Root, Spec: spec, ReviewOf: task.ID}
	rt, err := m.launch(t, review, rr.Name, false, false)
	state, note := ReviewPending, ""
	if err != nil {
		state, note = ReviewNotReviewed, fmt.Sprintf("\n\nphei could not start its review: %v", err)
	} else {
		note = fmt.Sprintf("\n\nphei has %s (role %s) review it as task %s; a rejected task is tried again.", rt.SpawnAgent, rr.Name, rt.ID)
	}
	m.mu.Lock()
	if tk := m.tasks[task.ID]; tk != nil {
		tk.Review, tk.ReviewState = rt.ID, state
		m.saveTask(tk)
	}
	m.mu.Unlock()
	return note
}

// settleReview records how review task r went on the task it reviewed, and
// has a rejected task tried again.
func (m *Manager) settleReview(r Task) string {
	state := ReviewPassed
	if r.Status != TaskDone {
		state = ReviewRejected
	}
	m.mu.Lock()
	tk := m.tasks[r.ReviewOf]
	if tk == nil || tk.Review != r.ID {
		m.mu.Unlock()
		return ""
	}
	tk.ReviewState = state
	m.saveTask(tk)
	m.mu.Unlock()
	if state == ReviewPassed {
		return fmt.Sprintf("\n\nTask %s passed its review.", r.ReviewOf)
	}
	why := "its review (task " + r.ID + ") rejected it"
	if r.Report != nil && r.Report.Summary != "" {
		why += ": " + cleanLine(r.Report.Summary, handoffLine)
	}
	return m.reject(r.ReviewOf, why)
}

// reviewNotStarted marks the task a review was for when the review could not start.
func (m *Manager) reviewNotStarted(r Task) {
	if r.ReviewOf == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if tk := m.tasks[r.ReviewOf]; tk != nil && tk.Review == r.ID && tk.ReviewState == ReviewPending {
		tk.ReviewState = ReviewNotReviewed
		m.saveTask(tk)
	}
}

// reject turns done task id into a failed one (its review or check showed
// it is not done) and escalates it. It returns a note for the leader.
func (m *Manager) reject(id, why string) string {
	m.mu.Lock()
	tk := m.tasks[id]
	if tk == nil || tk.Status != TaskDone {
		m.mu.Unlock()
		return ""
	}
	now := time.Now()
	tk.Status, tk.Updated = TaskFailed, now
	tk.Result = strings.TrimSpace(tk.Result + "\n\nRejected after it was done: " + why)
	m.saveTask(tk)
	task := *tk
	m.mu.Unlock()
	return fmt.Sprintf("\n\nTask %s (%s) counts as failed now: %s.", id, task.Title, why) + m.escalate(m.team(task.TeamID), task, why)
}

// escalate spawns failed task again one tier up the playbook's escalation
// path, unless it failed as often as the playbook allows. It returns a note
// for the leader.
func (m *Manager) escalate(t Team, task Task, why string) string {
	if t.Playbook == nil || task.ReviewOf != "" || task.Compare != "" {
		return ""
	}
	e := t.Playbook.Spec.Escalate
	if e.AfterFailures == 0 {
		return ""
	}
	failures := 1
	for cur := task; cur.EscalatedFrom != ""; failures++ {
		if cur = m.Task(cur.EscalatedFrom); cur.ID == "" {
			break
		}
	}
	next := nextTier(e.Path, task.Tier)
	switch {
	case failures > e.AfterFailures:
		return fmt.Sprintf("\n\nIt failed %d times, the most the playbook tries again; decide what to do with it.", failures)
	case next == "":
		return "\n\nThere is no higher tier on the playbook's escalation path; decide what to do with it."
	}
	again := &Task{Principal: task.Principal, From: task.From, FromAgent: task.FromAgent, Title: task.Title,
		Instructions: strings.TrimSpace(task.Instructions) + fmt.Sprintf("\n\nAn earlier attempt (task %s, %s tier) failed: %s. Its result:\n%s",
			task.ID, tierName(task.Tier), why, cleanLine(task.Result, 1500)),
		Root: task.Root, Tier: next, EscalatedFrom: task.ID, Spec: task.Spec, Budget: task.Budget}
	agent := ""
	if task.Role == "" {
		agent = task.SpawnAgent // not in a role: the same agent again
	}
	again.SpawnAgent = agent
	nt, err := m.launch(t, again, task.Role, true, false)
	if err != nil {
		return fmt.Sprintf("\n\nphei could not try it again on the %s tier: %v", next, err)
	}
	m.mu.Lock()
	if tk := m.tasks[nt.ID]; tk != nil {
		tk.Rule = fmt.Sprintf("escalated after %d of %d failures", failures, e.AfterFailures)
		m.saveTask(tk)
		nt = *tk
	}
	m.mu.Unlock()
	return fmt.Sprintf("\n\nphei tries it again on the %s tier as task %s on %s (failure %d of %d).", next, nt.ID, nt.SpawnAgent, failures, e.AfterFailures)
}

func tierName(t string) string {
	if t == "" {
		return TierDefault
	}
	return t
}

// nextTier is the tier after cur on path: the first path tier above cur.
func nextTier(path []string, cur string) string {
	at := slices.Index(SpawnTiers, tierName(cur))
	for _, p := range path {
		if slices.Index(SpawnTiers, p) > at {
			return p
		}
	}
	return ""
}

// tellLeader sends the leader of task's team a note from phei.
func (m *Manager) tellLeader(task Task, text string) {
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
	_, _ = m.b.SendAgentMessage(sys, to, broker.AgentMessage{Kind: broker.MsgNote, TaskID: task.ID, Text: text})
}
