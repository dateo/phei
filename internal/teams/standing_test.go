package teams

import (
	"errors"
	"strings"
	"testing"

	"github.com/dateo/phei/internal/broker"
)

// Standing teams: made by the user from agents (not sessions), kept when no
// session is in them; only sessions of their agents may join; the user's
// leader agent leads whenever it has a session in the team.

func openAs(t *testing.T, b *broker.Broker, user, agent string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := b.OpenSession(id, user, agent); err != nil {
			t.Fatal(err)
		}
	}
}

func notes(b *broker.Broker, sid string) string {
	var out []string
	for _, m := range b.TakeMessages(sid, "") {
		out = append(out, m.Text)
	}
	return strings.Join(out, "\n")
}

func TestStandingTeamSurvivesItsLastSession(t *testing.T) {
	b, m := setup(t, nil)
	team, err := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3"}, "claude-3")
	if err != nil || !team.Standing() || team.LeaderAgent != "claude-3" {
		t.Fatalf("create: %+v %v", team, err)
	}
	openAs(t, b, "alice", "claude-2", "s2")
	if _, err := m.Join("alice", "s2", team.ID, "", false); err != nil {
		t.Fatal(err)
	}
	m.Leave("s2")
	if got := m.Teams("alice"); len(got) != 1 || got[0].ID != team.ID || len(got[0].Members) != 0 {
		t.Fatalf("after the last session left: %+v", got)
	}
}

func TestStandingTeamSurvivesRestart(t *testing.T) {
	store := &memStore{teams: map[string]Team{}, tasks: map[string]Task{}}
	_, m := setup(t, store)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2"}, "")
	_, m2 := setup(t, store)
	got := m2.Teams("alice")
	if len(got) != 1 || got[0].ID != team.ID || strings.Join(got[0].Agents, ",") != "claude-2" {
		t.Fatalf("after a restart: %+v", got)
	}
}

func TestJoinOnlyForMemberAgents(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "worker:w1"}, "")
	openAs(t, b, "alice", "claude-5", "s5")
	if _, err := m.Join("alice", "s5", team.ID, "", false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("claude-5 is no member: %v", err)
	}
	openAs(t, b, "alice", "phei-worker w1", "w1")
	if _, err := m.Join("alice", "w1", team.ID, "", true); err != nil {
		t.Fatalf("listed worker: %v", err)
	}
	openAs(t, b, "alice", "phei-worker w2", "w2")
	if _, err := m.Join("alice", "w2", team.ID, "", true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unlisted worker: %v", err)
	}
}

