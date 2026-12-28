package teams

import (
	"errors"
	"strings"
	"testing"

	"github.com/dateo/phei/internal/broker"
)

func leadSpec() *TaskSpec {
	return &TaskSpec{Goal: "Ship the login page.", DoneWhen: "go test ./... passes"}
}

// report is the run titled with title in alice's inbox, if any.
func report(b *broker.Broker, title string) (broker.RunView, bool) {
	_, runs := b.Inbox("alice")
	for _, r := range runs {
		if strings.Contains(r.Title, title) {
			return r, true
		}
	}
	return broker.RunView{}, false
}

func TestAssignToTheRunningLeader(t *testing.T) {
	b, m, team, f := spawnTeam(t, SpawnFree)
	notes(b, "lead")
	k, err := m.Assign("alice", team.ID, "Login page", leadSpec(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !k.Lead || k.To != "lead" || k.Status != TaskOpen || k.From != "" || k.SpawnAgent != "" {
		t.Fatalf("task: %+v", k)
	}
	if got := notes(b, "lead"); !strings.Contains(got, "from the human") || !strings.Contains(got, "action take, task "+k.ID) ||
		!strings.Contains(got, "go test ./... passes") {
		t.Fatalf("the leader is told: %q", got)
	}
	if _, err := m.Take("lead", k.ID); err != nil {
		t.Fatal(err)
	}
	// What the leader hands out meanwhile belongs to the lead task.
	sub, err := m.Spawn("alice", "lead", "claude-2", "Form", "Build the form.", SpawnOpts{})
	if err != nil || sub.Parent != k.ID {
		t.Fatalf("spawned: %+v %v", sub, err)
	}
	del, err := m.Delegate("alice", "lead", "", "Copy", "Write the copy.", TaskOpts{})
	if err != nil || del.Parent != k.ID {
		t.Fatalf("delegated: %+v %v", del, err)
	}
	_ = f
	done, err := m.Complete("lead", k.ID, true, "", &TaskReport{Summary: "Login page is in.", Verified: "go test ./...", Commit: "abc1234"})
	if err != nil || done.Status != TaskDone {
		t.Fatalf("complete: %+v %v", done, err)
	}
	r, ok := report(b, "Login page done")
	if !ok || !strings.Contains(r.Summary, "Login page is in.") || !strings.Contains(r.Title, "Team shop") {
		t.Fatalf("the human gets the report: %+v %v", r, ok)
	}
	// After it, the leader's tasks belong to nothing.
	if later, _ := m.Spawn("alice", "lead", "claude-2", "Later", "Later.", SpawnOpts{}); later.Parent != "" {
		t.Fatalf("later: %+v", later)
	}
}

func TestAssignStartsTheLeader(t *testing.T) {
	b, m := setup(t, nil)
	f := &fakeSpawner{}
	m.Spawner = f.spawn
	team, err := m.CreateStanding("alice", "shop", []string{"worker:box", "claude-1", "claude-2"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Assign("alice", team.ID, "Login page", leadSpec(), ""); !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "give the folder") {
		t.Fatalf("no leader and no folder: %v", err)
	}
	k, err := m.Assign("alice", "shop", "Login page", leadSpec(), "/src/shop")
	if err != nil {
		t.Fatal(err)
	}
	if k.SpawnAgent != "claude-1" || k.Root != "/src/shop" || k.Status != TaskSpawning || !k.Lead {
		t.Fatalf("task: %+v", k) // no leader agent: the first agent that is no worker
	}
	eventually(t, "spawner not called", func() bool { return len(f.calls()) == 1 })
	if got := f.calls()[0]; got.Agent != "claude-1" || got.Task != k.ID || !strings.Contains(got.Prompt, "which you lead") ||
		strings.Contains(got.Prompt, "action take") {
		t.Fatalf("request: %+v", got)
	}
	// The started session takes it and leads, pinned (the hook does this).
	openAs(t, b, "alice", "claude-1", "new")
	if _, err := m.TakeSpawned("alice", "new", team.ID, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join("alice", "new", team.ID, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetLeader("alice", team.ID, "new", true); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	spawned := m.spawned("new")
	m.mu.Unlock()
	if spawned {
		t.Fatal("a lead task's session is no spawned worker")
	}
	m.Report("new", func(i *Info) { i.GitRoot = "/src/shop-wt" })
	// The lead task holds no spawn place: with Max 1 its leader still spawns one.
	if _, err := m.Update("alice", team.ID, nil, nil, nil, &SpawnPolicy{Mode: SpawnFree, Max: 1}); err != nil {
		t.Fatal(err)
	}
	sub, err := m.Spawn("alice", "new", "claude-2", "Form", "Build the form.", SpawnOpts{})
	if err != nil || sub.Parent != k.ID {
		t.Fatalf("spawned: %+v %v", sub, err)
	}
	// Moving the lead task is refused: it is the leader, not a place.
	if _, err := m.Move("alice", k.ID, "claude-2", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("move: %v", err)
	}
}

func TestAssignFailureReachesTheHuman(t *testing.T) {
	b, m := setup(t, nil)
	f := &fakeSpawner{fail: errors.New("relay is older")}
	m.Spawner = f.spawn
	team, err := m.CreateStanding("alice", "shop", []string{"claude-1"}, "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	k, err := m.Assign("alice", team.ID, "Login page", leadSpec(), "/src/shop")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "not failed", func() bool { return m.Task(k.ID).Status == TaskFailed })
	if r, ok := report(b, "Login page failed"); !ok || !strings.Contains(r.Summary, "relay is older") {
		t.Fatalf("report: %+v %v", r, ok)
	}
}

func TestAssignRefusals(t *testing.T) {
	_, m, team, _ := spawnTeam(t, SpawnFree)
	for _, c := range []struct {
		principal, team, title string
		spec                   *TaskSpec
		want                   error
	}{
		{"alice", team.ID, "", leadSpec(), ErrInvalid},                    // no title
		{"alice", team.ID, "Login", nil, ErrInvalid},                      // no spec
		{"alice", team.ID, "Login", &TaskSpec{Goal: "x"}, ErrInvalid},     // no done_when
		{"alice", "t_0000000000000000", "Login", leadSpec(), ErrNotFound}, // no such team
		{"bob", team.ID, "Login", leadSpec(), ErrNotFound},                // not bob's
	} {
		if _, err := m.Assign(c.principal, c.team, c.title, c.spec, "/src"); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}

func TestStartAnOpenTask(t *testing.T) {
	b, m, team, f := spawnTeam(t, SpawnAsk)
	k, err := m.Delegate("alice", "lead", "", "Copy", "Write the copy.", TaskOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		principal, agent, root string
		want                   error
	}{
		{"bob", "claude-2", "", ErrNotFound},      // not bob's
		{"alice", "", "", ErrInvalid},             // no agent
		{"alice", "worker:box", "", ErrInvalid},   // a worker
		{"alice", "claude-9", "", ErrInvalid},     // not in the team
		{"alice", "claude-2", "shop", ErrInvalid}, // not a path
	} {
		if _, err := m.Start(c.principal, k.ID, c.agent, c.root); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	got, err := m.Start("alice", k.ID, "claude-2", "")
	if err != nil {
		t.Fatal(err)
	}
	// The human asked: no approval, in the delegator's repository.
	if got.Status != TaskSpawning || got.SpawnAgent != "claude-2" || got.Root != "/src/shop" || got.To != "" {
		t.Fatalf("started: %+v", got)
	}
	eventually(t, "spawner not called", func() bool { return len(f.calls()) == 1 })
	if r := f.calls()[0]; r.Task != k.ID || !strings.Contains(r.Prompt, "Write the copy.") {
		t.Fatalf("request: %+v", r)
	}
	if _, err := m.Start("alice", k.ID, "claude-2", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("started twice: %v", err)
	}
	// A lead task waiting for its leader starts the leader agent.
	lt, err := m.Assign("alice", team.ID, "Login", leadSpec(), "")
	if err != nil {
		t.Fatal(err)
	}
	got, err = m.Start("alice", lt.ID, "", "/src/other")
	if err != nil || got.SpawnAgent != "claude-1" || got.Root != "/src/other" {
		t.Fatalf("lead: %+v %v", got, err)
	}
	eventually(t, "leader spawner not called", func() bool { return len(f.calls()) == 2 })
	if r := f.calls()[1]; !strings.Contains(r.Prompt, "which you lead") {
		t.Fatalf("lead request: %+v", r)
	}
	_ = b
}
