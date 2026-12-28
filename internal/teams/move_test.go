package teams

import (
	"errors"
	"strings"
	"testing"
)

// withTrial gives rule 1 (kind docs → small) of team's playbook a trial.
func withTrial(t *testing.T, m *Manager, team Team, tr *Trial) {
	t.Helper()
	pb := m.team(team.ID).Playbook
	s := pb.Spec
	s.Rules = append([]Rule(nil), s.Rules...)
	s.Rules[0].Trial = tr
	if _, err := m.SavePlaybook("alice", pb.ID, pb.Name, pb.Version, s); err != nil {
		t.Fatal(err)
	}
}

func TestTrialEveryNthTask(t *testing.T) {
	b, m, team := routeTeam(t, false)
	withTrial(t, m, team, &Trial{Tier: TierDefault, Every: 2})
	var tiers, trials []string
	for range 4 {
		k, err := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
		if err != nil {
			t.Fatal(err)
		}
		tiers, trials = append(tiers, tierName(k.Tier)), append(trials, k.Trial)
		finish(t, b, m, k.ID, true, "done")
	}
	if strings.Join(tiers, ",") != "small,default,small,default" || strings.Join(trials, ",") != ",default,,default" {
		t.Fatalf("every second docs task is a trial: tiers %v, trials %v", tiers, trials)
	}
	// Other rules and escalations do not count towards the trial.
	k, err := m.Spawn("alice", "lead", "", "Port", "", SpawnOpts{Spec: spec("bug", "")})
	if err != nil || k.Trial != "" {
		t.Fatalf("another rule: %+v %v", k, err)
	}
	finish(t, b, m, k.ID, true, "done")
	k, _ = m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	if k.Trial != "" || k.Tier != TierSmall {
		t.Fatalf("fifth docs task: %+v", k)
	}
	failed := finish(t, b, m, k.ID, false, "broke")
	_ = failed
	again := escalatedFrom(t, m, k.ID)
	if again.Trial != "" || !strings.HasPrefix(again.Rule, "escalated") {
		t.Fatalf("an escalation is no trial: %+v", again)
	}
	finish(t, b, m, again.ID, true, "done")
	if k, _ = m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")}); k.Trial != TierDefault ||
		!strings.Contains(k.Rule, "trial of default, every 2 tasks") {
		t.Fatalf("sixth docs task: %+v", k)
	}
}

func TestTrialChecked(t *testing.T) {
	_, m, team := routeTeam(t, false)
	pb := m.team(team.ID).Playbook
	for _, tr := range []*Trial{{Tier: TierSmall, Every: 2}, {Tier: "huge", Every: 2}, {Tier: TierLarge, Every: 1}, {Tier: TierLarge, Every: 11}} {
		s := pb.Spec
		s.Rules = append([]Rule(nil), s.Rules...)
		s.Rules[0].Trial = tr
		if _, err := m.SavePlaybook("alice", pb.ID, pb.Name, pb.Version, s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("trial %+v: %v", tr, err)
		}
	}
}

