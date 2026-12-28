package hooks

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/teams"
)

// A session the team leader spawned ($PHEI_TASK, no $PHEI_WORKER) is an
// ordinary interactive session that works on its task.

type spawnFixture struct {
	*fixture
	tm   *teams.Manager
	team teams.Team
}

// spawnSetup: alice's standing team shop of claude-1 (leading, session
// "lead") and claude-2, spawning freely.
func spawnSetup(t *testing.T) *spawnFixture {
	t.Helper()
	f := setup(t, settings.ModePhei)
	tm, err := teams.New(f.b, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.b.OnSessionClose(tm.SessionClosed)
	f.h.SetTeams(tm)
	tm.Spawner = func(context.Context, teams.SpawnRequest) error { return nil }
	team, err := tm.CreateStanding("alice", "shop", []string{"claude-1", "claude-2"}, "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if team, err = tm.Update("alice", team.ID, nil, nil, nil, &teams.SpawnPolicy{Mode: teams.SpawnFree, Max: 3}); err != nil {
		t.Fatal(err)
	}
	_, _ = f.b.OpenSession("lead", "alice", "claude-1")
	if _, err := tm.Join("alice", "lead", team.ID, "", false); err != nil {
		t.Fatal(err)
	}
	tm.Report("lead", func(i *teams.Info) { i.GitRoot = "/src/shop" })
	return &spawnFixture{fixture: f, tm: tm, team: team}
}

// spawn has the leader spawn a session of agent and waits until it is started.
func (f *spawnFixture) spawn(agent string) teams.Task {
	f.t.Helper()
	task, err := f.tm.Spawn("alice", "lead", agent, "Fix the tests", "Make go test pass.", teams.SpawnOpts{})
	if err != nil {
		f.t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); f.tm.Task(task.ID).Status != teams.TaskSpawning; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatalf("not spawning: %+v", f.tm.Task(task.ID))
		}
	}
	return task
}

// hook sends an event of Claude Code session id, started with $PHEI_AGENT
// agent for task.
func (f *spawnFixture) hook(id, agent, task, event string, fields map[string]any, wait time.Duration) map[string]any {
	f.t.Helper()
	in := map[string]any{"session_id": id, "hook_event_name": event, "cwd": "/src/shop.worktrees/" + task,
		"phei": map[string]any{"agent": agent, "team": f.team.ID, "task": task}}
	for k, v := range fields {
		in[k] = v
	}
	body, _ := json.Marshal(in)
	out, err := f.h.Handle(context.Background(), "alice", body, wait)
	if err != nil {
		f.t.Fatalf("%s: %v", event, err)
	}
	return out
}

func (f *spawnFixture) leaderTold(taskID, text string) bool {
	for _, m := range f.b.TakeMessages("lead", "") {
		if m.Kind == broker.MsgResult && m.TaskID == taskID && strings.Contains(m.Text, text) {
			return true
		}
	}
	return false
}

func TestSpawnedSessionTakesItsTask(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-2")
	out := f.hook("s1", "claude-2", task.ID, "SessionStart", nil, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskAssigned || got.Assignee != "cc-s1" {
		t.Fatalf("task: %+v", got)
	}
	if team, ok := f.tm.TeamOf("cc-s1"); !ok || team.ID != f.team.ID {
		t.Fatalf("not in the team: %+v", team)
	}
	if ctx := hookContext(out); !strings.Contains(ctx, task.ID) || !strings.Contains(ctx, "team shop") {
		t.Fatalf("context: %q", ctx)
	}
	// Not headless: in phei mode its stop waits for the human like any
	// interactive session's.
	f.hook("s1", "claude-2", task.ID, "UserPromptSubmit", map[string]any{"prompt": "go"}, 0)
	start := time.Now()
	f.hook("s1", "claude-2", task.ID, "Stop", map[string]any{"last_assistant_message": "half way"}, 300*time.Millisecond)
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("the spawned session's stop did not wait: treated as headless")
	}
}

// Review Focus 4: a session spawned on the leader's own agent does not take
// the lead.
func TestSpawnedSessionOfTheLeaderAgentDoesNotLead(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-1")
	f.hook("s1", "claude-1", task.ID, "SessionStart", nil, 0)
	if team, _ := f.tm.TeamOf("cc-s1"); team.Leader() != "lead" {
		t.Fatalf("the spawned session took the lead: %+v", team)
	}
	// Nor when another session of the leader agent joins later.
	_, _ = f.b.OpenSession("lead2", "alice", "claude-1")
	f.tm.Leave("lead")
	if _, err := f.tm.Join("alice", "lead2", f.team.ID, "", false); err != nil {
		t.Fatal(err)
	}
	if team, _ := f.tm.TeamOf("cc-s1"); team.Leader() != "lead2" {
		t.Fatalf("leader after a new leader session: %+v", team)
	}
}

