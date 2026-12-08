package teams

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// Standing teams are made by the human from agents, not sessions: they list
// the agents that may take part (Agents; a worker as worker:<name>) and the
// agent the human chose to lead (LeaderAgent). They stay when no session is
// in them; only the human changes or deletes them. A session takes part when
// it was started for the team ($PHEI_TEAM) or the human adds it.

var teamName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// teamID is what newID("t") makes; $PHEI_TEAM holding one names a team that
// must exist.
var teamID = regexp.MustCompile(`^t_[0-9a-f]{16}$`)

// Standing tells a team the human made from agents.
func (t Team) Standing() bool { return len(t.Agents) > 0 }

// allows tells whether a session of agent may be in t.
func (t *Team) allows(agent string, worker bool) bool {
	if !t.Standing() {
		return true
	}
	if worker {
		return slices.Contains(t.Agents, "worker:"+strings.TrimPrefix(agent, "phei-worker "))
	}
	return slices.Contains(t.Agents, agent)
}

func cleanAgents(agents []string) ([]string, error) {
	var out []string
	for _, a := range agents {
		if a = strings.TrimSpace(a); a != "" && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: a team needs at least one agent", ErrInvalid)
	}
	return out, nil
}

// nameFree tells whether principal has no other team called name. m.mu held.
func (m *Manager) nameFree(principal, name, except string) bool {
	for _, t := range m.teams {
		if t.Principal == principal && t.Name == name && t.ID != except {
			return false
		}
	}
	return true
}

// find is principal's team by id or name, a standing team first. m.mu held.
func (m *Manager) find(principal, team string) *Team {
	var byName *Team
	for _, t := range m.teams {
		if t.Principal != principal {
			continue
		}
		if t.ID == team {
			return t
		}
		if t.Name == team && (byName == nil || (t.Standing() && !byName.Standing())) {
			byName = t
		}
	}
	return byName
}

