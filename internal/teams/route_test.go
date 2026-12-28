package teams

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dateo/phei/internal/broker"
)

// routeTeam: alice's team shop from a playbook. claude-1 leads (session
// "lead" in /src/shop), claude-2 and claude-3 build on by_rule with 2 seats,
// claude-4 reviews on large. Escalation: twice along small, default, large.
func routeTeam(t *testing.T, review bool) (*broker.Broker, *Manager, Team) {
	t.Helper()
	b, m := setup(t, nil)
	m.Spawner = (&fakeSpawner{}).spawn
	spec := PlaybookSpec{
		Spawn: SpawnPolicy{Mode: SpawnFree, Max: 6},
		Roles: []Role{
			{Name: "lead", Agents: []string{"claude-1"}},
			{Name: "builder", Agents: []string{"claude-2", "claude-3"}, Tier: TierByRule, Seats: 2},
		},
		Rules: []Rule{
			{When: RuleWhen{Kind: "docs"}, Tier: TierSmall},
			{When: RuleWhen{Kind: "change", FilesLt: 4}, Tier: TierSmall},
			{When: RuleWhen{Risk: "high"}, Tier: TierLarge},
			{Otherwise: true, Tier: TierDefault},
		},
		Escalate: Escalation{AfterFailures: 2, Path: []string{TierSmall, TierDefault, TierLarge}},
	}
	if review {
		spec.Roles = append(spec.Roles, Role{Name: "reviewer", Agents: []string{"claude-4"}, Tier: TierLarge, Review: true})
	}
	pb, err := m.SavePlaybook("alice", "", "feature", 0, spec)
	if err != nil {
		t.Fatal(err)
	}
	team, err := m.CreateFromPlaybook("alice", "shop", pb.ID)
	if err != nil {
		t.Fatal(err)
	}
	openAs(t, b, "alice", "claude-1", "lead")
	if _, err := m.Join("alice", "lead", team.ID, "", false); err != nil {
		t.Fatal(err)
	}
	m.Report("lead", func(i *Info) { i.GitRoot = "/src/shop" })
	if m.team(team.ID).Leader() != "lead" {
		t.Fatalf("leader: %+v", m.team(team.ID))
	}
	return b, m, team
}

var sessions atomic.Int64