func TestSpawnedTaskFailsOnTheUsageLimit(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-2")
	f.hook("s1", "claude-2", task.ID, "SessionStart", nil, 0)
	f.hook("s1", "claude-2", task.ID, "StopFailure", map[string]any{"error": "rate_limit", "error_details": "429 weekly limit"}, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskFailed || !strings.Contains(got.Result, "429 weekly limit") {
		t.Fatalf("task: %+v", got)
	}
	if !f.leaderTold(task.ID, "429 weekly limit") {
		t.Fatal("leader not told")
	}
}

func TestSpawnedTaskSurvivesClear(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-2")
	f.hook("s1", "claude-2", task.ID, "SessionStart", nil, 0)
	f.hook("s1", "claude-2", task.ID, "SessionEnd", map[string]any{"reason": "clear"}, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskAssigned {
		t.Fatalf("after /clear: %+v", got)
	}
	f.hook("s2", "claude-2", task.ID, "SessionStart", map[string]any{"source": "clear"}, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskAssigned || got.Assignee != "cc-s2" {
		t.Fatalf("the next session did not take it over: %+v", got)
	}
}

func TestSpawnedTaskFailsWhenTheSessionEnds(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-2")
	f.hook("s1", "claude-2", task.ID, "SessionStart", nil, 0)
	f.hook("s1", "claude-2", task.ID, "SessionEnd", map[string]any{"reason": "prompt_input_exit"}, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskFailed || !strings.Contains(got.Result, "without a result") {
		t.Fatalf("task: %+v", got)
	}
	if !f.leaderTold(task.ID, "without a result") {
		t.Fatal("leader not told")
	}
}

// Resume after a restart: the old session vanished without a SessionEnd;
// the resumed one takes the task over. A second session while the first
// still runs does not.
func TestResumedSessionTakesTheTaskOver(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-2")
	f.hook("s1", "claude-2", task.ID, "SessionStart", nil, 0)
	f.hook("s2", "claude-2", task.ID, "SessionStart", map[string]any{"source": "resume"}, 0)
	if got := f.tm.Task(task.ID); got.Assignee != "cc-s1" {
		t.Fatalf("taken from a live session: %+v", got)
	}
	f.tm.LeaderTTL = 0 // cc-s1 no longer counts as alive
	f.hook("s3", "claude-2", task.ID, "SessionStart", map[string]any{"source": "resume"}, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskAssigned || got.Assignee != "cc-s3" {
		t.Fatalf("not taken over: %+v", got)
	}
}

// A completed spawned task reaches the leader as a result.
func TestSpawnedTaskCompletes(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-2")
	f.hook("s1", "claude-2", task.ID, "SessionStart", nil, 0)
	if _, err := f.tm.Complete("cc-s1", task.ID, true, "all green on spawn/shop/"+task.ID, nil); err != nil {
		t.Fatal(err)
	}
	if !f.leaderTold(task.ID, "all green") {
		t.Fatal("leader not told")
	}
	f.hook("s1", "claude-2", task.ID, "SessionEnd", map[string]any{"reason": "prompt_input_exit"}, 0)
	if got := f.tm.Task(task.ID); got.Status != teams.TaskDone {
		t.Fatalf("ending after done changed it: %+v", got)
	}
}

// Review fix: a session started with $PHEI_TASK never takes the lead, even
// after its task ended or when it could not take its task.
func TestSpawnedSessionNeverLeadsAfterItsTask(t *testing.T) {
	f := spawnSetup(t)
	task := f.spawn("claude-1")
	f.hook("s1", "claude-1", task.ID, "SessionStart", nil, 0)
	if _, err := f.tm.Complete("cc-s1", task.ID, true, "done", nil); err != nil {
		t.Fatal(err)
	}
	leader := "claude-1"
	if _, err := f.tm.Update("alice", f.team.ID, nil, nil, &leader, nil); err != nil { // the human re-saves the leader
		t.Fatal(err)
	}
	if team, _ := f.tm.TeamOf("cc-s1"); team.Leader() != "lead" {
		t.Fatalf("finished spawned session took the lead: %+v", team)
	}
	// A late session whose task is gone joins, but does not lead.
	f.hook("s2", "claude-1", task.ID, "SessionStart", nil, 0)
	if team, _ := f.tm.TeamOf("cc-s2"); team.Leader() != "lead" {
		t.Fatalf("a spawned session without its task took the lead: %+v", team)
	}
}

// A session phei started for the human's task for the leader takes the
// lead, pinned, and works on that task.
func TestSessionStartedForALeadTaskLeads(t *testing.T) {
	f := spawnSetup(t)
	f.tm.Leave("lead")
	task, err := f.tm.Assign("alice", f.team.ID, "Login page", &teams.TaskSpec{Goal: "Ship it.", DoneWhen: "go test ./... passes"}, "/src/shop")
	if err != nil || task.SpawnAgent != "claude-1" {
		t.Fatalf("assign: %+v %v", task, err)
	}
	for deadline := time.Now().Add(2 * time.Second); f.tm.Task(task.ID).Status != teams.TaskSpawning; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not spawning: %+v", f.tm.Task(task.ID))
		}
	}
	out := f.hook("s1", "claude-1", task.ID, "SessionStart", nil, 0)
	team, _ := f.tm.TeamOf("cc-s1")
	if team.Leader() != "cc-s1" || team.Pinned != "cc-s1" {
		t.Fatalf("the lead task's session does not lead: %+v", team)
	}
	if got := f.tm.Task(task.ID); got.Status != teams.TaskAssigned || got.Assignee != "cc-s1" {
		t.Fatalf("task: %+v", got)
	}
	if ctx := hookContext(out); !strings.Contains(ctx, "you are its leader") || !strings.Contains(ctx, task.ID) {
		t.Fatalf("context: %q", ctx)
	}
}
