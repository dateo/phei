package teams

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Playbooks describe a team by its roles instead of a flat list of agents:
// each role has agents, a model tier and a number of seats. Rules propose a
// tier from what a task is (its kind, size and risk), and escalation says
// how a failed task climbs the tiers. The human keeps playbooks in phei and
// edits them in marathon's Teams page; a standing team started from one
// keeps a copy of the playbook as it was, so editing a playbook does not
// change running teams.

// Task kinds and risks a rule can match (TaskSpec.Kind, TaskSpec.Risk).
var (
	TaskKinds = []string{"docs", "change", "bug", "infra", "research"}
	TaskRisks = []string{"low", "high"}
)

// TierByRule is a role's tier when the rules pick it per task.
const TierByRule = "by_rule"

// RoleLead is the role whose agent leads a team started from the playbook.
const RoleLead = "lead"

const (
	maxRoles            = 10
	maxRules            = 20
	maxPlaybookVersions = 20
	maxFailuresLimit    = 5
)

// ErrStale: a playbook was saved by someone else since it was read.
var ErrStale = errors.New("changed since it was read")

var roleName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// PlaybookFlow is how the team's sessions work (marathon's team flow).
type PlaybookFlow struct {
	Pstack bool `json:"pstack,omitempty"`
	Goal   bool `json:"goal,omitempty"`
}

// Role is a part of a team: its agents, the tier its sessions run on
// (SpawnTiers, TierByRule, or empty for the agent's default), and how many
// of its sessions may run at once (0: one per agent). For labels the work
// it is for, such as "private-data" for a local agent.
type Role struct {
	Name   string   `json:"name"`
	Agents []string `json:"agents"`
	Tier   string   `json:"tier,omitempty"`
	Seats  int      `json:"seats,omitempty"`
	For    []string `json:"for,omitempty"`
}

// RuleWhen is what a task must be for a rule to match; empty fields match
// anything. FilesLt matches a spec with fewer entries in its scope.
type RuleWhen struct {
	Kind    string `json:"kind,omitempty"`
	FilesLt int    `json:"filesLt,omitempty"`
	Risk    string `json:"risk,omitempty"`
}

// Rule proposes a tier; the first rule that matches wins, and Otherwise
// matches every task (it can only be the last rule).
type Rule struct {
	When      RuleWhen `json:"when,omitzero"`
	Otherwise bool     `json:"otherwise,omitempty"`
	Tier      string   `json:"tier"`
}

// Escalation is how a failed spawned task is tried again: on the next tier
// of Path, at most AfterFailures times. Zero AfterFailures: never.
type Escalation struct {
	AfterFailures int      `json:"afterFailures,omitempty"`
	Path          []string `json:"path,omitempty"`
}

// PlaybookSpec is what a playbook says; versions keep it.
type PlaybookSpec struct {
	Flow     PlaybookFlow `json:"flow,omitzero"`
	Spawn    SpawnPolicy  `json:"spawn,omitzero"`
	Roles    []Role       `json:"roles"`
	Rules    []Rule       `json:"rules,omitempty"`
	Escalate Escalation   `json:"escalate,omitzero"`
}

// PlaybookVersion is an earlier state of a playbook.
type PlaybookVersion struct {
	Version int          `json:"version"`
	Name    string       `json:"name"`
	Saved   time.Time    `json:"saved"`
	Spec    PlaybookSpec `json:"spec"`
}

// Playbook is one of the human's playbooks. History holds earlier versions,
// newest last, up to maxPlaybookVersions.
type Playbook struct {
	ID        string            `json:"id"`
	Principal string            `json:"principal"`
	Name      string            `json:"name"`
	Spec      PlaybookSpec      `json:"spec"`
	Version   int               `json:"version"`
	Created   time.Time         `json:"created"`
	Saved     time.Time         `json:"saved"`
	History   []PlaybookVersion `json:"history,omitempty"`
}

// TeamPlaybook is the copy of a playbook a team was started from.
type TeamPlaybook struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Version int          `json:"version"`
	Spec    PlaybookSpec `json:"spec"`
}

