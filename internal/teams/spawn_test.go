package teams

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
)

// Leader spawning: a standing team's leader starts sessions on the team's
// agents, asked first (default) or freely, at most Spawn.Max at a time.

func TestSpawnPolicyDefaults(t *testing.T) {
	_, m := setup(t, nil)
	team, err := m.CreateStanding("alice", "shop", []string{"claude-1", "claude-2"}, "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if team.Spawn != (SpawnPolicy{Mode: SpawnAsk, Max: 3}) {
		t.Fatalf("defaults: %+v", team.Spawn)
	}
}

func TestSpawnPolicyOfAnOlderTeamGetsTheDefaults(t *testing.T) {
	store := &memStore{teams: map[string]Team{}, tasks: map[string]Task{}}
	store.teams["t_0000000000000001"] = Team{ID: "t_0000000000000001", Name: "old", Principal: "alice", Agents: []string{"claude-1"}}
	_, m := setup(t, store)
	if got := m.Teams("alice"); len(got) != 1 || got[0].Spawn != (SpawnPolicy{Mode: SpawnAsk, Max: 3}) {
		t.Fatalf("older team: %+v", got)
	}
}

func TestUpdateSetsTheSpawnPolicy(t *testing.T) {
	_, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-1"}, "")
	got, err := m.Update("alice", team.ID, nil, nil, nil, &SpawnPolicy{Mode: SpawnFree, Max: 5})
	if err != nil || got.Spawn != (SpawnPolicy{Mode: SpawnFree, Max: 5}) {
		t.Fatalf("update: %+v %v", got.Spawn, err)
	}
	for _, bad := range []SpawnPolicy{{Mode: "sometimes", Max: 3}, {Mode: SpawnAsk, Max: 0}, {Mode: SpawnAsk, Max: 21}} {
		if _, err := m.Update("alice", team.ID, nil, nil, nil, &bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v accepted: %v", bad, err)
		}
	}
	if got := m.Teams("alice")[0].Spawn; got != (SpawnPolicy{Mode: SpawnFree, Max: 5}) {
		t.Fatalf("a refused update changed it: %+v", got)
	}
}

// fakeSpawner records the sessions phei asks the stack to start.
type fakeSpawner struct {
	mu   sync.Mutex
	got  []SpawnRequest
	fail error
}

func (f *fakeSpawner) spawn(_ context.Context, r SpawnRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, r)
	return f.fail
}

func (f *fakeSpawner) calls() []SpawnRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SpawnRequest(nil), f.got...)
}

// spawnTeam: alice's team shop of claude-1 (leading, session "lead" in
// /src/shop) and claude-2, with a fake spawner.
func spawnTeam(t *testing.T, mode string) (*broker.Broker, *Manager, Team, *fakeSpawner) {
	t.Helper()
	b, m := setup(t, nil)
	f := &fakeSpawner{}
	m.Spawner = f.spawn
	team, err := m.CreateStanding("alice", "shop", []string{"claude-1", "claude-2", "worker:box"}, "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if mode != "" {
		if team, err = m.Update("alice", team.ID, nil, nil, nil, &SpawnPolicy{Mode: mode, Max: 2}); err != nil {
			t.Fatal(err)
		}
	}
	openAs(t, b, "alice", "claude-1", "lead")
	openAs(t, b, "alice", "claude-2", "other")
	for _, sid := range []string{"lead", "other"} {
		if _, err := m.Join("alice", sid, team.ID, "", false); err != nil {
			t.Fatal(err)
		}
	}
	m.Report("lead", func(i *Info) { i.GitRoot = "/src/shop" })
	if m.team(team.ID).Leader() != "lead" {
		t.Fatalf("leader: %+v", m.team(team.ID))
	}
	return b, m, team, f
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal(what)
}

// approval is the pending approval question in alice's inbox.
func approval(t *testing.T, b *broker.Broker) broker.QuestionView {
	t.Helper()
	var q broker.QuestionView
	eventually(t, "no approval question", func() bool {
		qs, _ := b.Inbox("alice")
		for _, x := range qs {
			if x.Status == broker.StatusPending && strings.HasPrefix(x.SessionID, "phei-spawn-") {
				q = x
				return true
			}
		}
		return false
	})
	return q
}

