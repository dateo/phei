package teams

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/drivers"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/pkg/driver"
)

func setup(t *testing.T, store Store) (*broker.Broker, *Manager) {
	t.Helper()
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{ID: "alice", Routes: []config.Route{{Driver: "inbox"}}}, {ID: "bob", Routes: []config.Route{{Driver: "inbox"}}}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	b = broker.New(cfg, host, func(string, string, time.Time) string { return "" }, log)
	if err := host.Register(context.Background(), drivers.Inbox{}); err != nil {
		t.Fatal(err)
	}
	m, err := New(b, store, log)
	if err != nil {
		t.Fatal(err)
	}
	b.OnSessionClose(m.SessionClosed)
	return b, m
}

func open(t *testing.T, b *broker.Broker, user string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := b.OpenSession(id, user, "claude-code"); err != nil {
			t.Fatal(err)
		}
	}
}

// messages takes sid's messages from other agents.
func messages(b *broker.Broker, sid string) []broker.Message {
	var out []broker.Message
	for _, m := range b.TakeMessages(sid, "") {
		if m.FromSession != "" {
			out = append(out, m)
		}
	}
	return out
}

// TestLeadersAndMembers: an agent joining another forms a team the other
// leads; workers never lead; the lead passes on when the leader leaves or
// goes away, and only the leader hands it over.
func TestLeadersAndMembers(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "a1", "a2", "a3")
	open(t, b, "bob", "b1")

	team, err := m.Join("alice", "a2", "", "a1", false)
	if err != nil || team.Leader() != "a1" || len(team.Members) != 2 {
		t.Fatalf("join: %+v %v", team, err)
	}
	if _, err := m.Join("alice", "a3", team.Name, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join("bob", "b1", "", "a1", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob joined alice's agent: %v", err)
	}
	if _, err := m.Lead("alice", "a2", "a3"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member handed over the lead: %v", err)
	}
	if _, err := m.Lead("alice", "a1", "a3"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a worker got the lead: %v", err)
	}
	if got, _ := m.Lead("alice", "a1", "a2"); got.Leader() != "a2" {
		t.Fatalf("hand-over: %+v", got)
	}
	m.Leave("a2")
	if got, _ := m.TeamOf("a1"); got.Leader() != "a1" {
		t.Fatalf("after the leader left: %+v", got)
	}
	b.CloseSession("a1") // the only member that can lead
	if got, _ := m.TeamOf("a3"); got.Leader() != "" {
		t.Fatalf("a worker leads: %+v", got)
	}
	if len(m.Teams("bob")) != 0 || len(m.Teams("alice")) != 1 {
		t.Fatalf("teams: %+v %+v", m.Teams("bob"), m.Teams("alice"))
	}
}

// TestQuestionsGoThroughTheLeader: a subordinate's ordinary question waits
// with the leader, who answers it or forwards it; sensitive questions,
// questions to the human, and questions the leader leaves alone reach the
// human.
func TestQuestionsGoThroughTheLeader(t *testing.T) {
	b, m := setup(t, nil)
	m.LeaderWait = 50 * time.Millisecond
	open(t, b, "alice", "lead", "sub", "other")
	if _, err := m.Join("alice", "sub", "", "lead", false); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ask := func(prompt string, sensitive, toHuman bool) broker.QuestionView {
		req := broker.AskRequest{Prompt: prompt, Kind: driver.KindChoice, Sensitive: sensitive,
			Options: []driver.Option{{ID: "pg", Label: "Postgres"}, {ID: "my", Label: "MySQL"}}}
		m.RouteAsk("sub", &req, toHuman)
		q, err := b.Ask(ctx, "sub", req)
		if err != nil {
			t.Fatal(err)
		}
		m.Held(q)
		return q
	}

	q := ask("Which database?", false, false)
	if q.HeldBy != "lead" {
		t.Fatalf("not held: %+v", q)
	}
	got := messages(b, "lead")
	if len(got) != 1 || got[0].Kind != broker.MsgQuestion || got[0].QuestionID != q.ID || !strings.Contains(got[0].Text, "2. MySQL (id my)") {
		t.Fatalf("leader got %+v", got)
	}
	if _, err := m.AnswerQuestion(ctx, "alice", "other", q.ID, json.RawMessage(`"pg"`), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a stranger answered: %v", err)
	}
	v, err := m.AnswerQuestion(ctx, "alice", "lead", q.ID, json.RawMessage(`"pg"`), "")
	if err != nil || v.Status != broker.StatusAnswered || v.Answer.Via != "team" || !strings.Contains(v.Answer.By, "team leader") {
		t.Fatalf("answer: %+v %v", v, err)
	}

	q = ask("Which port?", false, false)
	v, err = m.ForwardQuestion("alice", "lead", q.ID, "we use 5432 elsewhere")
	if err != nil || v.HeldBy != "" || !strings.Contains(v.Prompt, "(The team leader adds: we use 5432 elsewhere)") {
		t.Fatalf("forward: %+v %v", v, err)
	}

	for _, q := range []broker.QuestionView{ask("A secret?", true, false), ask("Direct?", false, true)} {
		if q.HeldBy != "" {
			t.Fatalf("held: %+v", q)
		}
	}
	q = ask("Nobody answers?", false, false)
	time.Sleep(150 * time.Millisecond)
	if v, _ := b.Question("alice", q.ID); v.HeldBy != "" {
		t.Fatalf("still held after the wait: %+v", v)
	}
	// The leader's own questions go to the human.
	req := broker.AskRequest{Prompt: "Mine?", Kind: driver.KindConfirm}
	m.RouteAsk("lead", &req, false)
	if req.HoldFor != "" {
		t.Fatalf("the leader's question is held: %q", req.HoldFor)
	}
}

