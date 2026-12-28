// Package teams lets one user's agents work together through phei: see
// each other's work and pressure (usage limits, full context, a busy host),
// hand tasks to peers or to idle workers, and follow a leader. The first
// agent of a team leads it; agents that join later are its subordinates. A
// subordinate's question goes to the leader first, who answers it or
// forwards it to the human; questions marked sensitive, and permission
// prompts, always go to the human. Teams are per user: agents of different
// users never see each other.
package teams

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/pkg/driver"
)

// Roles in a team.
const (
	RoleLeader = "leader"
	RoleMember = "member"
)

// Task states.
const (
	TaskOpen      = "open"
	TaskAssigned  = "assigned"
	TaskDone      = "done"
	TaskFailed    = "failed"
	TaskCancelled = "cancelled"
	// A spawned task (spawn.go) waits for the user's approval, then for the
	// session the spawner starts for it.
	TaskApproval = "approval"
	TaskSpawning = "spawning"
)

// Agent states, as phei last saw them.
const (
	StateWorking = "working"
	StateIdle    = "idle"
	StateLimited = "limited" // hit a usage limit
	StateOffline = "offline"
)

// Errors, wrapping broker's for the callers' error mapping.
var (
	ErrInvalid   = broker.ErrInvalid
	ErrNotFound  = broker.ErrNotFound
	ErrForbidden = broker.ErrForbidden
)

// Member is an agent session in a team.
type Member struct {
	SessionID string    `json:"sessionId"`
	Agent     string    `json:"agent"`
	Role      string    `json:"role"`
	Worker    bool      `json:"worker,omitempty"` // a headless `phei worker`; never leads
	Joined    time.Time `json:"joined"`
}

// Team is a group of one user's agents.
type Team struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Principal string   `json:"principal"`
	Repo      string   `json:"repo,omitempty"`
	Members   []Member `json:"members"`
	// Pinned is the leader the human chose: agents can't move the lead
	// away from it, and phei hands it on only when its session ends.
	Pinned  string    `json:"pinned,omitempty"`
	Created time.Time `json:"created"`
	// Agents and LeaderAgent make a standing team (standing.go): the agents
	// that may take part, and the one the human chose to lead.
	Agents      []string `json:"agents,omitempty"`
	LeaderAgent string   `json:"leaderAgent,omitempty"`
	// Spawn is how its leader may start sessions on its agents (spawn.go).
	Spawn SpawnPolicy `json:"spawn,omitzero"`
	// Playbook is the latest version of the playbook the team was started
	// from (playbook.go); nil for a team made without one.
	Playbook *TeamPlaybook `json:"playbook,omitempty"`
	// LeaderTerms is who led the team when, oldest first, the last
	// maxLeaderTerms of them; the current term has no End.
	LeaderTerms []LeaderTerm `json:"leaderTerms,omitempty"`
	// leadHow says how the next change of leader came about; saveTeam
	// writes it into the new term.
	leadHow string
}

// How a leader term began (LeaderTerm.How).
const (
	LeadFounded  = "founded"  // the first leader, or the team had none
	LeadHuman    = "human"    // the human chose it (SetLeader, a standing team's leader agent)
	LeadHandover = "handover" // the leader handed the lead on
	LeadTakeover = "takeover" // a member took over a silent leader
	LeadElected  = "elected"  // phei chose it when the leader's session ended
)

const maxLeaderTerms = 50

// LeaderTerm is one session's time as the team's leader.
type LeaderTerm struct {
	SessionID string    `json:"sessionId"`
	Agent     string    `json:"agent"`
	How       string    `json:"how"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end,omitzero"`
}

// trackLeader ends the current leader term and starts the next one when
// the leader changed since the last term.
func (t *Team) trackLeader(now time.Time) {
	how := cmp.Or(t.leadHow, LeadFounded)
	t.leadHow = ""
	leader := t.Leader()
	n := len(t.LeaderTerms)
	if n > 0 && t.LeaderTerms[n-1].End.IsZero() {
		if t.LeaderTerms[n-1].SessionID == leader {
			return
		}
		t.LeaderTerms[n-1].End = now
	}
	if leader == "" {
		return
	}
	agent := ""
	if mem := t.member(leader); mem != nil {
		agent = mem.Agent
	}
	t.LeaderTerms = append(t.LeaderTerms, LeaderTerm{SessionID: leader, Agent: agent, How: how, Start: now})
	if len(t.LeaderTerms) > maxLeaderTerms {
		t.LeaderTerms = slices.Clone(t.LeaderTerms[len(t.LeaderTerms)-maxLeaderTerms:])
	}
}

// Leader is the team's leading session, or "".
func (t Team) Leader() string {
	for _, m := range t.Members {
		if m.Role == RoleLeader {
			return m.SessionID
		}
	}
	return ""
}

// clone is a copy that shares nothing with t.
func (t *Team) clone() Team {
	c := *t
	c.Members = slices.Clone(t.Members)
	c.Agents = slices.Clone(t.Agents)
	c.LeaderTerms = slices.Clone(t.LeaderTerms)
	if c.Standing() {
		c.Spawn = c.Spawn.withDefaults()
	}
	return c
}

func (t *Team) member(sid string) *Member {
	for i := range t.Members {
		if t.Members[i].SessionID == sid {
			return &t.Members[i]
		}
	}
	return nil
}