func TestSpawnFreeStartsTheSessionAtOnce(t *testing.T) {
	_, m, team, f := spawnTeam(t, SpawnFree)
	task, err := m.Spawn("alice", "lead", "claude-2", "Fix the tests", "Make go test pass.", SpawnOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if task.SpawnAgent != "claude-2" || task.Root != "/src/shop" || task.From != "lead" || task.To != "" {
		t.Fatalf("task: %+v", task)
	}
	eventually(t, "spawner not called", func() bool { return len(f.calls()) == 1 })
	got := f.calls()[0]
	if got.Agent != "claude-2" || got.Team != team.ID || got.Task != task.ID || got.Root != "/src/shop" ||
		got.Title != "Fix the tests" || // the session is named after its task
		!strings.Contains(got.Prompt, "Make go test pass.") || !strings.Contains(got.Prompt, task.ID) {
		t.Fatalf("request: %+v", got)
	}
	if st := m.Task(task.ID).Status; st != TaskSpawning {
		t.Fatalf("status %s", st)
	}
}

func TestSpawnAskWaitsForTheUsersYes(t *testing.T) {
	b, m, _, f := spawnTeam(t, "")
	task, err := m.Spawn("alice", "lead", "claude-2", "Fix the tests", "Make go test pass.", SpawnOpts{})
	if err != nil || task.Status != TaskApproval {
		t.Fatalf("%+v %v", task, err)
	}
	q := approval(t, b)
	if !strings.Contains(q.Prompt, "claude-2") || !strings.Contains(q.Prompt, "Fix the tests") || q.HeldBy != "" {
		t.Fatalf("question: %+v", q)
	}
	if len(f.calls()) != 0 {
		t.Fatal("spawned before the answer")
	}
	if _, err := b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage("true")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "spawner not called after yes", func() bool { return len(f.calls()) == 1 })
	eventually(t, "not spawning", func() bool { return m.Task(task.ID).Status == TaskSpawning })
}

func TestSpawnAskNoFailsTheTaskToTheLeader(t *testing.T) {
	b, m, _, f := spawnTeam(t, "")
	task, _ := m.Spawn("alice", "lead", "claude-2", "Fix the tests", "Make go test pass.", SpawnOpts{})
	q := approval(t, b)
	if _, err := b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage("false")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "not failed", func() bool { return m.Task(task.ID).Status == TaskFailed })
	if len(f.calls()) != 0 || !strings.Contains(m.Task(task.ID).Result, "declined") {
		t.Fatalf("%+v %v", m.Task(task.ID), f.calls())
	}
	eventually(t, "leader not told", func() bool {
		for _, msg := range messages(b, "lead") {
			if msg.Kind == broker.MsgResult && msg.TaskID == task.ID {
				return true
			}
		}
		return false
	})
}

// Review Focus 1: the approval belongs to the user, not to the leader.
func TestTheLeaderCannotAnswerItsOwnApproval(t *testing.T) {
	b, m, _, _ := spawnTeam(t, "")
	_, _ = m.Spawn("alice", "lead", "claude-2", "Fix the tests", "Make go test pass.", SpawnOpts{})
	q := approval(t, b)
	if _, err := m.AnswerQuestion(context.Background(), "alice", "lead", q.ID, json.RawMessage("true"), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("leader answered its approval: %v", err)
	}
	if _, err := m.ForwardQuestion("alice", "lead", q.ID, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("leader forwarded its approval: %v", err)
	}
}