// TestTasks: a task goes to a free worker, its result to the delegator; a
// usage limit sends it back to the team and keeps the worker idle a while.
func TestTasks(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "w1", "w2", "sub")
	m.Join("alice", "sub", "", "lead", false)
	m.Join("alice", "w1", "", "lead", true)
	m.Join("alice", "w2", "", "lead", true)
	ctx := context.Background()

	if _, err := m.Delegate("alice", "lead", "", "", "x", TaskOpts{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a task without a title: %v", err)
	}
	task, err := m.Delegate("alice", "lead", "", "Write the migration", "Add a users.email index on branch db.", TaskOpts{})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := m.NextTask(ctx, "w1", time.Second)
	if !ok || got.ID != task.ID || got.Status != TaskAssigned || got.Assignee != "w1" {
		t.Fatalf("worker got %+v %v", got, ok)
	}
	if _, ok := m.NextTask(ctx, "w2", 20*time.Millisecond); ok {
		t.Fatal("a task went out twice")
	}

	// w1 hits its usage limit: the task is open again, w2 takes it.
	m.Limited("w1", "429 Too Many Requests")
	if v := m.Task(task.ID); v.Status != TaskOpen || !strings.Contains(v.Note, "usage limit") {
		t.Fatalf("after the limit: %+v", v)
	}
	if note := messages(b, "lead"); len(note) != 1 || !strings.Contains(note[0].Text, "is open again") {
		t.Fatalf("leader got %+v", note)
	}
	if _, ok := m.NextTask(ctx, "w1", 20*time.Millisecond); ok {
		t.Fatal("a limited worker got a task")
	}
	got, ok = m.NextTask(ctx, "w2", time.Second)
	if !ok || got.ID != task.ID || got.Attempts != 2 {
		t.Fatalf("second worker: %+v %v", got, ok)
	}
	if _, err := m.Complete("w1", task.ID, true, "x", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old assignee completed it: %v", err)
	}
	done, err := m.Complete("w2", task.ID, true, "Index added, branch db, commit abc123.", nil)
	if err != nil || done.Status != TaskDone {
		t.Fatalf("complete: %+v %v", done, err)
	}
	if res := messages(b, "lead"); len(res) != 1 || res[0].Kind != broker.MsgResult || !strings.Contains(res[0].Text, "commit abc123") {
		t.Fatalf("delegator got %+v", res)
	}

	// A task for a named member reaches it as a message; it takes it.
	task, _ = m.Delegate("alice", "lead", "sub", "Review the migration", "Read branch db.", TaskOpts{})
	if msg := messages(b, "sub"); len(msg) != 1 || msg[0].Kind != broker.MsgTask || msg[0].TaskID != task.ID {
		t.Fatalf("member got %+v", msg)
	}
	if _, ok := m.NextTask(ctx, "w2", 20*time.Millisecond); ok {
		t.Fatal("a worker took a task meant for a member")
	}
	if got, err := m.Take("sub", ""); err != nil || got.ID != task.ID {
		t.Fatalf("take: %+v %v", got, err)
	}
	// The member's session ends: its task is open again.
	b.CloseSession("sub")
	if v := m.Task(task.ID); v.Status != TaskOpen || v.To != "" {
		t.Fatalf("after the member left: %+v", v)
	}
}