// check validates a spec and fills in defaults; it returns the cleaned spec.
func (s PlaybookSpec) check() (PlaybookSpec, error) {
	bad := func(format string, args ...any) (PlaybookSpec, error) {
		return PlaybookSpec{}, fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
	}
	if len(s.Roles) == 0 || len(s.Roles) > maxRoles {
		return bad("a playbook has 1 to %d roles", maxRoles)
	}
	out := s
	out.Roles = make([]Role, 0, len(s.Roles))
	seen, agents := map[string]bool{}, map[string]string{}
	for _, r := range s.Roles {
		r.Name = strings.TrimSpace(r.Name)
		if !roleName.MatchString(r.Name) || seen[r.Name] {
			return bad("role names are unique, lower case, 1 to 32 letters, digits, '_' or '-': %q", r.Name)
		}
		seen[r.Name] = true
		clean, err := cleanAgents(r.Agents)
		if err != nil {
			return bad("role %s needs at least one agent", r.Name)
		}
		for _, a := range clean {
			if other, ok := agents[a]; ok {
				return bad("%s is in roles %s and %s; an agent has one role", a, other, r.Name)
			}
			agents[a] = r.Name
		}
		r.Agents = clean
		if r.Tier == TierDefault {
			r.Tier = ""
		}
		if r.Tier != "" && r.Tier != TierByRule && !slices.Contains(SpawnTiers, r.Tier) {
			return bad("role %s: tier is %s, %s or empty", r.Name, strings.Join(SpawnTiers, ", "), TierByRule)
		}
		if r.Seats < 0 || r.Seats > spawnMaxLimit {
			return bad("role %s: seats are 0 (one per agent) to %d", r.Name, spawnMaxLimit)
		}
		if r.Name == RoleLead && (len(r.Agents) != 1 || strings.HasPrefix(r.Agents[0], "worker:")) {
			return bad("the lead role has exactly one agent, not a worker")
		}
		out.Roles = append(out.Roles, r)
	}
	if len(s.Rules) > maxRules {
		return bad("a playbook has at most %d rules", maxRules)
	}
	for i, r := range s.Rules {
		switch {
		case r.Otherwise && i != len(s.Rules)-1:
			return bad("rule %d: otherwise can only be the last rule", i+1)
		case r.Otherwise && r.When != RuleWhen{}:
			return bad("rule %d: otherwise has no conditions", i+1)
		case !r.Otherwise && r.When == RuleWhen{}:
			return bad("rule %d needs a condition or otherwise", i+1)
		case r.When.Kind != "" && !slices.Contains(TaskKinds, r.When.Kind):
			return bad("rule %d: kind is one of %s", i+1, strings.Join(TaskKinds, ", "))
		case r.When.Risk != "" && !slices.Contains(TaskRisks, r.When.Risk):
			return bad("rule %d: risk is one of %s", i+1, strings.Join(TaskRisks, ", "))
		case r.When.FilesLt < 0:
			return bad("rule %d: filesLt is not negative", i+1)
		case !slices.Contains(SpawnTiers, r.Tier):
			return bad("rule %d: tier is one of %s", i+1, strings.Join(SpawnTiers, ", "))
		}
	}
	e := s.Escalate
	if e.AfterFailures < 0 || e.AfterFailures > maxFailuresLimit {
		return bad("escalation is after 0 to %d failures", maxFailuresLimit)
	}
	for _, t := range e.Path {
		if !slices.Contains(SpawnTiers, t) {
			return bad("escalation path tiers are %s", strings.Join(SpawnTiers, ", "))
		}
	}
	if e.AfterFailures > 0 && len(e.Path) < 2 {
		return bad("escalation needs a path of at least two tiers")
	}
	if s.Spawn != (SpawnPolicy{}) {
		if err := s.Spawn.withDefaults().check(); err != nil {
			return PlaybookSpec{}, err
		}
		out.Spawn = s.Spawn.withDefaults()
	}
	return out, nil
}

// seats is how many sessions a role may run at once.
func (r Role) seats() int {
	if r.Seats > 0 {
		return r.Seats
	}
	return len(r.Agents)
}