// Review Focus 2: only the leader, only onto the team's agents.
func TestSpawnRefusals(t *testing.T) {
	_, m, _, f := spawnTeam(t, SpawnFree)
	cases := []struct {
		sid, agent string
		want       error
	}{
		{"other", "claude-1", ErrForbidden}, // not the leader
		{"lead", "claude-9", ErrInvalid},    // not in the team
		{"lead", "worker:box", ErrInvalid},  // a worker
		{"lead", "box", ErrInvalid},         // a worker by its name
	}
	for _, c := range cases {
		if _, err := m.Spawn("alice", c.sid, c.agent, "x", "y", SpawnOpts{}); !errors.Is(err, c.want) {
			t.Errorf("%s → %s: %v", c.sid, c.agent, err)
		}
	}
	if len(m.Tasks(m.Teams("alice")[0].ID)) != 0 || len(f.calls()) != 0 {
		t.Fatal("a refused spawn left something behind")
	}
}

func TestSpawnWithoutSpawnerOrGitRoot(t *testing.T) {
	_, m, _, _ := spawnTeam(t, SpawnFree)
	m.Report("lead", func(i *Info) { i.GitRoot = "" })
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "repository") {
		t.Fatalf("no git root: %v", err)
	}
	m.Spawner = nil
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "cannot start sessions") {
		t.Fatalf("no spawner: %v", err)
	}
}

// Review Focus 3: approvals still pending count toward the limit.
func TestSpawnLimitCountsPendingApprovals(t *testing.T) {
	b, m, _, _ := spawnTeam(t, SpawnAsk) // Max 2
	for range 2 {
		if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	_ = approval(t, b)
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "2") {
		t.Fatalf("third spawn: %v", err)
	}
}

// Review Focus 5: a spawner error fails the task, tells the leader and
// frees the place.
func TestSpawnerErrorFailsTheTaskAndFreesThePlace(t *testing.T) {
	b, m, _, f := spawnTeam(t, SpawnFree) // Max 2
	f.fail = errors.New("relay of claude-2 is not connected")
	for range 2 {
		task, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{})
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "not failed", func() bool { return m.Task(task.ID).Status == TaskFailed })
		if !strings.Contains(m.Task(task.ID).Result, "not connected") {
			t.Fatalf("result: %q", m.Task(task.ID).Result)
		}
	}
	eventually(t, "leader not told", func() bool {
		for _, msg := range messages(b, "lead") {
			if msg.Kind == broker.MsgResult && strings.Contains(msg.Text, "not connected") {
				return true
			}
		}
		return false
	})
	f.fail = nil
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); err != nil {
		t.Fatalf("place not freed: %v", err)
	}
}

func TestOpenApprovalsFailAfterARestart(t *testing.T) {
	store := &memStore{teams: map[string]Team{}, tasks: map[string]Task{}}
	store.tasks["k_1"] = Task{ID: "k_1", TeamID: "t_0000000000000001", Principal: "alice", SpawnAgent: "claude-2", Status: TaskApproval, Updated: time.Now()}
	_, m := setup(t, store)
	if got := m.Task("k_1"); got.Status != TaskFailed || !strings.Contains(got.Result, "restarted") {
		t.Fatalf("after restart: %+v", got)
	}
}

// The approval question of a spawn that failed with a restart stays in the
// user's inbox otherwise, where a yes starts nothing: nobody awaits it.
func TestOrphanedApprovalsAreCancelledAfterARestart(t *testing.T) {
	b, m, team, _ := spawnTeam(t, "")
	if _, err := m.Spawn("alice", "lead", "claude-2", "review", "do it", SpawnOpts{}); err != nil {
		t.Fatal(err)
	}
	q := approval(t, b)
	other, err := b.Ask(context.Background(), "lead", broker.AskRequest{Prompt: "a leader's own question", Kind: "confirm"})
	if err != nil {
		t.Fatal(err)
	}
	// After a restart: a new manager, the broker's questions restored.
	m2, err := New(b, nil, m.log)
	if err != nil {
		t.Fatal(err)
	}
	t2 := m.team(team.ID)
	m2.teams[team.ID] = &t2
	if n := m2.CancelOrphanedApprovals(context.Background()); n != 1 {
		t.Fatalf("cancelled %d, want 1", n)
	}
	open := map[string]bool{}
	qs, _ := b.Inbox("alice")
	for _, x := range qs {
		open[x.ID] = true
	}
	if open[q.ID] || !open[other.ID] {
		t.Fatalf("open after the restart: %v (approval %s, own question %s)", open, q.ID, other.ID)
	}
}