// finish has a session of the task's agent take the spawned task and
// report it done (ok) or failed.
func finish(t *testing.T, b *broker.Broker, m *Manager, id string, ok bool, summary string) Task {
	t.Helper()
	task := m.Task(id)
	eventually(t, "not spawning: "+id, func() bool { return m.Task(id).Status == TaskSpawning })
	sid := fmt.Sprintf("w%d", sessions.Add(1))
	openAs(t, b, "alice", task.SpawnAgent, sid)
	if _, err := m.TakeSpawned("alice", sid, task.TeamID, id); err != nil {
		t.Fatal(err)
	}
	got, err := m.Complete(sid, id, ok, "", &TaskReport{Summary: summary, Commit: "abc1234", Verified: "go test ./...", Branch: "spawn/x"})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func spec(kind, risk string, scope ...string) *TaskSpec {
	return &TaskSpec{Goal: "Do it", DoneWhen: "`go test ./...` passes", Kind: kind, Risk: risk, Scope: scope}
}

func TestRouteByRule(t *testing.T) {
	_, m, team := routeTeam(t, false)
	docs, err := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	if err != nil {
		t.Fatal(err)
	}
	if docs.Role != "builder" || docs.Tier != TierSmall || docs.SpawnAgent != "claude-2" || docs.Rule != "rule 1 (kind docs) → small" {
		t.Fatalf("docs: %+v", docs)
	}
	big, err := m.Spawn("alice", "lead", "", "Port the API", "", SpawnOpts{Spec: spec("change", "", "a", "b", "c", "d", "e")})
	if err != nil {
		t.Fatal(err)
	}
	if big.SpawnAgent != "claude-3" || big.Tier != "" || big.Rule != "rule 4 (otherwise) → default" {
		t.Fatalf("five files go past rule 2, and the less busy agent takes it: %+v", big)
	}
	if _, err := m.Spawn("alice", "lead", "", "Third", "", SpawnOpts{Spec: spec("docs", "")}); err == nil || !strings.Contains(err.Error(), "seats busy") {
		t.Fatalf("a third task in two seats: %v", err)
	}

	_, m, _ = routeTeam(t, true)
	if got, err := m.Spawn("alice", "lead", "", "Risky", "", SpawnOpts{Spec: spec("change", "high"), Tier: TierDefault}); err != nil ||
		got.Tier != "" || got.Rule != "set by the leader" {
		t.Fatalf("the leader's tier wins over the rules: %+v %v", got, err)
	}
	if got, err := m.Spawn("alice", "lead", "", "Risky", "", SpawnOpts{Spec: spec("bug", "high")}); err != nil || got.Tier != TierLarge {
		t.Fatalf("high risk: %+v %v", got, err)
	}
	if got, err := m.Spawn("alice", "lead", "claude-4", "Look", "", SpawnOpts{Spec: spec("", "")}); err != nil || got.Role != "reviewer" || got.Tier != TierLarge || got.Rule != "role reviewer" {
		t.Fatalf("an agent's own role and its tier: %+v %v", got, err)
	}
	for _, opts := range []SpawnOpts{{Role: "tester"}, {Role: "lead"}} {
		if _, err := m.Spawn("alice", "lead", "", "x", "y", opts); !errors.Is(err, ErrInvalid) {
			t.Fatalf("role %s: %v", opts.Role, err)
		}
	}
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{Role: "reviewer"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an agent outside the named role: %v", err)
	}
	_ = team
}

func TestSpawnWithoutAgentNeedsAPlaybook(t *testing.T) {
	_, m, _, _ := spawnTeam(t, SpawnFree)
	if _, err := m.Spawn("alice", "lead", "", "x", "y", SpawnOpts{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no agent, no playbook: %v", err)
	}
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{Role: "builder"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a role without a playbook: %v", err)
	}
}

func TestEscalation(t *testing.T) {
	b, m, _ := routeTeam(t, false)
	first, err := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	if err != nil {
		t.Fatal(err)
	}
	finish(t, b, m, first.ID, false, "links still broken")
	second := escalatedFrom(t, m, first.ID)
	if second.Tier != "" || second.Role != "builder" || second.Rule != "escalated after 1 of 2 failures" || !strings.Contains(second.Instructions, "links still broken") {
		t.Fatalf("second try: %+v", second)
	}
	if msgs := notes(b, "lead"); !strings.Contains(msgs, "tries it again on the default tier as task "+second.ID) {
		t.Fatalf("leader: %s", msgs)
	}
	finish(t, b, m, second.ID, false, "still broken")
	third := escalatedFrom(t, m, second.ID)
	if third.Tier != TierLarge || third.Rule != "escalated after 2 of 2 failures" {
		t.Fatalf("third try: %+v", third)
	}
	notes(b, "lead")
	finish(t, b, m, third.ID, false, "no luck")
	if msgs := notes(b, "lead"); !strings.Contains(msgs, "failed 3 times, the most the playbook tries again") {
		t.Fatalf("after the last try: %s", msgs)
	}
	for _, k := range m.Tasks(first.TeamID) {
		if k.EscalatedFrom == third.ID {
			t.Fatalf("a fourth try: %+v", k)
		}
	}
}

func escalatedFrom(t *testing.T, m *Manager, id string) Task {
	t.Helper()
	for _, k := range m.Tasks(m.Task(id).TeamID) {
		if k.EscalatedFrom == id {
			return k
		}
	}
	t.Fatalf("task %s was not tried again", id)
	return Task{}
}

func TestReview(t *testing.T) {
	b, m, _ := routeTeam(t, true)
	task, _ := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	done := finish(t, b, m, task.ID, true, "fixed the links")
	if done.Status != TaskDone || done.Review == "" || done.ReviewState != ReviewPending {
		t.Fatalf("done: %+v", done)
	}
	review := m.Task(done.Review)
	if review.ReviewOf != task.ID || review.Role != "reviewer" || review.SpawnAgent != "claude-4" || review.Tier != TierLarge ||
		!strings.Contains(review.Instructions, "commit: abc1234") || review.Spec.DoneWhen != "`go test ./...` passes" {
		t.Fatalf("review task: %+v", review)
	}
	if msgs := notes(b, "lead"); !strings.Contains(msgs, "phei has claude-4 (role reviewer) review it as task "+review.ID) {
		t.Fatalf("leader: %s", msgs)
	}
	finish(t, b, m, review.ID, true, "holds")
	if got := m.Task(task.ID); got.ReviewState != ReviewPassed || got.Status != TaskDone {
		t.Fatalf("after a passing review: %+v", got)
	}
	if m.Task(review.ID).Review != "" {
		t.Fatal("a review task was reviewed")
	}

	// A rejected task counts as failed and is tried again.
	task2, _ := m.Spawn("alice", "lead", "", "Fix the CHANGELOG", "", SpawnOpts{Spec: spec("docs", "")})
	done2 := finish(t, b, m, task2.ID, true, "done")
	notes(b, "lead")
	finish(t, b, m, done2.Review, false, "the dates are wrong")
	got := m.Task(task2.ID)
	if got.Status != TaskFailed || got.ReviewState != ReviewRejected || !strings.Contains(got.Result, "the dates are wrong") {
		t.Fatalf("after a rejecting review: %+v", got)
	}
	again := escalatedFrom(t, m, task2.ID)
	if msgs := notes(b, "lead"); !strings.Contains(msgs, "counts as failed now") || !strings.Contains(msgs, again.ID) {
		t.Fatalf("leader: %s", msgs)
	}
}

func TestFailedCheckRejects(t *testing.T) {
	b, m, _ := routeTeam(t, false)
	task, _ := m.Spawn("alice", "lead", "", "Fix the README", "", SpawnOpts{Spec: spec("docs", "")})
	finish(t, b, m, task.ID, true, "done")
	notes(b, "lead")
	if _, err := m.RecordCheck("alice", task.ID, TaskCheck{State: CheckFail, Command: "go test ./...", Exit: 1}); err != nil {
		t.Fatal(err)
	}
	if got := m.Task(task.ID); got.Status != TaskFailed {
		t.Fatalf("a done task with a failed check: %+v", got)
	}
	again := escalatedFrom(t, m, task.ID)
	if msgs := notes(b, "lead"); !strings.Contains(msgs, "exited 1") || !strings.Contains(msgs, again.ID) {
		t.Fatalf("leader: %s", msgs)
	}
}

func TestMatchRule(t *testing.T) {
	rules := []Rule{{When: RuleWhen{Kind: "change", FilesLt: 3}, Tier: TierSmall}, {When: RuleWhen{Risk: "high"}, Tier: TierLarge}}
	for _, c := range []struct {
		spec *TaskSpec
		tier string
	}{
		{spec("change", "", "a"), TierSmall},
		{spec("change", ""), ""}, // no scope: the size is unknown
		{spec("change", "high", "a", "b", "c"), TierLarge},
		{nil, ""},
	} {
		if got, _, _ := matchRule(rules, c.spec); got != c.tier {
			t.Errorf("%+v: %q, want %q", c.spec, got, c.tier)
		}
	}
}