// CreateStanding makes a standing team of agents, led by leaderAgent's
// session whenever it has one in the team ("" for none).
func (m *Manager) CreateStanding(principal, name string, agents []string, leaderAgent string) (Team, error) {
	if !teamName.MatchString(name) {
		return Team{}, fmt.Errorf("%w: a team name is 1 to 64 letters, digits, '.', '_' or '-'", ErrInvalid)
	}
	agents, err := cleanAgents(agents)
	if err != nil {
		return Team{}, err
	}
	if leaderAgent != "" && (!slices.Contains(agents, leaderAgent) || strings.HasPrefix(leaderAgent, "worker:")) {
		return Team{}, fmt.Errorf("%w: the leader must be one of the team's agents, not a worker", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.nameFree(principal, name, "") {
		return Team{}, fmt.Errorf("%w: you already have a team called %s", ErrInvalid, name)
	}
	t := &Team{ID: newID("t"), Name: name, Principal: principal, Agents: agents, LeaderAgent: leaderAgent, Created: time.Now()}
	m.teams[t.ID] = t
	m.saveTeam(t)
	m.log.Info("standing team made by the human", "team", t.ID, "agents", agents)
	return t.clone(), nil
}

// Update changes a standing team: its name, its agents (sessions of agents
// no longer in it leave, and are told), its leader agent (pinned at once
// when that agent has a session in the team) and its spawn policy. nil
// leaves a field as it is. A team agents formed becomes standing when it
// gets agents; its leader and the members of those agents stay.
func (m *Manager) Update(principal, team string, name *string, agents *[]string, leaderAgent *string, spawn *SpawnPolicy) (Team, error) {
	m.mu.Lock()
	t := m.find(principal, team)
	if t == nil || !t.Standing() && (agents == nil || len(*agents) == 0) {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: standing team %q", ErrNotFound, team)
	}
	if name != nil {
		if !teamName.MatchString(*name) || !m.nameFree(principal, *name, t.ID) {
			m.mu.Unlock()
			return Team{}, fmt.Errorf("%w: %q is no valid or free team name", ErrInvalid, *name)
		}
	}
	nextAgents := t.Agents
	if agents != nil {
		clean, err := cleanAgents(*agents)
		if err != nil {
			m.mu.Unlock()
			return Team{}, err
		}
		nextAgents = clean
	}
	nextLeader := t.LeaderAgent
	if leaderAgent != nil {
		nextLeader = *leaderAgent
	}
	if nextLeader != "" && (!slices.Contains(nextAgents, nextLeader) || strings.HasPrefix(nextLeader, "worker:")) {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: the leader must be one of the team's agents, not a worker", ErrInvalid)
	}
	if spawn != nil {
		if err := spawn.check(); err != nil {
			m.mu.Unlock()
			return Team{}, err
		}
	}
	if name != nil {
		t.Name = *name
	}
	if spawn != nil {
		t.Spawn = *spawn
	}
	t.Agents, t.LeaderAgent = nextAgents, nextLeader
	var out []string
	for _, mem := range t.Members {
		if !t.allows(mem.Agent, mem.Worker) {
			out = append(out, mem.SessionID)
		}
	}
	m.saveTeam(t)
	id, teamName := t.ID, t.Name
	m.mu.Unlock()

	for _, sid := range out {
		m.Leave(sid)
		m.tell(sid, fmt.Sprintf("The human took your agent out of team %s; you work on your own now.", teamName))
	}
	if leaderAgent != nil {
		m.pinLeaderAgent(id)
	}
	return m.team(id), nil
}

// Delete removes a standing team: its sessions leave and are told, its tasks
// are dropped, and $PHEI_TEAM with its id is refused from now on.
func (m *Manager) Delete(principal, team string) error {
	m.mu.Lock()
	t := m.find(principal, team)
	if t == nil {
		m.mu.Unlock()
		return fmt.Errorf("%w: team %q", ErrNotFound, team)
	}
	members := slices.Clone(t.Members)
	for _, mem := range members {
		delete(m.bySession, mem.SessionID)
	}
	type dropped struct{ to, title string }
	var drops []dropped
	for id, task := range m.tasks {
		if task.TeamID == t.ID {
			for i, sid := range []string{task.From, task.To, task.Assignee} {
				if sid != "" && !slices.Contains([]string{task.From, task.To, task.Assignee}[:i], sid) {
					drops = append(drops, dropped{sid, task.Title}) // who delegated, was meant, works on it
				}
			}
			delete(m.tasks, id)
			if m.store != nil {
				_ = m.store.DeleteTask(id)
			}
		}
	}
	delete(m.teams, t.ID)
	if m.store != nil {
		if err := m.store.DeleteTeam(t.ID); err != nil {
			m.log.Error("team not deleted", "team", t.ID, "err", err)
		}
	}
	name := t.Name
	m.mu.Unlock()
	for _, mem := range members {
		m.tell(mem.SessionID, fmt.Sprintf("The human deleted team %s; you work on your own now.", name))
	}
	for _, d := range drops {
		m.tell(d.to, fmt.Sprintf("Team %s was deleted, and with it the task %q: nobody works on it any more.", name, d.title))
	}
	m.log.Info("team deleted by the human", "team", t.ID)
	return nil
}

// AddSession puts a running session into a team for the human (out of the
// team it was in); its agent must be one of the team's.
func (m *Manager) AddSession(principal, team, sid string) (Team, error) {
	s, ok := m.session(principal, sid)
	if !ok || s.Closed {
		return Team{}, fmt.Errorf("%w: no running agent session %q", ErrNotFound, sid)
	}
	m.mu.Lock()
	t := m.find(principal, team)
	if t == nil {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: team %q", ErrNotFound, team)
	}
	worker := strings.HasPrefix(s.Agent, "phei-worker ")
	if !t.allows(s.Agent, worker) {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: %s is not one of team %s's agents", ErrForbidden, s.Agent, t.Name)
	}
	id := t.ID
	_, inOther := m.bySession[sid]
	m.choose(sid, id)
	m.mu.Unlock()
	if inOther {
		m.Leave(sid)
	}
	got, err := m.Join(principal, sid, id, "", worker)
	if err != nil {
		return got, err
	}
	m.tell(sid, fmt.Sprintf("The human added you to team %s. See team_status for your peers, tasks and leader.", got.Name))
	return got, nil
}

// RemoveSession takes a session out of a team for the human.
func (m *Manager) RemoveSession(principal, team, sid string) error {
	m.mu.Lock()
	t := m.find(principal, team)
	if t == nil || t.member(sid) == nil {
		m.mu.Unlock()
		return fmt.Errorf("%w: session %q in team %q", ErrNotFound, sid, team)
	}
	name := t.Name
	m.choose(sid, "")
	m.mu.Unlock()
	m.Leave(sid)
	m.tell(sid, fmt.Sprintf("The human took you out of team %s; you work on your own now.", name))
	return nil
}

// pinLeaderAgent makes the leader agent's newest live session in the team
// lead, pinned, unless it leads pinned already. Closed sessions that never
// left (a killed process) are skipped.
func (m *Manager) pinLeaderAgent(id string) {
	t := m.team(id)
	if t.LeaderAgent == "" {
		return
	}
	for i := len(t.Members) - 1; i >= 0; i-- {
		mem := t.Members[i]
		m.mu.Lock()
		spawned := m.spawned(mem.SessionID)
		m.mu.Unlock()
		if mem.Agent != t.LeaderAgent || mem.Worker || spawned {
			continue
		}
		if s, ok := m.session(t.Principal, mem.SessionID); ok && !s.Closed {
			if t.Pinned != mem.SessionID {
				_, _ = m.SetLeader(t.Principal, t.ID, mem.SessionID, true)
			}
			return
		}
	}
}

// tell sends sid a note from phei on the human's behalf.
func (m *Manager) tell(sid, text string) {
	_, _ = m.b.SendAgentMessage(sid, sid, broker.AgentMessage{Kind: broker.MsgNote, Text: text})
}

// Claude processes and the human's choices for them. /clear ends a session
// and starts a new one in the same Claude process, which then joins
// $PHEI_TEAM again; a team the human put the process's session into, or took
// it out of, wins until the process ends.

// SetProc records the Claude process (host:pid) a session runs in.
func (m *Manager) SetProc(sid, proc string) {
	if proc == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.procOf == nil {
		m.procOf = map[string]string{}
	}
	m.procOf[sid] = proc
}

// choose records the human's team for sid's process ("" for none). m.mu held.
func (m *Manager) choose(sid, team string) {
	proc := m.procOf[sid]
	if proc == "" {
		return
	}
	if m.overrides == nil {
		m.overrides = map[string]string{}
	}
	m.overrides[proc] = team
}

// OverrideFor is the human's team for a Claude process: ok with "" means
// none, not ok means the process follows $PHEI_TEAM.
func (m *Manager) OverrideFor(proc string) (team string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	team, ok = m.overrides[proc]
	return team, ok
}

// SessionEnded takes an ended session out of its team. Unless the session
// ended for /clear, its process is over and the human's choice for it goes.
func (m *Manager) SessionEnded(sid, reason string) {
	if reason != "clear" { // a /clear's next session takes the task over
		m.failSpawnOf(sid, "the session ended without a result")
	}
	m.mu.Lock()
	delete(m.spawnedFor, sid)
	m.mu.Unlock()
	m.Leave(sid)
	m.mu.Lock()
	defer m.mu.Unlock()
	if reason != "clear" {
		delete(m.overrides, m.procOf[sid])
	}
	delete(m.procOf, sid)
}

// JoinAsAgent is a join an agent asks for itself (MCP team_membership): not
// into a standing team, which takes sessions started for it or added by
// the human.
func (m *Manager) JoinAsAgent(principal, sid, team, with string) (Team, error) {
	m.mu.Lock()
	t := m.find(principal, team)
	if t == nil && with != "" {
		t = m.teams[m.bySession[with]]
	}
	standing := t != nil && t.Standing()
	m.mu.Unlock()
	if standing {
		return Team{}, fmt.Errorf("%w: team %s is made by the human: sessions take part when they are started for it or the human adds them", ErrForbidden, t.Name)
	}
	return m.Join(principal, sid, team, with, false)
}

// LeaveAsAgent is an agent leaving its team itself (MCP team_membership);
// like the human's choice, it holds for its Claude process across /clear.
func (m *Manager) LeaveAsAgent(sid string) {
	m.mu.Lock()
	m.choose(sid, "")
	m.mu.Unlock()
	m.Leave(sid)
}

// SessionOfProc is principal's live hook session of agent in the Claude
// process proc ("" for none): the process's MCP connection names it
// (X-Phei-Proc), so the agent's team tools act as the session that is in
// the team. Another agent naming the process gets nothing.
func (m *Manager) SessionOfProc(principal, proc, agent string) string {
	if proc == "" || agent == "" {
		return ""
	}
	m.mu.Lock()
	var sids []string
	for sid, p := range m.procOf {
		if p == proc {
			sids = append(sids, sid)
		}
	}
	m.mu.Unlock()
	best := broker.Session{}
	for _, sid := range sids {
		if s, ok := m.session(principal, sid); ok && !s.Closed && s.Agent == agent && s.Started.After(best.Started) {
			best = s
		}
	}
	return best.ID
}
