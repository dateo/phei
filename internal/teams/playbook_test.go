package teams

import (
	"errors"
	"strings"
	"testing"
)

func featureSpec() PlaybookSpec {
	return PlaybookSpec{
		Flow: PlaybookFlow{Pstack: true, Goal: true},
		Roles: []Role{
			{Name: "builder", Agents: []string{"claude-3", "claude-4"}, Tier: TierByRule, Seats: 3},
			{Name: "lead", Agents: []string{"claude-2"}, Tier: TierDefault},
			{Name: "local", Agents: []string{"claude-local-1"}, For: []string{"private-data"}},
		},
		Rules: []Rule{
			{When: RuleWhen{Kind: "docs"}, Tier: TierSmall},
			{When: RuleWhen{Kind: "change", FilesLt: 4}, Tier: TierSmall},
			{When: RuleWhen{Risk: "high"}, Tier: TierLarge},
			{Otherwise: true, Tier: TierDefault},
		},
		Escalate: Escalation{AfterFailures: 2, Path: []string{TierSmall, TierDefault, TierLarge}},
	}
}

func TestPlaybookCheck(t *testing.T) {
	spec, err := featureSpec().check()
	if err != nil {
		t.Fatal(err)
	}
	if spec.Roles[1].Tier != "" {
		t.Fatalf("default tier is kept as empty: %q", spec.Roles[1].Tier)
	}
	for name, change := range map[string]func(*PlaybookSpec){
		"no roles":            func(s *PlaybookSpec) { s.Roles = nil },
		"bad role name":       func(s *PlaybookSpec) { s.Roles[0].Name = "Builder!" },
		"two roles same name": func(s *PlaybookSpec) { s.Roles[2].Name = "builder" },
		"agent in two roles":  func(s *PlaybookSpec) { s.Roles[2].Agents = []string{"claude-3"} },
		"role without agent":  func(s *PlaybookSpec) { s.Roles[2].Agents = []string{" "} },
		"unknown tier":        func(s *PlaybookSpec) { s.Roles[0].Tier = "huge" },
		"two leads":           func(s *PlaybookSpec) { s.Roles[1].Agents = []string{"claude-2", "claude-5"} },
		"too many seats":      func(s *PlaybookSpec) { s.Roles[0].Seats = 99 },
		"otherwise not last":  func(s *PlaybookSpec) { s.Rules[0] = Rule{Otherwise: true, Tier: TierSmall} },
		"empty rule":          func(s *PlaybookSpec) { s.Rules[0].When = RuleWhen{} },
		"unknown kind":        func(s *PlaybookSpec) { s.Rules[0].When.Kind = "poetry" },
		"unknown risk":        func(s *PlaybookSpec) { s.Rules[2].When.Risk = "medium" },
		"rule by_rule":        func(s *PlaybookSpec) { s.Rules[0].Tier = TierByRule },
		"short path":          func(s *PlaybookSpec) { s.Escalate.Path = []string{TierLarge} },
		"many failures":       func(s *PlaybookSpec) { s.Escalate.AfterFailures = 9 },
		"bad spawn mode":      func(s *PlaybookSpec) { s.Spawn = SpawnPolicy{Mode: "maybe"} },
	} {
		s := featureSpec()
		change(&s)
		if _, err := s.check(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPlaybookVersions(t *testing.T) {
	st := &memStore{teams: map[string]Team{}, tasks: map[string]Task{}}
	_, m := setup(t, st)
	p, err := m.SavePlaybook("alice", "", "feature", 0, featureSpec())
	if err != nil || p.Version != 1 || !strings.HasPrefix(p.ID, "pb_") {
		t.Fatalf("create: %+v %v", p, err)
	}
	if _, err := m.SavePlaybook("alice", "", "feature", 0, featureSpec()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a second playbook of the same name: %v", err)
	}
	if _, err := m.SavePlaybook("bob", "", "feature", 0, featureSpec()); err != nil {
		t.Fatalf("bob's own feature playbook: %v", err)
	}

	spec := featureSpec()
	spec.Roles[0].Seats = 2
	p2, err := m.SavePlaybook("alice", p.ID, "feature", 1, spec)
	if err != nil || p2.Version != 2 || len(p2.History) != 1 || p2.History[0].Version != 1 || p2.History[0].Spec.Roles[0].Seats != 3 {
		t.Fatalf("second version: %+v %v", p2, err)
	}
	if _, err := m.SavePlaybook("alice", p.ID, "feature", 1, spec); !errors.Is(err, ErrStale) {
		t.Fatalf("saving over a newer version: %v", err)
	}
	if _, err := m.SavePlaybook("bob", p.ID, "feature", 2, spec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob saved alice's playbook: %v", err)
	}
	for v := 2; v < 2+maxPlaybookVersions+3; v++ {
		if _, err := m.SavePlaybook("alice", p.ID, "feature", v, spec); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := m.Playbook("alice", p.ID)
	if len(got.History) != maxPlaybookVersions || got.History[len(got.History)-1].Version != got.Version-1 {
		t.Fatalf("history: %d versions, last %d, playbook at %d", len(got.History), got.History[len(got.History)-1].Version, got.Version)
	}
	if list := m.Playbooks("alice"); len(list) != 1 || list[0].ID != p.ID {
		t.Fatalf("alice's list: %+v", list)
	}

	// A restart loads them from the store.
	_, m2 := setup(t, st)
	if again, err := m2.Playbook("alice", p.ID); err != nil || again.Version != got.Version || len(again.History) != maxPlaybookVersions {
		t.Fatalf("after restart: %+v %v", again, err)
	}
	if err := m2.DeletePlaybook("bob", p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob deleted alice's playbook: %v", err)
	}
	if err := m2.DeletePlaybook("alice", p.ID); err != nil || len(st.playbooks) != 1 {
		t.Fatalf("delete: %v, %d left in the store", err, len(st.playbooks))
	}
}

func TestCreateFromPlaybook(t *testing.T) {
	_, m := setup(t, nil)
	p, err := m.SavePlaybook("alice", "", "feature", 0, featureSpec())
	if err != nil {
		t.Fatal(err)
	}
	team, err := m.CreateFromPlaybook("alice", "shop", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(team.Agents, ",") != "claude-2,claude-3,claude-4,claude-local-1" || team.LeaderAgent != "claude-2" {
		t.Fatalf("agents %v, leader %q", team.Agents, team.LeaderAgent)
	}
	if team.Spawn != (SpawnPolicy{Mode: SpawnAsk, Max: 4}) { // builder 3 + local 1
		t.Fatalf("spawn: %+v", team.Spawn)
	}
	if team.Playbook == nil || team.Playbook.ID != p.ID || team.Playbook.Version != 1 || len(team.Playbook.Spec.Rules) != 4 {
		t.Fatalf("playbook copy: %+v", team.Playbook)
	}

	// The team follows the playbook's latest version.
	spec := featureSpec()
	spec.Roles = spec.Roles[:2]
	if _, err := m.SavePlaybook("alice", p.ID, "feature", 1, spec); err != nil {
		t.Fatal(err)
	}
	got := m.team(team.ID)
	if got.Playbook.Version != 2 || len(got.Playbook.Spec.Roles) != 2 || strings.Join(got.Agents, ",") != "claude-2,claude-3,claude-4" ||
		got.Spawn.Max != 3 || got.LeaderAgent != "claude-2" {
		t.Fatalf("the team did not follow the edit: agents %v, spawn %+v, playbook %+v", got.Agents, got.Spawn, got.Playbook)
	}

	if _, err := m.CreateFromPlaybook("bob", "shop2", p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob used alice's playbook: %v", err)
	}
	spec.Spawn = SpawnPolicy{Mode: SpawnFree, Max: 2}
	p2, _ := m.SavePlaybook("alice", "", "sweep", 0, spec)
	if t2, err := m.CreateFromPlaybook("alice", "sweep1", p2.ID); err != nil || t2.Spawn != spec.Spawn {
		t.Fatalf("the playbook's own spawn policy: %+v %v", t2.Spawn, err)
	}
}