// Review fix: the leader frees a place by cancelling a spawned task.
func TestLeaderCancelsASpawnedTask(t *testing.T) {
	_, m, _, _ := spawnTeam(t, SpawnFree) // Max 2
	a, _ := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{})
	b2, _ := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{})
	if _, err := m.CancelSpawn("alice", "other", a.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member cancelled: %v", err)
	}
	if _, err := m.CancelSpawn("alice", "lead", a.ID); err != nil {
		t.Fatal(err)
	}
	if got := m.Task(a.ID); got.Status != TaskCancelled {
		t.Fatalf("cancelled: %+v", got)
	}
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); err != nil {
		t.Fatalf("place not freed: %v", err)
	}
	_ = b2
}

// Review fix: a spawned task whose session vanished without a SessionEnd
// does not hold its place forever.
func TestVanishedSpawnedSessionFreesItsPlace(t *testing.T) {
	b, m, _, _ := spawnTeam(t, SpawnFree) // Max 2
	m.SpawnGone = time.Millisecond
	for _, sid := range []string{"s1", "s2"} {
		task, _ := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{})
		eventually(t, "not spawning", func() bool { return m.Task(task.ID).Status == TaskSpawning })
		openAs(t, b, "alice", "claude-2", sid)
		if _, err := m.TakeSpawned("alice", sid, task.TeamID, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); err == nil {
		t.Fatal("over the limit while both sessions live")
	}
	time.Sleep(5 * time.Millisecond)
	openAs(t, b, "alice", "claude-2", "s2") // s2 still reports; s1 was killed without a SessionEnd
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{}); err != nil {
		t.Fatalf("the vanished session still holds its place: %v", err)
	}
}

// Review fix: an approval that arrives after the human took the agent out
// of the team does not start a session there.
func TestApprovalAfterTheAgentLeftTheTeam(t *testing.T) {
	b, m, team, f := spawnTeam(t, "")
	task, _ := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{})
	q := approval(t, b)
	agents := []string{"claude-1"}
	if _, err := m.Update("alice", team.ID, nil, &agents, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage("true")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "not failed", func() bool { return m.Task(task.ID).Status == TaskFailed })
	if len(f.calls()) != 0 {
		t.Fatal("started on an agent no longer in the team")
	}
}

// TestSpawnTierAndEscalation: the tier reaches the spawner and the task; a
// failed task can be tried again one tier up, naming it in escalated_from.
func TestSpawnTierAndEscalation(t *testing.T) {
	_, m, _, f := spawnTeam(t, SpawnFree)
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{Tier: "huge"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown tier: %v", err)
	}
	f.fail = errors.New("no")
	small, err := m.Spawn("alice", "lead", "claude-2", "Rename", "Rename Foo to Bar.", SpawnOpts{Tier: TierSmall})
	if err != nil || small.Tier != TierSmall {
		t.Fatalf("%+v %v", small, err)
	}
	eventually(t, "not failed", func() bool { return m.Task(small.ID).Status == TaskFailed })
	if got := f.calls()[0]; got.Tier != TierSmall {
		t.Fatalf("request tier %q", got.Tier)
	}
	f.fail = nil
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{EscalatedFrom: "k_nope"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown escalated_from: %v", err)
	}
	again, err := m.Spawn("alice", "lead", "claude-2", "Rename", "Rename Foo to Bar.", SpawnOpts{Tier: TierDefault, EscalatedFrom: small.ID})
	if err != nil || again.Tier != "" || again.EscalatedFrom != small.ID {
		t.Fatalf("escalated: %+v %v", again, err)
	}
	if _, err := m.Spawn("alice", "lead", "claude-2", "x", "y", SpawnOpts{EscalatedFrom: again.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("escalated from an unfinished task: %v", err)
	}
}