func TestJoinByIdAfterRename(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2"}, "")
	name := "store"
	if _, err := m.Update("alice", team.ID, &name, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	openAs(t, b, "alice", "claude-2", "s2")
	got, err := m.Join("alice", "s2", team.ID, "", false)
	if err != nil || got.ID != team.ID || got.Name != "store" {
		t.Fatalf("join by id after rename: %+v %v", got, err)
	}
}

func TestJoinMissingIdRefusedNameCreates(t *testing.T) {
	b, m := setup(t, nil)
	openAs(t, b, "alice", "claude-2", "s2", "s3")
	if _, err := m.Join("alice", "s2", "t_0123456789abcdef", "", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id: %v", err)
	}
	got, err := m.Join("alice", "s3", "adhoc", "", false)
	if err != nil || got.Name != "adhoc" || got.Standing() {
		t.Fatalf("a plain name still forms a team: %+v %v", got, err)
	}
}

func TestNamesUnique(t *testing.T) {
	_, m := setup(t, nil)
	if _, err := m.CreateStanding("alice", "shop", []string{"claude-2"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateStanding("alice", "shop", []string{"claude-3"}, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("taken name: %v", err)
	}
	if _, err := m.CreateStanding("alice", "bad name!", []string{"claude-3"}, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name: %v", err)
	}
	other, _ := m.CreateStanding("alice", "docs", []string{"claude-3"}, "")
	taken := "shop"
	if _, err := m.Update("alice", other.ID, &taken, nil, nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("rename to a taken name: %v", err)
	}
	if _, err := m.CreateStanding("bob", "shop", []string{"claude-2"}, ""); err != nil {
		t.Fatalf("another user's name is free: %v", err)
	}
}

func TestLeaderAgentTakesTheLead(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3"}, "claude-3")
	openAs(t, b, "alice", "claude-2", "s2")
	openAs(t, b, "alice", "claude-3", "s3")
	if _, err := m.Join("alice", "s2", team.ID, "", false); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Join("alice", "s3", team.ID, "", false)
	if got.Leader() != "s3" || got.Pinned != "s3" {
		t.Fatalf("leader agent's session should lead, pinned: %+v", got)
	}
	m.Leave("s3")
	if got, _ := m.TeamOf("s2"); got.Leader() != "s2" {
		t.Fatalf("election after the leader left: %+v", got)
	}
	openAs(t, b, "alice", "claude-3", "s3b")
	got, _ = m.Join("alice", "s3b", team.ID, "", false)
	if got.Leader() != "s3b" || got.Pinned != "s3b" {
		t.Fatalf("leader agent's next session takes the lead back: %+v", got)
	}
	// Choosing another leader agent re-pins at once.
	other := "claude-2"
	got, _ = m.Update("alice", team.ID, nil, nil, &other, nil)
	if got.Leader() != "s2" || got.Pinned != "s2" {
		t.Fatalf("new leader agent: %+v", got)
	}
}

func TestRemovingAnAgentTakesItsSessionsOut(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3"}, "")
	openAs(t, b, "alice", "claude-3", "s3")
	_, _ = m.Join("alice", "s3", team.ID, "", false)
	_ = notes(b, "s3")
	agents := []string{"claude-2"}
	if _, err := m.Update("alice", team.ID, nil, &agents, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.TeamOf("s3"); ok {
		t.Fatal("claude-3's session is still in the team")
	}
	if !strings.Contains(notes(b, "s3"), "shop") {
		t.Fatal("claude-3's session was not told")
	}
}

func TestAddAndRemoveSession(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2"}, "")
	openAs(t, b, "alice", "claude-2", "s2")
	openAs(t, b, "alice", "claude-5", "s5")
	if _, err := m.AddSession("alice", team.ID, "s5"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member agent added: %v", err)
	}
	if got, err := m.AddSession("alice", team.ID, "s2"); err != nil || got.member("s2") == nil {
		t.Fatalf("add: %+v %v", got, err)
	}
	if err := m.RemoveSession("alice", team.ID, "s2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.TeamOf("s2"); ok {
		t.Fatal("still in the team")
	}
}

func TestDeleteTellsMembersAndReturnsTasks(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3"}, "")
	openAs(t, b, "alice", "claude-2", "s2")
	openAs(t, b, "alice", "claude-3", "s3")
	_, _ = m.Join("alice", "s2", team.ID, "", false)
	_, _ = m.Join("alice", "s3", team.ID, "", false)
	_ = notes(b, "s3")
	if err := m.Delete("alice", team.ID); err != nil {
		t.Fatal(err)
	}
	if len(m.Teams("alice")) != 0 {
		t.Fatal("team still listed")
	}
	if _, ok := m.TeamOf("s3"); ok || !strings.Contains(notes(b, "s3"), "shop") {
		t.Fatal("member still in it, or not told")
	}
	if _, err := m.Join("alice", "s3", team.ID, "", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("joining the deleted team by id: %v", err)
	}
	if err := m.Delete("bob", team.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another user's delete: %v", err)
	}
}

// I1: a join must not undo the leader the human chose by session.
func TestUsersLeaderChoiceHoldsAgainstJoins(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3", "claude-4"}, "claude-3")
	openAs(t, b, "alice", "claude-3", "s3")
	openAs(t, b, "alice", "claude-2", "s2")
	openAs(t, b, "alice", "claude-4", "s4")
	_, _ = m.Join("alice", "s3", team.ID, "", false)
	_, _ = m.Join("alice", "s2", team.ID, "", false)
	if _, err := m.SetLeader("alice", team.ID, "s2", true); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Join("alice", "s4", team.ID, "", false)
	if got.Leader() != "s2" || got.Pinned != "s2" {
		t.Fatalf("a join undid the human's leader: %+v", got)
	}
}

// I2: a leftover (closed, never left) session of the leader agent does not
// keep its next session from leading.
func TestDeadLeaderSessionDoesNotBlockTheNext(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3"}, "claude-3")
	openAs(t, b, "alice", "claude-3", "s3")
	openAs(t, b, "alice", "claude-2", "s2")
	_, _ = m.Join("alice", "s3", team.ID, "", false)
	_, _ = m.Join("alice", "s2", team.ID, "", false)
	b.CloseSession("s3") // killed: no SessionEnd, no Leave
	openAs(t, b, "alice", "claude-3", "s3b")
	got, _ := m.Join("alice", "s3b", team.ID, "", false)
	if got.Leader() != "s3b" || got.Pinned != "s3b" {
		t.Fatalf("the leader agent's live session should lead: %+v", got)
	}
}

// I5: deleting a team drops its tasks and tells who worked on and who
// delegated them.
func TestDeleteTellsAboutDroppedTasks(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2", "claude-3"}, "claude-2")
	openAs(t, b, "alice", "claude-2", "s2")
	openAs(t, b, "alice", "claude-3", "s3")
	_, _ = m.Join("alice", "s2", team.ID, "", false)
	_, _ = m.Join("alice", "s3", team.ID, "", false)
	task, err := m.Delegate("alice", "s2", "s3", "Port the API", "see db/", TaskOpts{})
	if err != nil {
		t.Fatal(err)
	}
	_ = notes(b, "s2")
	_ = notes(b, "s3")
	if err := m.Delete("alice", team.ID); err != nil {
		t.Fatal(err)
	}
	if m.Task(task.ID).ID != "" {
		t.Fatal("the task outlived its team")
	}
	for _, sid := range []string{"s2", "s3"} {
		if !strings.Contains(notes(b, sid), "Port the API") {
			t.Fatalf("%s was not told about the dropped task", sid)
		}
	}
}

// I8: agents cannot join a standing team themselves, cannot take its name,
// and an agent's own leave holds across /clear like the human's.
func TestAgentsAndStandingTeams(t *testing.T) {
	b, m := setup(t, nil)
	team, _ := m.CreateStanding("alice", "shop", []string{"claude-2"}, "")
	openAs(t, b, "alice", "claude-2", "s2", "s2b")
	if _, err := m.JoinAsAgent("alice", "s2", team.ID, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an agent joined a standing team itself: %v", err)
	}
	if _, err := m.Create("alice", "s2b", "shop"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an agent took a standing team's name: %v", err)
	}
	m.SetProc("s2", "box:1")
	_, _ = m.Join("alice", "s2", team.ID, "", false) // started for it
	m.LeaveAsAgent("s2")
	if choice, ok := m.OverrideFor("box:1"); !ok || choice != "" {
		t.Fatalf("the agent's leave is not kept for its process: %q %v", choice, ok)
	}
}

// TestAgentsMakeAFormedTeamStanding: a team agents formed (no agent list)
// takes agents from the human: it becomes a standing team, and its leader
// and the members of those agents stay; without agents it stays refused.
func TestAgentsMakeAFormedTeamStanding(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "sub")
	team, err := m.Join("alice", "sub", "", "lead", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Update("alice", team.ID, nil, nil, nil, &SpawnPolicy{Mode: SpawnFree, Max: 2}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a formed team changed without agents: %v", err)
	}
	agents := []string{"claude-code", "claude-2"}
	got, err := m.Update("alice", team.ID, nil, &agents, nil, nil)
	if err != nil || !got.Standing() || len(got.Members) != 2 {
		t.Fatalf("update: %+v %v", got, err)
	}
	var leader string
	for _, mem := range got.Members {
		if mem.Role == RoleLeader {
			leader = mem.SessionID
		}
	}
	if leader != "lead" {
		t.Fatalf("leader %q, want lead: %+v", leader, got.Members)
	}
	if m.Teams("alice")[0].Spawn.Max == 0 {
		t.Fatalf("no spawn policy for the now standing team: %+v", m.Teams("alice")[0])
	}
}