// TestPeersMessagesAndStatus: members see each other's work and pressure;
// only the leader stops a member.
func TestPeersMessagesAndStatus(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "lead", "sub")
	m.Join("alice", "sub", "", "lead", false)
	ctx := context.Background()
	run, _ := b.StartRun(ctx, "sub", "Port the API", "", "")
	m.Report("sub", func(i *Info) { i.Host, i.State, i.Compactions = "box", StateWorking, 2 })

	v, ok := m.Status("alice", "lead")
	if !ok || v.Role != RoleLeader || len(v.Peers) != 2 {
		t.Fatalf("status: %+v", v)
	}
	sub := v.Peers[1]
	if sub.Run == nil || sub.Run.ID != run.ID || sub.Info.Compactions != 2 || sub.Label != "claude-code sub on box" {
		t.Fatalf("peer: %+v", sub)
	}
	if _, err := m.Message("sub", "lead", broker.MsgStop, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member stopped the leader: %v", err)
	}
	if _, err := m.Message("lead", "sub", broker.MsgStop, ""); err != nil {
		t.Fatal(err)
	}
	if got := messages(b, "sub"); len(got) != 1 || got[0].Kind != broker.MsgStop || got[0].FromSession != "lead" {
		t.Fatalf("sub got %+v", got)
	}
}

// TestSameRepository: an agent starting where another works makes phei
// ask the human whether it should join; yes makes it a subordinate. In the
// same checkout it is told to use a worktree.
func TestSameRepository(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "first", "second")
	m.Report("first", func(i *Info) { i.Repo, i.GitRoot = "git@example.org:shop.git", "/src/shop" })
	m.Report("second", func(i *Info) { i.Repo, i.GitRoot = "git@example.org:shop.git", "/src/shop" })
	hint := m.Observe(context.Background(), "alice", "second")
	if !strings.Contains(hint, "git worktree add") {
		t.Fatalf("hint: %q", hint)
	}
	qs, _ := b.Inbox("alice")
	if len(qs) != 1 || !strings.Contains(qs[0].Prompt, "started in shop") || !strings.Contains(qs[0].Prompt, "Join its team") {
		t.Fatalf("questions: %+v", qs)
	}
	m.Observe(context.Background(), "alice", "second") // asks once
	if qs, _ := b.Inbox("alice"); len(qs) != 1 {
		t.Fatalf("asked again: %d", len(qs))
	}
	if _, err := b.Answer(context.Background(), qs[0].ID, "alice", "matrix", json.RawMessage("true")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if team, ok := m.TeamOf("second"); ok && team.Leader() == "first" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not joined after yes")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// memStore is a Store in memory.
type memStore struct {
	mu        sync.Mutex
	teams     map[string]Team
	tasks     map[string]Task
	playbooks map[string]Playbook
}

func (s *memStore) PutTeam(t Team) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teams[t.ID] = t
	return nil
}
func (s *memStore) DeleteTeam(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.teams, id)
	return nil
}
func (s *memStore) PutTask(t Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[t.ID] = t
	return nil
}
func (s *memStore) PutPlaybook(p Playbook) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.playbooks == nil {
		s.playbooks = map[string]Playbook{}
	}
	s.playbooks[p.ID] = p
	return nil
}
func (s *memStore) DeletePlaybook(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.playbooks, id)
	return nil
}
func (s *memStore) LoadPlaybooks() ([]Playbook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Playbook
	for _, p := range s.playbooks {
		out = append(out, p)
	}
	return out, nil
}
func (s *memStore) DeleteTask(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, id)
	return nil
}
func (s *memStore) LoadTeams() (out []Team, _ error) {
	for _, t := range s.teams {
		out = append(out, t)
	}
	return out, nil
}
func (s *memStore) LoadTasks() (out []Task, _ error) {
	for _, t := range s.tasks {
		out = append(out, t)
	}
	return out, nil
}