// Playbooks lists a user's playbooks by name.
func (m *Manager) Playbooks(principal string) []Playbook {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Playbook
	for _, p := range m.playbooks {
		if p.Principal == principal {
			out = append(out, p.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Playbook is one of a user's playbooks.
func (m *Manager) Playbook(principal, id string) (Playbook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.playbooks[id]
	if p == nil || p.Principal != principal {
		return Playbook{}, fmt.Errorf("%w: playbook %q", ErrNotFound, id)
	}
	return p.clone(), nil
}

// SavePlaybook creates a playbook (id empty) or saves a new version of one.
// version is the version the caller read; another version means someone
// saved in between (ErrStale).
func (m *Manager) SavePlaybook(principal, id, name string, version int, spec PlaybookSpec) (Playbook, error) {
	name = strings.TrimSpace(name)
	if !teamName.MatchString(name) {
		return Playbook{}, fmt.Errorf("%w: a playbook name is 1 to 64 letters, digits, '.', '_' or '-'", ErrInvalid)
	}
	spec, err := spec.check()
	if err != nil {
		return Playbook{}, err
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.playbooks[id]
	if id != "" && (p == nil || p.Principal != principal) {
		return Playbook{}, fmt.Errorf("%w: playbook %q", ErrNotFound, id)
	}
	for _, other := range m.playbooks {
		if other.Principal == principal && other.Name == name && other.ID != id {
			return Playbook{}, fmt.Errorf("%w: you already have a playbook called %s", ErrInvalid, name)
		}
	}
	var next Playbook // built aside: a failed write leaves the playbook as it was
	if id == "" {
		next = Playbook{ID: newID("pb"), Principal: principal, Created: now}
	} else {
		if version != p.Version {
			return Playbook{}, fmt.Errorf("%w: playbook %s is at version %d, not %d; load it again", ErrStale, p.Name, p.Version, version)
		}
		next = p.clone()
		next.History = append(next.History, PlaybookVersion{Version: p.Version, Name: p.Name, Saved: p.Saved, Spec: p.Spec})
		if over := len(next.History) - maxPlaybookVersions; over > 0 {
			next.History = slices.Clone(next.History[over:])
		}
	}
	next.Name, next.Spec, next.Saved = name, spec, now
	next.Version++
	if err := m.persistPlaybook(&next); err != nil {
		return Playbook{}, err
	}
	m.playbooks[next.ID] = &next
	return next.clone(), nil
}

// DeletePlaybook removes a playbook; teams started from it keep their copy.
func (m *Manager) DeletePlaybook(principal, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.playbooks[id]
	if p == nil || p.Principal != principal {
		return fmt.Errorf("%w: playbook %q", ErrNotFound, id)
	}
	if m.store != nil {
		if err := m.store.DeletePlaybook(id); err != nil {
			return err
		}
	}
	delete(m.playbooks, id)
	return nil
}

// CreateFromPlaybook starts a standing team from a playbook: its agents are
// all roles' agents (the lead role's first), the lead role's agent leads,
// the spawn limit is the seats of the other roles unless the playbook sets
// one, and the team keeps a copy of the playbook.
func (m *Manager) CreateFromPlaybook(principal, name, playbook string) (Team, error) {
	p, err := m.Playbook(principal, playbook)
	if err != nil {
		return Team{}, err
	}
	var agents []string
	leader, seats := "", 0
	for _, r := range p.Spec.Roles {
		if r.Name == RoleLead {
			leader = r.Agents[0]
			agents = append([]string{leader}, agents...)
			continue
		}
		agents = append(agents, r.Agents...)
		seats += r.seats()
	}
	t, err := m.CreateStanding(principal, name, agents, leader)
	if err != nil {
		return Team{}, err
	}
	spawn := p.Spec.Spawn
	if spawn == (SpawnPolicy{}) {
		spawn = SpawnPolicy{Mode: SpawnAsk, Max: min(max(seats, 1), spawnMaxLimit)}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tt := m.teams[t.ID]
	if tt == nil { // deleted in between
		return Team{}, fmt.Errorf("%w: team %q", ErrNotFound, t.ID)
	}
	tt.Spawn = spawn
	tt.Playbook = &TeamPlaybook{ID: p.ID, Name: p.Name, Version: p.Version, Spec: p.Spec}
	m.saveTeam(tt)
	return tt.clone(), nil
}

func (p *Playbook) clone() Playbook {
	c := *p
	c.Spec = p.Spec.clone()
	c.History = slices.Clone(p.History)
	return c
}

func (s PlaybookSpec) clone() PlaybookSpec {
	c := s
	c.Roles = make([]Role, len(s.Roles))
	for i, r := range s.Roles {
		r.Agents, r.For = slices.Clone(r.Agents), slices.Clone(r.For)
		c.Roles[i] = r
	}
	c.Rules = slices.Clone(s.Rules)
	c.Escalate.Path = slices.Clone(s.Escalate.Path)
	return c
}

// persistPlaybook writes a playbook to the store; m.mu held.
func (m *Manager) persistPlaybook(p *Playbook) error {
	if m.store == nil {
		return nil
	}
	if err := m.store.PutPlaybook(p.clone()); err != nil {
		m.log.Error("saving a playbook failed", "playbook", p.ID, "err", err)
		return err
	}
	return nil
}