// Task is work one agent hands another.
type Task struct {
	ID           string `json:"id"`
	TeamID       string `json:"teamId"`
	Principal    string `json:"principal"`
	From         string `json:"from"` // the delegating session
	FromAgent    string `json:"fromAgent,omitempty"`
	To           string `json:"to,omitempty"` // a session, or "" for whoever is free
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
	Status       string `json:"status"`
	Assignee     string `json:"assignee,omitempty"`
	RunID        string `json:"runId,omitempty"`
	Result       string `json:"result,omitempty"`
	Attempts     int    `json:"attempts,omitempty"`
	Note         string `json:"note,omitempty"` // why it was offered again
	// SpawnAgent is the agent a session was started on for this task, by
	// the team leader (spawn.go); Root the leader's git root it works from.
	SpawnAgent string `json:"spawnAgent,omitempty"`
	Root       string `json:"root,omitempty"`
	// Tier is the model tier the spawned session runs on (SpawnTiers; empty
	// is the agent's default), EscalatedFrom the failed task this one tries
	// again one tier up.
	Tier          string `json:"tier,omitempty"`
	EscalatedFrom string `json:"escalatedFrom,omitempty"`
	// Compare groups the tasks of one A/B comparison (compare.go): the same
	// task spawned once per tier.
	Compare string `json:"compare,omitempty"`
	// Role is the playbook role it was spawned in and Rule why it got its
	// tier (route.go). Review is the review task of a done task, ReviewState
	// how the review went (pending, passed, rejected, not_reviewed); ReviewOf
	// is the task a review task reviews.
	Role        string `json:"role,omitempty"`
	Rule        string `json:"rule,omitempty"`
	Review      string `json:"review,omitempty"`
	ReviewState string `json:"reviewState,omitempty"`
	ReviewOf    string `json:"reviewOf,omitempty"`
	// Trial is the tier a rule's trial ran it on (route.go). MovedFrom and
	// MovedTo link a task the user moved to another agent (move.go).
	Trial     string `json:"trial,omitempty"`
	MovedFrom string `json:"movedFrom,omitempty"`
	MovedTo   string `json:"movedTo,omitempty"`
	// Lead marks a task the human gave the team's leader (lead.go); Parent
	// is the lead task a task was handed out for.
	Lead   bool   `json:"lead,omitempty"`
	Parent string `json:"parent,omitempty"`
	// Spec and Report are the structured handoff (handoff.go): what the task
	// asks for and what its worker reported. Instructions and Result also
	// hold their text.
	Spec   *TaskSpec   `json:"spec,omitempty"`
	Report *TaskReport `json:"report,omitempty"`
	// Check is what running its done_when again gave, after it was done (check.go).
	Check *TaskCheck `json:"check,omitempty"`
	// Budget is the task's token budget (0: none), BudgetUsed what its
	// sessions used as last reported, BudgetState "", warned or stopped (budget.go).
	Budget      int64  `json:"budget,omitempty"`
	BudgetUsed  int64  `json:"budgetUsed,omitempty"`
	BudgetState string `json:"budgetState,omitempty"`
	// Compactions and Failing are what the task's sessions did as last
	// reported; Breaker says why a circuit breaker stopped the task ("" it
	// did not); CompactAllow and FailAllow raise the limits after a resume.
	Compactions  int       `json:"compactions,omitempty"`
	Failing      *Failing  `json:"failing,omitempty"`
	Breaker      string    `json:"breaker,omitempty"`
	CompactAllow int       `json:"compactAllow,omitempty"`
	FailAllow    int       `json:"failAllow,omitempty"`
	Created      time.Time `json:"created"`
	Updated      time.Time `json:"updated"`
	// TakenAt is when its current assignee took it (zero while nobody has
	// it), FinishedAt when it ended as done, failed or cancelled. Updated
	// moves on every change; these two say how long the work took.
	TakenAt    time.Time `json:"takenAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
}

// Info is what phei knows about an agent session beyond the broker: where
// it runs and the pressure it is under. Hooks and workers report it.
type Info struct {
	Host        string    `json:"host,omitempty"`
	Cwd         string    `json:"cwd,omitempty"`
	GitRoot     string    `json:"gitRoot,omitempty"`
	Repo        string    `json:"repo,omitempty"` // the remote, or the root without one
	Worktree    bool      `json:"worktree,omitempty"`
	State       string    `json:"state,omitempty"`
	Activity    string    `json:"activity,omitempty"`
	LimitedAt   time.Time `json:"limitedAt,omitzero"`
	LimitError  string    `json:"limitError,omitempty"`
	Compactions int       `json:"compactions,omitempty"`
	Load1       float64   `json:"load1,omitempty"`
	MemFreeMB   int64     `json:"memFreeMB,omitempty"`
	Updated     time.Time `json:"updated,omitzero"`
}

// Store keeps teams and tasks across restarts.
type Store interface {
	PutTeam(Team) error
	DeleteTeam(id string) error
	LoadTeams() ([]Team, error)
	PutTask(Task) error
	DeleteTask(id string) error
	LoadTasks() ([]Task, error)
	PutPlaybook(Playbook) error
	DeletePlaybook(id string) error
	LoadPlaybooks() ([]Playbook, error)
}

// Manager holds every user's teams.
type Manager struct {
	b     *broker.Broker
	store Store // nil: in memory only
	log   *slog.Logger

	// LeaderWait is how long a subordinate's question waits for the leader
	// before it goes to the human; LeaderTTL how long a silent leader keeps
	// the lead; LimitBackoff how long a worker that hit its usage limit gets
	// no tasks.
	LeaderWait   time.Duration
	LeaderTTL    time.Duration
	LimitBackoff time.Duration
	// Spawner starts a session for a spawned task (nil: phei cannot);
	// SpawnWait is how long an approval waits for the user, SpawnStartWait
	// how long a started session has to take its task.
	Spawner        SpawnFunc
	SpawnWait      time.Duration
	SpawnStartWait time.Duration
	// SpawnGone is how long a spawned task's session may give no sign of
	// life (killed without a SessionEnd, never resumed) before its task
	// fails and frees its place.
	SpawnGone time.Duration
	// CompactLimit and FailLimit are the circuit breakers (breaker.go): a
	// task stops when its sessions' context was compacted CompactLimit times,
	// or one command failed FailLimit times. 0 turns a breaker off.
	CompactLimit int
	FailLimit    int

	mu        sync.Mutex
	teams     map[string]*Team
	playbooks map[string]*Playbook // by id (playbook.go)
	bySession map[string]string    // session → team
	tasks     map[string]*Task
	info      map[string]*Info
	asked     map[string]bool   // sessions phei asked the human to join a team
	procOf    map[string]string // session → its Claude process (host:pid)
	overrides map[string]string // Claude process → the human's team for it ("" none)
	wake      chan struct{}     // closed and renewed when a task opens
	// spawnedFor: sessions started with $PHEI_TASK; they never lead by pinning
	spawnedFor map[string]bool
}

// New returns a manager with the teams and tasks of store.
func New(b *broker.Broker, store Store, log *slog.Logger) (*Manager, error) {
	m := &Manager{
		b: b, store: store, log: log,
		LeaderWait: 5 * time.Minute, LeaderTTL: 15 * time.Minute, LimitBackoff: 15 * time.Minute,
		SpawnWait: 24 * time.Hour, SpawnStartWait: 10 * time.Minute, SpawnGone: 24 * time.Hour,
		CompactLimit: 3, FailLimit: 4,
		spawnedFor: map[string]bool{},
		teams:      map[string]*Team{}, bySession: map[string]string{}, tasks: map[string]*Task{}, playbooks: map[string]*Playbook{},
		info: map[string]*Info{}, asked: map[string]bool{}, wake: make(chan struct{}),
	}
	if store == nil {
		return m, nil
	}
	teams, err := store.LoadTeams()
	if err != nil {
		return nil, fmt.Errorf("load teams: %w", err)
	}
	for i := range teams {
		t := &teams[i]
		m.teams[t.ID] = t
		for _, mem := range t.Members {
			m.bySession[mem.SessionID] = t.ID
		}
	}
	playbooks, err := store.LoadPlaybooks()
	if err != nil {
		return nil, fmt.Errorf("load playbooks: %w", err)
	}
	for i := range playbooks {
		m.playbooks[playbooks[i].ID] = &playbooks[i]
	}
	tasks, err := store.LoadTasks()
	if err != nil {
		return nil, fmt.Errorf("load tasks: %w", err)
	}
	for i := range tasks {
		t := &tasks[i]
		if t.Status != TaskOpen && t.Status != TaskAssigned && time.Since(t.Updated) > 7*24*time.Hour {
			_ = store.DeleteTask(t.ID) // finished a week ago
			continue
		}
		m.tasks[t.ID] = t
		m.restoreSpawn(t)
	}
	return m, nil
}

// InTeam tells whether session sid is a member of a team.
func (m *Manager) InTeam(sid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.bySession[sid]
	return ok
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func (m *Manager) saveTeam(t *Team) {
	t.trackLeader(time.Now())
	if m.store == nil {
		return
	}
	var err error
	if len(t.Members) == 0 && !t.Standing() {
		err = m.store.DeleteTeam(t.ID)
	} else {
		err = m.store.PutTeam(*t)
	}
	if err != nil {
		m.log.Error("team not saved", "team", t.ID, "err", err)
	}
}

func (m *Manager) saveTask(t *Task) {
	if m.store == nil {
		return
	}
	if err := m.store.PutTask(*t); err != nil {
		m.log.Error("task not saved", "task", t.ID, "err", err)
	}
}

// session is the broker's view of sid, if it belongs to principal.
func (m *Manager) session(principal, sid string) (broker.Session, bool) {
	for _, s := range m.b.Sessions(principal) {
		if s.ID == sid {
			return s, true
		}
	}
	return broker.Session{}, false
}

// alive says whether an agent session can still be reached.
func (m *Manager) alive(s broker.Session) bool {
	return !s.Closed && time.Since(s.LastSeen) < m.LeaderTTL
}

// Label names an agent session for people and other agents.
func (m *Manager) Label(sid string) string {
	m.mu.Lock()
	in := m.info[sid]
	m.mu.Unlock()
	label := sid
	for _, s := range m.b.Sessions("") {
		if s.ID == sid {
			label = cmp.Or(s.Agent, "agent") + " " + short(sid)
			if strings.HasPrefix(s.Agent, "phei-worker ") {
				label = s.Agent // a worker's name says it already
			}
		}
	}
	if in != nil && in.Host != "" {
		label += " on " + in.Host
	}
	return label
}

func short(sid string) string {
	if len(sid) > 11 {
		return sid[:11]
	}
	return sid
}

// Report updates what phei knows about sid.
func (m *Manager) Report(sid string, f func(*Info)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := m.info[sid]
	if in == nil {
		in = &Info{}
		m.info[sid] = in
	}
	f(in)
	in.Updated = time.Now()
}

// InfoOf is a copy of what phei knows about sid.
func (m *Manager) InfoOf(sid string) Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in := m.info[sid]; in != nil {
		return *in
	}
	return Info{}
}

// Create makes a team led by sid.
func (m *Manager) Create(principal, sid, name string) (Team, error) {
	if _, ok := m.session(principal, sid); !ok {
		return Team{}, fmt.Errorf("%w: session %q", ErrNotFound, sid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.bySession[sid]; ok {
		return m.teams[id].clone(), fmt.Errorf("%w: already in team %s", ErrInvalid, id)
	}
	for _, t := range m.teams {
		if t.Principal == principal && t.Standing() && name != "" && t.Name == name {
			return Team{}, fmt.Errorf("%w: %s is a team the human made; ask them to add you", ErrInvalid, name)
		}
	}
	return m.create(principal, sid, name, false).clone(), nil
}

func (m *Manager) create(principal, sid, name string, worker bool) *Team {
	in := m.info[sid]
	repo := ""
	if in != nil {
		repo = in.Repo
	}
	if name == "" && repo != "" {
		name = RepoName(repo)
	}
	t := &Team{ID: newID("t"), Name: cmp.Or(name, "team"), Principal: principal, Repo: repo, Created: time.Now()}
	m.teams[t.ID] = t
	m.add(t, sid, worker)
	return t
}

// add puts sid into t: as leader if t has none and sid isn't a worker.
func (m *Manager) add(t *Team, sid string, worker bool) {
	role := RoleMember
	if !worker && t.Leader() == "" {
		role = RoleLeader
	}
	agent := ""
	for _, s := range m.b.Sessions(t.Principal) {
		if s.ID == sid {
			agent = s.Agent
		}
	}
	t.Members = append(t.Members, Member{SessionID: sid, Agent: agent, Role: role, Worker: worker, Joined: time.Now()})
	m.bySession[sid] = t.ID
	m.saveTeam(t)
}

// RepoName is a repository's short name: shop for git@host:org/shop.git,
// https://host/org/shop or /src/shop.
func RepoName(repo string) string {
	repo = strings.TrimSuffix(strings.TrimRight(repo, "/"), ".git")
	if i := strings.LastIndexAny(repo, "/:"); i >= 0 {
		repo = repo[i+1:]
	}
	return repo
}

// Join adds sid to a team: the team named by team (its id or name), or the
// team of the agent session with (made around it, led by it, if it has none).
func (m *Manager) Join(principal, sid, team, with string, worker bool) (Team, error) {
	t, err := m.join(principal, sid, team, with, worker)
	if err == nil && t.Standing() && t.LeaderAgent != "" && !worker {
		m.mu.Lock()
		spawned := m.spawned(sid)
		m.mu.Unlock()
		if mem := t.member(sid); mem != nil && mem.Agent == t.LeaderAgent && !spawned {
			m.pinLeaderAgent(t.ID) // the human's leader agent leads when it is there
			t = m.team(t.ID)
		}
	}
	return t, err
}

func (m *Manager) join(principal, sid, team, with string, worker bool) (Team, error) {
	if _, ok := m.session(principal, sid); !ok {
		return Team{}, fmt.Errorf("%w: session %q", ErrNotFound, sid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.bySession[sid]; ok {
		t := m.teams[id]
		if team == t.ID || team == t.Name || (with != "" && m.bySession[with] == id) {
			return t.clone(), nil // already there
		}
		return t.clone(), fmt.Errorf("%w: already in team %s (%s); leave it first", ErrInvalid, t.Name, t.ID)
	}
	var t *Team
	switch {
	case team != "":
		t = m.find(principal, team)
		if t == nil && teamID.MatchString(team) {
			return Team{}, fmt.Errorf("%w: team %s (deleted?)", ErrNotFound, team)
		}
		if t == nil {
			if !worker {
				return m.create(principal, sid, team, false).clone(), nil
			}
			t = &Team{ID: newID("t"), Name: team, Principal: principal, Created: time.Now()}
			m.teams[t.ID] = t
		}
	case with != "":
		if with == sid {
			return Team{}, fmt.Errorf("%w: an agent can't join itself", ErrInvalid)
		}
		if _, ok := m.session(principal, with); !ok {
			return Team{}, fmt.Errorf("%w: session %q", ErrNotFound, with)
		}
		if id, ok := m.bySession[with]; ok {
			t = m.teams[id]
		} else {
			t = m.create(principal, with, "", false)
		}
	default:
		return Team{}, fmt.Errorf("%w: name a team or an agent session to join", ErrInvalid)
	}
	s, _ := m.session(principal, sid)
	if !t.allows(s.Agent, worker) {
		return Team{}, fmt.Errorf("%w: %s is not one of team %s's agents", ErrForbidden, s.Agent, t.Name)
	}
	m.add(t, sid, worker)
	return t.clone(), nil
}

// Leave takes sid out of its team; if it led, the next member leads.
func (m *Manager) Leave(sid string) {
	m.mu.Lock()
	id, ok := m.bySession[sid]
	if !ok {
		m.mu.Unlock()
		return
	}
	t := m.teams[id]
	led := t.Leader() == sid
	t.Members = slices.DeleteFunc(t.Members, func(x Member) bool { return x.SessionID == sid })
	delete(m.bySession, sid)
	if len(t.Members) == 0 && !t.Standing() {
		delete(m.teams, id)
	}
	m.saveTeam(t)
	m.mu.Unlock()
	if led {
		m.elect(id)
	}
}

// Lead makes sid its team's leader: the leader hands over to another
// member with to, or a member takes over a leader that went silent.
func (m *Manager) Lead(principal, sid, to string) (Team, error) {
	m.mu.Lock()
	id, ok := m.bySession[sid]
	if !ok {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: not in a team", ErrInvalid)
	}
	t := m.teams[id]
	leader, pinned := t.Leader(), t.Pinned
	m.mu.Unlock()
	next := cmp.Or(to, sid)
	if pinned != "" && pinned == leader && next != leader {
		if s, ok := m.session(principal, leader); !ok || !s.Closed {
			return Team{}, fmt.Errorf("%w: the human chose %s to lead this team; only they can change that", ErrForbidden, m.Label(leader))
		}
	}
	switch {
	case leader == sid && to == "":
		return m.team(id), nil
	case leader != sid && to != "" && to != sid:
		return Team{}, fmt.Errorf("%w: only the leader hands the lead to another agent", ErrForbidden)
	case leader != sid && leader != "":
		if s, ok := m.session(principal, leader); ok && m.alive(s) {
			return Team{}, fmt.Errorf("%w: the leader is active; it can hand over with team_membership lead", ErrForbidden)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.teams[id] != t { // deleted meanwhile: do not save it back
		return Team{}, fmt.Errorf("%w: team %s", ErrNotFound, id)
	}
	nm := t.member(next)
	if nm == nil || nm.Worker {
		return t.clone(), fmt.Errorf("%w: %s is no member that can lead", ErrInvalid, next)
	}
	for i := range t.Members {
		t.Members[i].Role = RoleMember
	}
	nm.Role = RoleLeader
	t.leadHow = LeadTakeover
	if to != "" && to != sid {
		t.leadHow = LeadHandover
	}
	m.saveTeam(t)
	return t.clone(), nil
}

func (m *Manager) team(id string) Team {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.teams[id]; ok {
		return t.clone()
	}
	return Team{}
}

// TeamOf is sid's team, if any.
func (m *Manager) TeamOf(sid string) (Team, bool) {
	m.mu.Lock()
	id, ok := m.bySession[sid]
	m.mu.Unlock()
	if !ok {
		return Team{}, false
	}
	m.ensureLeader(id)
	return m.team(id), true
}

// ensureLeader hands the lead on when the leader's session is gone.
func (m *Manager) ensureLeader(id string) {
	t := m.team(id)
	if t.ID == "" {
		return
	}
	if l := t.Leader(); l != "" {
		s, ok := m.session(t.Principal, l)
		if ok && m.alive(s) {
			return
		}
		if l == t.Pinned && (!ok || !s.Closed) {
			return // the human's choice holds while its session isn't over
		}
	}
	m.elect(id)
}

// SetLeader makes sid lead the human's team (its id or name), pinned
// unless pin is false. Both leaders learn of it.
func (m *Manager) SetLeader(principal, team, sid string, pin bool) (Team, error) {
	s, ok := m.session(principal, sid)
	if !ok || s.Closed {
		return Team{}, fmt.Errorf("%w: no connected agent session %q", ErrNotFound, sid)
	}
	m.mu.Lock()
	var t *Team
	for _, x := range m.teams {
		if x.Principal == principal && (x.ID == team || x.Name == team) {
			t = x
		}
	}
	if t == nil {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: team %q", ErrNotFound, team)
	}
	nm := t.member(sid)
	if nm == nil || nm.Worker {
		m.mu.Unlock()
		return Team{}, fmt.Errorf("%w: %s is no member of %s that can lead", ErrInvalid, sid, t.Name)
	}
	old := t.Leader()
	for i := range t.Members {
		t.Members[i].Role = RoleMember
	}
	nm.Role = RoleLeader
	t.Pinned = ""
	if pin {
		t.Pinned = sid
	}
	t.leadHow = LeadHuman
	m.saveTeam(t)
	view := t.clone()
	m.mu.Unlock()

	how := ""
	if pin {
		how = " Agents can't move the lead away from you; only the human can."
	}
	text := fmt.Sprintf("The human made you the leader of team %s. Subordinates' questions come to you first.%s", view.Name, how)
	if old == sid { // only the pin changed
		text = fmt.Sprintf("The human unpinned your lead of team %s: you lead it as before, and may hand it on.", view.Name)
		if pin {
			text = fmt.Sprintf("The human pinned your lead of team %s.%s", view.Name, how)
		}
	}
	_, _ = m.b.SendAgentMessage(sid, sid, broker.AgentMessage{Kind: broker.MsgNote, Text: text})
	if old != "" && old != sid {
		_, _ = m.b.SendAgentMessage(old, old, broker.AgentMessage{Kind: broker.MsgNote,
			Text: fmt.Sprintf("The human made %s the leader of team %s; you are a member now.", m.Label(sid), view.Name)})
	}
	m.log.Info("team leader set by the human", "team", view.ID, "from", old, "to", sid, "pinned", pin)
	return view, nil
}

// elect makes the longest-standing live member that isn't a worker lead.
func (m *Manager) elect(id string) {
	t := m.team(id)
	if t.ID == "" {
		return
	}
	next := ""
	for _, mem := range t.Members { // in join order
		if mem.Worker {
			continue
		}
		if s, ok := m.session(t.Principal, mem.SessionID); ok && m.alive(s) {
			next = mem.SessionID
			break
		}
	}
	old := t.Leader()
	if next == old {
		return
	}
	m.mu.Lock()
	tt := m.teams[id]
	if tt == nil { // deleted meanwhile
		m.mu.Unlock()
		return
	}
	for i := range tt.Members {
		tt.Members[i].Role = RoleMember
		if tt.Members[i].SessionID == next {
			tt.Members[i].Role = RoleLeader
		}
	}
	if tt.Pinned != next {
		tt.Pinned = "" // the human's choice is gone
	}
	tt.leadHow = LeadElected
	m.saveTeam(tt)
	m.mu.Unlock()
	if next != "" {
		m.log.Info("team leader changed", "team", id, "from", old, "to", next)
		_, _ = m.b.SendAgentMessage(next, next, broker.AgentMessage{Kind: broker.MsgNote,
			Text: fmt.Sprintf("You now lead team %s: the previous leader is gone. Subordinates' questions come to you first.", t.Name)})
	}
}

// Teams lists principal's teams.
func (m *Manager) Teams(principal string) []Team {
	m.mu.Lock()
	var ids []string
	for id, t := range m.teams {
		if t.Principal == principal {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	var out []Team
	for _, id := range ids {
		m.ensureLeader(id)
		out = append(out, m.team(id))
	}
	slices.SortFunc(out, func(a, b Team) int { return a.Created.Compare(b.Created) })
	return out
}

// RouteAsk decides where sid's question goes: a subordinate's ordinary
// question waits with the leader; sensitive ones, the leader's own, and
// those addressed to the human go straight out.
func (m *Manager) RouteAsk(sid string, req *broker.AskRequest, toHuman bool) {
	if toHuman || req.Sensitive {
		return
	}
	t, ok := m.TeamOf(sid)
	if !ok {
		return
	}
	if l := t.Leader(); l != "" && l != sid {
		req.HoldFor = l
	}
}

// Held tells the leader about a question waiting with it, and sends it
// on to the human if the leader does nothing in time.
func (m *Manager) Held(q broker.QuestionView) {
	if q.HeldBy == "" {
		return
	}
	var opts []string
	for i, o := range q.Options {
		opts = append(opts, fmt.Sprintf("%d. %s (id %s)", i+1, o.Label, cmp.Or(o.ID, o.Label)))
	}
	text := fmt.Sprintf("%s asks (%s question %s):\n%s", m.Label(q.SessionID), q.Kind, q.ID, q.Prompt)
	if len(opts) > 0 {
		text += "\nOptions: " + strings.Join(opts, "; ")
	}
	text += fmt.Sprintf("\nAnswer it with team_question (action answer) if you know the answer for sure, or forward it to the human "+
		"(action forward, with a note if that helps). After %s it goes to the human by itself.", m.LeaderWait)
	if _, err := m.b.SendAgentMessage(q.SessionID, q.HeldBy, broker.AgentMessage{Kind: broker.MsgQuestion, Text: text, QuestionID: q.ID}); err != nil {
		_, _ = m.b.Release(q.ID, "", broker.HoldUnreachable)
		return
	}
	time.AfterFunc(m.LeaderWait, func() { _, _ = m.b.Release(q.ID, "", broker.HoldTimeout) })
}

// AnswerQuestion answers a subordinate's question as its leader.
func (m *Manager) AnswerQuestion(ctx context.Context, principal, sid, qid string, value json.RawMessage, comment string) (broker.QuestionView, error) {
	q, err := m.leaderOf(principal, sid, qid)
	if err != nil {
		return q, err
	}
	return m.b.AnswerAsAgent(ctx, qid, sid, m.Label(sid)+" (team leader)", value, comment)
}

// ForwardQuestion sends a subordinate's question on to the human.
func (m *Manager) ForwardQuestion(principal, sid, qid, note string) (broker.QuestionView, error) {
	if _, err := m.leaderOf(principal, sid, qid); err != nil {
		return broker.QuestionView{}, err
	}
	return m.b.Release(qid, note, broker.HoldForwarded)
}

func (m *Manager) leaderOf(principal, sid, qid string) (broker.QuestionView, error) {
	q, err := m.b.Question(principal, qid)
	if err != nil {
		return q, err
	}
	if q.Status != broker.StatusPending {
		return q, fmt.Errorf("%w: question %s is %s", broker.ErrSettled, qid, q.Status)
	}
	t, ok := m.TeamOf(q.SessionID)
	if !ok || t.Leader() != sid {
		return q, fmt.Errorf("%w: only the asking agent's team leader can do that", ErrForbidden)
	}
	return q, nil
}

// Message sends a peer a message; stop only from the leader.
func (m *Manager) Message(sid, to, kind, text string) (broker.Message, error) {
	t, ok := m.TeamOf(sid)
	if !ok || t.member(to) == nil {
		return broker.Message{}, fmt.Errorf("%w: %s is not in your team", ErrNotFound, to)
	}
	switch kind {
	case broker.MsgStop:
		if t.Leader() != sid {
			return broker.Message{}, fmt.Errorf("%w: only the team leader can stop an agent", ErrForbidden)
		}
	case broker.MsgNote, broker.MsgPrompt, broker.MsgStatus:
	default:
		return broker.Message{}, fmt.Errorf("%w: kind is note, prompt, status or stop", ErrInvalid)
	}
	return m.b.SendAgentMessage(sid, to, broker.AgentMessage{Kind: kind, Text: text})
}

// Delegate hands a task to a team member (to) or to whoever is free.
// TaskOpts are a delegated task's optional parts: a structured spec
// (handoff.go) and a token budget (budget.go).
type TaskOpts struct {
	Spec   *TaskSpec
	Budget int64
}

func (m *Manager) Delegate(principal, sid, to, title, instructions string, opts TaskOpts) (Task, error) {
	title, instructions = strings.TrimSpace(title), strings.TrimSpace(instructions)
	spec, err := opts.Spec.clean()
	if err != nil {
		return Task{}, err
	}
	if err := checkBudget(opts.Budget); err != nil {
		return Task{}, err
	}
	instructions = instructionsWith(instructions, spec)
	if title == "" || instructions == "" {
		return Task{}, fmt.Errorf("%w: a task needs a title and instructions or a spec", ErrInvalid)
	}
	t, ok := m.TeamOf(sid)
	if !ok {
		return Task{}, fmt.Errorf("%w: join or start a team first (team_membership)", ErrInvalid)
	}
	if to != "" && t.member(to) == nil {
		return Task{}, fmt.Errorf("%w: %s is not in your team", ErrNotFound, to)
	}
	s, _ := m.session(principal, sid)
	now := time.Now()
	task := &Task{ID: newID("k"), TeamID: t.ID, Principal: principal, From: sid, FromAgent: s.Agent, To: to,
		Title: title, Instructions: instructions, Spec: spec, Budget: opts.Budget, Status: TaskOpen, Created: now, Updated: now}
	m.mu.Lock()
	task.Parent = m.leadTaskOf(sid)
	m.tasks[task.ID] = task
	m.saveTask(task)
	m.signal()
	m.mu.Unlock()
	if to != "" && !t.member(to).Worker {
		_, _ = m.b.SendAgentMessage(sid, to, broker.AgentMessage{Kind: broker.MsgTask, TaskID: task.ID, Text: taskText(*task, m.Label(sid))})
	}
	return *task, nil
}

func taskText(t Task, from string) string {
	s := fmt.Sprintf("Task %s from %s: %s\n\n%s\n\nTake it with team_task (action take), and report with action done or failed and a report "+
		"(summary, branch, commit, changed, verified: the check you ran, evidence, open_questions).",
		t.ID, from, t.Title, t.Instructions)
	if t.Budget > 0 {
		s += fmt.Sprintf("\n\nBudget: %s tokens. At 80 %% your leader is warned, at 100 %% your session is stopped.", tokens(t.Budget))
	}
	if t.Note != "" {
		s += "\n\nNote: " + t.Note
	}
	return s
}

// signal wakes workers waiting for a task. Call with m.mu held.
func (m *Manager) signal() {
	close(m.wake)
	m.wake = make(chan struct{})
}

// Take assigns sid a task: the one named, or the oldest open one for it or
// for anyone in its team.
func (m *Manager) Take(sid, id string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task := m.next(sid, id)
	if task == nil {
		if id != "" {
			return Task{}, fmt.Errorf("%w: no open task %s for you", ErrNotFound, id)
		}
		return Task{}, fmt.Errorf("%w: no open task", ErrNotFound)
	}
	now := time.Now()
	task.Status, task.Assignee, task.Attempts, task.Updated, task.TakenAt = TaskAssigned, sid, task.Attempts+1, now, now
	m.saveTask(task)
	return *task, nil
}

func (m *Manager) next(sid, id string) *Task {
	team := m.bySession[sid]
	var best *Task
	for _, t := range m.tasks {
		if t.Status != TaskOpen || t.TeamID != team || (t.To != "" && t.To != sid) || t.From == sid {
			continue
		}
		if id != "" && t.ID != id {
			continue
		}
		if best == nil || t.Created.Before(best.Created) {
			best = t
		}
	}
	return best
}

// LinkRun notes the run that works on a task.
func (m *Manager) LinkRun(taskID, runID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tasks[taskID]; ok && t.RunID != runID {
		t.RunID = runID
		m.saveTask(t)
	}
}

// Complete reports a task's outcome and tells whoever delegated it. A
// failure of an agent that hit its usage limit offers the task again.
func (m *Manager) Complete(sid, id string, ok bool, result string, report *TaskReport) (Task, error) {
	m.mu.Lock()
	t, found := m.tasks[id]
	if !found || t.Assignee != sid || t.Status != TaskAssigned {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s isn't assigned to you", ErrNotFound, id)
	}
	report, err := report.clean(ok, t.Spec)
	if err != nil {
		m.mu.Unlock()
		return Task{}, err
	}
	if report != nil {
		result = strings.TrimSpace(strings.TrimSpace(result) + "\n\n" + report.Text())
	}
	in := m.info[sid]
	limited := !ok && in != nil && in.State == StateLimited && t.SpawnAgent == ""
	m.mu.Unlock()
	if limited {
		m.Reoffer(sid, "the agent working on it hit its usage limit")
		return m.Task(id), nil
	}
	m.mu.Lock()
	now := time.Now()
	t.Status, t.Result, t.Report, t.Updated, t.FinishedAt = TaskFailed, strings.TrimSpace(result), report, now, now
	if ok {
		t.Status = TaskDone
	}
	m.saveTask(t)
	view := *t
	m.mu.Unlock()
	to := view.From
	if s, ok := m.session(view.Principal, to); !ok || !m.alive(s) {
		to = m.team(view.TeamID).Leader()
	}
	note := m.afterFinish(view)
	if view.Lead {
		m.reportLead(view)
		return m.Task(id), nil
	}
	if to != "" {
		_, _ = m.b.SendAgentMessage(sid, to, broker.AgentMessage{Kind: broker.MsgResult, TaskID: id,
			Text: fmt.Sprintf("Task %s (%s) %s by %s:\n%s%s", id, view.Title, view.Status, m.Label(sid), view.Result, note)})
	}
	return m.Task(id), nil
}

// Task is a copy of task id.
func (m *Manager) Task(id string) Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tasks[id]; ok {
		return *t
	}
	return Task{}
}

// Tasks lists the tasks of team id, newest first.
func (m *Manager) Tasks(id string) []Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Task
	for _, t := range m.tasks {
		if t.TeamID == id {
			out = append(out, *t)
		}
	}
	slices.SortFunc(out, func(a, b Task) int { return b.Created.Compare(a.Created) })
	return out
}

// Limited records that sid hit a usage limit: its tasks go back to the
// team, and the leader learns of it.
func (m *Manager) Limited(sid, errText string) {
	m.Report(sid, func(in *Info) {
		in.State, in.LimitedAt, in.LimitError = StateLimited, time.Now(), errText
	})
	m.failSpawnOf(sid, "the session hit its usage limit: "+errText)
	m.Reoffer(sid, "the agent working on it hit its usage limit")
}

// Reoffer opens sid's assigned tasks again for another agent. Spawned
// tasks stay: they belong to the session started for them.
func (m *Manager) Reoffer(sid, why string) {
	m.mu.Lock()
	var moved []Task
	for _, t := range m.tasks {
		if t.Assignee == sid && t.Status == TaskAssigned && t.SpawnAgent == "" {
			t.Status, t.Assignee, t.Note, t.Updated, t.TakenAt = TaskOpen, "", why, time.Now(), time.Time{}
			if t.To == sid {
				t.To = ""
			}
			m.saveTask(t)
			moved = append(moved, *t)
		}
	}
	if len(moved) > 0 {
		m.signal()
	}
	team := m.bySession[sid]
	m.mu.Unlock()
	if team == "" {
		return
	}
	leader := m.team(team).Leader()
	if leader == "" || leader == sid {
		return
	}
	text := fmt.Sprintf("%s is under pressure: %s.", m.Label(sid), why)
	for _, t := range moved {
		text += fmt.Sprintf("\nTask %s (%s) is open again for another agent.", t.ID, t.Title)
	}
	_, _ = m.b.SendAgentMessage(sid, leader, broker.AgentMessage{Kind: broker.MsgNote, Text: text})
}

// NextTask waits up to wait for a task a worker can take, and takes it.
func (m *Manager) NextTask(ctx context.Context, sid string, wait time.Duration) (Task, bool) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		in := m.info[sid]
		backoff := in != nil && in.State == StateLimited && time.Since(in.LimitedAt) < m.LimitBackoff
		var task *Task
		if !backoff {
			task = m.next(sid, "")
		}
		if task != nil {
			now := time.Now()
			task.Status, task.Assignee, task.Attempts, task.Updated, task.TakenAt = TaskAssigned, sid, task.Attempts+1, now, now
			m.saveTask(task)
			view := *task
			m.mu.Unlock()
			return view, true
		}
		wake := m.wake
		m.mu.Unlock()
		select {
		case <-wake:
		case <-deadline.C:
			return Task{}, false
		case <-ctx.Done():
			return Task{}, false
		case <-time.After(time.Minute): // a backoff may have run out
		}
	}
}

// Peer is a team member as other agents see it.
type Peer struct {
	Member
	Label   string          `json:"label"`
	Alive   bool            `json:"alive"`
	Info    Info            `json:"info"`
	Run     *broker.RunView `json:"run,omitempty"` // what it works on now
	Tasks   []string        `json:"tasks,omitempty"`
	Waiting int             `json:"waitingQuestions,omitempty"` // its questions held for the leader
}

// View is a team as one of its members sees it.
type View struct {
	Team  Team   `json:"team"`
	You   string `json:"you"`
	Role  string `json:"role"`
	Peers []Peer `json:"peers"`
	Tasks []Task `json:"tasks"`
	// Questions are subordinates' questions waiting for the leader.
	Questions []broker.QuestionView `json:"questions,omitempty"`
}

// Status is sid's team as sid sees it.
func (m *Manager) Status(principal, sid string) (View, bool) {
	t, ok := m.TeamOf(sid)
	if !ok {
		return View{}, false
	}
	return m.view(principal, t, sid), true
}

// ViewOf is team id for its user.
func (m *Manager) ViewOf(principal, id string) (View, bool) {
	t := m.team(id)
	if t.ID == "" || t.Principal != principal {
		return View{}, false
	}
	m.ensureLeader(id)
	return m.view(principal, m.team(id), ""), true
}

func (m *Manager) view(principal string, t Team, sid string) View {
	v := View{Team: t, You: sid, Tasks: m.Tasks(t.ID)}
	sessions := map[string]broker.Session{}
	for _, s := range m.b.Sessions(principal) {
		sessions[s.ID] = s
	}
	questions, runs := m.b.Inbox(principal)
	for _, mem := range t.Members {
		if mem.SessionID == sid {
			v.Role = mem.Role
		}
		p := Peer{Member: mem, Label: m.Label(mem.SessionID), Info: m.InfoOf(mem.SessionID)}
		if s, ok := sessions[mem.SessionID]; ok {
			p.Alive = m.alive(s)
			if !p.Alive && p.Info.State != StateLimited {
				p.Info.State = StateOffline
			}
		}
		for i := range runs {
			if runs[i].SessionID == mem.SessionID && runs[i].Status == broker.RunActive {
				p.Run = &runs[i]
			}
		}
		for _, task := range v.Tasks {
			if task.Assignee == mem.SessionID && task.Status == TaskAssigned {
				p.Tasks = append(p.Tasks, task.ID)
			}
		}
		for _, q := range questions {
			if q.SessionID == mem.SessionID && q.HeldBy != "" && q.Status == broker.StatusPending {
				p.Waiting++
				if t.Leader() == sid {
					v.Questions = append(v.Questions, q)
				}
			}
		}
		v.Peers = append(v.Peers, p)
	}
	return v
}

// Observe looks at an agent session that reported where it works. Another
// agent of the same user in the same repository has phei ask the human
// whether the new one should join that agent's team; the hint it returns
// is for the new agent.
func (m *Manager) Observe(ctx context.Context, principal, sid string) (hint string) {
	in := m.InfoOf(sid)
	if in.Repo == "" {
		return ""
	}
	m.mu.Lock()
	_, inTeam := m.bySession[sid]
	asked := m.asked[sid]
	m.mu.Unlock()
	var other broker.Session
	var otherInfo Info
	for _, s := range m.b.Sessions(principal) {
		if s.ID == sid || !m.alive(s) {
			continue
		}
		oi := m.InfoOf(s.ID)
		if oi.Repo == in.Repo {
			other, otherInfo = s, oi
			break
		}
	}
	if other.ID == "" {
		return ""
	}
	if otherInfo.GitRoot != "" && otherInfo.GitRoot == in.GitRoot {
		hint = fmt.Sprintf("Another agent of yours (%s) works in this same checkout, %s. To keep from editing the same files, "+
			"work in a git worktree of your own (git worktree add ../<name> -b <branch>) and tell the human.", m.Label(other.ID), in.GitRoot)
	}
	if inTeam || asked {
		return hint
	}
	m.mu.Lock()
	m.asked[sid] = true
	m.mu.Unlock()
	what := ""
	for _, r := range func() []broker.RunView { _, rs := m.b.Inbox(principal); return rs }() {
		if r.SessionID == other.ID && r.Status == broker.RunActive {
			what = fmt.Sprintf(", working on %q", r.Title)
		}
	}
	q, err := m.b.Ask(ctx, sid, broker.AskRequest{
		Prompt: fmt.Sprintf("%s started in %s, where %s already works%s. Join its team as a subordinate?",
			m.Label(sid), RepoName(in.Repo), m.Label(other.ID), what),
		Kind: driver.KindConfirm, Timeout: time.Hour,
	})
	if err != nil {
		return hint
	}
	go func() {
		got, err := m.b.Await(context.Background(), sid, q.ID, time.Hour)
		if err != nil || got.Answer == nil || string(got.Answer.Value) != "true" {
			return
		}
		if _, err := m.Join(principal, sid, "", other.ID, false); err != nil {
			m.log.Info("team join after the human's yes", "session", sid, "err", err)
			return
		}
		_, _ = m.b.SendAgentMessage(other.ID, sid, broker.AgentMessage{Kind: broker.MsgNote,
			Text: fmt.Sprintf("The human put you in a team led by %s. Your ordinary questions go to the leader first; see team_status.", m.Label(other.ID))})
	}()
	return hint
}

// SessionClosed hands on what a session that ended held.
func (m *Manager) SessionClosed(sid string) {
	m.Reoffer(sid, "the agent working on it ended its session")
	m.mu.Lock()
	id, ok := m.bySession[sid]
	m.mu.Unlock()
	if ok {
		if t := m.team(id); t.Leader() == sid {
			m.elect(id)
		}
	}
}