func TestMoveNotStarted(t *testing.T) {
	_, m, team := routeTeam(t, false)
	k, err := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.Spawn("alice", "lead", "", "Port", "", SpawnOpts{Spec: spec("docs", "")})
	if err != nil || other.SpawnAgent != "claude-3" {
		t.Fatalf("second: %+v %v", other, err)
	}
	// Both seats are taken; the move frees the old one first.
	nt, err := m.Move("alice", k.ID, "claude-3", "claude-2 is at 86 % of its window")
	if err != nil {
		t.Fatal(err)
	}
	if nt.SpawnAgent != "claude-3" || nt.Tier != TierSmall || nt.Role != "builder" || nt.MovedFrom != k.ID ||
		nt.Rule != "rule 1 (kind docs) → small · moved from claude-2" || nt.Instructions != m.Task(k.ID).Instructions {
		t.Fatalf("moved: %+v", nt)
	}
	if nt.Status != TaskSpawning {
		t.Fatalf("the user decided, so phei does not ask again: %s", nt.Status)
	}
	old := m.Task(k.ID)
	if old.Status != TaskCancelled || old.MovedTo != nt.ID || !strings.Contains(old.Result, "claude-2 is at 86 %") {
		t.Fatalf("old: %+v", old)
	}

	for _, c := range []struct {
		principal, id, agent string
		want                 error
	}{
		{"alice", nt.ID, "claude-3", ErrInvalid}, // already there
		{"alice", nt.ID, "claude-1", ErrInvalid}, // not in role builder
		{"alice", nt.ID, "claude-9", ErrInvalid}, // not in the team
		{"alice", k.ID, "claude-2", ErrNotFound}, // over
		{"bob", nt.ID, "claude-2", ErrNotFound},  // not bob's
	} {
		if _, err := m.Move(c.principal, c.id, c.agent, ""); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	_ = team
}

func TestMoveRunningStopsItsSession(t *testing.T) {
	b, m, team := routeTeam(t, false)
	k, err := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "spawning", func() bool { return m.Task(k.ID).Status == TaskSpawning })
	openAs(t, b, "alice", "claude-2", "busy")
	if _, err := m.TakeSpawned("alice", "busy", team.ID, k.ID); err != nil {
		t.Fatal(err)
	}
	notes(b, "lead")
	nt, err := m.Move("alice", k.ID, "claude-3", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(nt.Instructions, "moved here from claude-2's session (task "+k.ID+")") {
		t.Fatalf("the successor is told where the work is: %q", nt.Instructions)
	}
	if got := notes(b, "busy"); !strings.Contains(got, "Stop now") || !strings.Contains(got, nt.ID) {
		t.Fatalf("the running session is stopped: %q", got)
	}
	if got := notes(b, "lead"); !strings.Contains(got, "moved task "+k.ID) {
		t.Fatalf("the leader is told: %q", got)
	}
}

func TestMoveReviewKeepsItsTask(t *testing.T) {
	b, m, _ := routeTeam(t, true)
	k, err := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	if err != nil {
		t.Fatal(err)
	}
	finish(t, b, m, k.ID, true, "done")
	rev := m.Task(m.Task(k.ID).Review)
	if rev.ID == "" {
		t.Fatalf("no review: %+v", m.Task(k.ID))
	}
	if _, err := m.Move("alice", rev.ID, "claude-2", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("claude-2 is not a reviewer: %v", err)
	}
	pb := m.team(rev.TeamID).Playbook
	sp := pb.Spec
	sp.Roles = append([]Role(nil), sp.Roles...)
	sp.Roles[2].Agents = []string{"claude-4", "claude-5"}
	if _, err := m.SavePlaybook("alice", pb.ID, pb.Name, pb.Version, sp); err != nil {
		t.Fatal(err)
	}
	nt, err := m.Move("alice", rev.ID, "claude-5", "")
	if err != nil || nt.ReviewOf != k.ID || nt.Role != "reviewer" || nt.Tier != TierLarge {
		t.Fatalf("moved review: %+v %v", nt, err)
	}
	if got := m.Task(k.ID); got.Review != nt.ID || got.ReviewState != ReviewPending {
		t.Fatalf("the task points to its new review: %+v", got)
	}
	finish(t, b, m, nt.ID, true, "looks right")
	if got := m.Task(k.ID); got.ReviewState != ReviewPassed {
		t.Fatalf("the moved review settles the task: %+v", got)
	}
}

// TestTellPlaybookTeams: a note on a playbook save reaches the leaders of
// its teams.
func TestTellPlaybookTeams(t *testing.T) {
	b, m, team := routeTeam(t, false)
	notes(b, "lead")
	pb := m.team(team.ID).Playbook
	saved, err := m.SavePlaybook("alice", pb.ID, pb.Name, pb.Version, pb.Spec)
	if err != nil {
		t.Fatal(err)
	}
	m.TellPlaybookTeams("bob", saved, "not bob's")
	m.TellPlaybookTeams("alice", saved, "the tuner: Use small for docs tasks")
	got := notes(b, "lead")
	if !strings.Contains(got, "Playbook feature of team shop is now version 2: the tuner: Use small for docs tasks") || strings.Contains(got, "bob") {
		t.Fatalf("leader got %q", got)
	}
}