// TestRestart: teams and open tasks survive a restart; tasks finished
// long ago are dropped.
func TestRestart(t *testing.T) {
	st := &memStore{teams: map[string]Team{}, tasks: map[string]Task{}}
	b, m := setup(t, st)
	open(t, b, "alice", "lead", "sub")
	team, _ := m.Join("alice", "sub", "", "lead", false)
	task, _ := m.Delegate("alice", "lead", "", "Keep me", "open", TaskOpts{})
	old := Task{ID: "k_old", TeamID: team.ID, Status: TaskDone, Updated: time.Now().Add(-8 * 24 * time.Hour)}
	st.tasks[old.ID] = old

	b2, m2 := setup(t, st)
	open(t, b2, "alice", "lead", "sub")
	if got, ok := m2.TeamOf("sub"); !ok || got.Leader() != "lead" {
		t.Fatalf("team after restart: %+v %v", got, ok)
	}
	if m2.Task(task.ID).Status != TaskOpen || m2.Task("k_old").ID != "" {
		t.Fatalf("tasks after restart: %+v %+v", m2.Task(task.ID), m2.Task("k_old"))
	}
	if _, gone := st.tasks["k_old"]; gone {
		t.Fatal("the old task is still stored")
	}
}

// TestTheHumanChoosesTheLeader: the human makes any member that isn't a
// worker lead; pinned, the choice holds against agents and silence, and
// ends only with the leader's session.
func TestTheHumanChoosesTheLeader(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "a1", "a2", "a3", "w")
	open(t, b, "bob", "b1")
	team, _ := m.Join("alice", "a2", "", "a1", false)
	m.Join("alice", "a3", team.ID, "", false)
	m.Join("alice", "w", team.ID, "", true)

	if _, err := m.SetLeader("bob", team.Name, "a2", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob chose alice's leader: %v", err)
	}
	if _, err := m.SetLeader("alice", team.Name, "w", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a worker leads: %v", err)
	}
	if _, err := m.SetLeader("alice", team.Name, "b1", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob's agent leads alice's team: %v", err)
	}
	got, err := m.SetLeader("alice", team.Name, "a2", true)
	if err != nil || got.Leader() != "a2" || got.Pinned != "a2" {
		t.Fatalf("set: %+v %v", got, err)
	}
	if msg := messages(b, "a2"); len(msg) != 1 || !strings.Contains(msg[0].Text, "The human made you the leader") {
		t.Fatalf("new leader got %+v", msg)
	}
	if msg := messages(b, "a1"); len(msg) != 1 || !strings.Contains(msg[0].Text, "you are a member now") {
		t.Fatalf("old leader got %+v", msg)
	}

	// Agents can't move a pinned lead, not even the leader itself.
	if _, err := m.Lead("alice", "a2", "a1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("the leader handed over a pinned lead: %v", err)
	}
	if _, err := m.Lead("alice", "a3", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member took a pinned lead: %v", err)
	}
	// Silence doesn't end it: only the session ending does.
	m.LeaderTTL = time.Nanosecond
	if got, _ := m.TeamOf("a1"); got.Leader() != "a2" {
		t.Fatalf("a silent pinned leader lost the lead: %+v", got)
	}
	m.LeaderTTL = time.Hour
	b.CloseSession("a2")
	got, _ = m.TeamOf("a1")
	if got.Leader() != "a1" || got.Pinned != "" {
		t.Fatalf("after the pinned leader ended: %+v", got)
	}

	// Pinning the leader there is only tells it so.
	messages(b, "a1")
	if got, _ := m.SetLeader("alice", team.ID, "a1", true); got.Pinned != "a1" {
		t.Fatalf("pin: %+v", got)
	}
	if msg := messages(b, "a1"); len(msg) != 1 || !strings.HasPrefix(msg[0].Text, "The human pinned your lead") {
		t.Fatalf("pinned leader got %+v", msg)
	}

	// Unpinned, it is an ordinary leader.
	got, _ = m.SetLeader("alice", team.ID, "a3", false)
	if got.Leader() != "a3" || got.Pinned != "" {
		t.Fatalf("unpinned: %+v", got)
	}
	if got, err := m.Lead("alice", "a3", "a1"); err != nil || got.Leader() != "a1" {
		t.Fatalf("hand-over of an unpinned lead: %+v %v", got, err)
	}
}
