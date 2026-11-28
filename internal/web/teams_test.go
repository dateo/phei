package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/teams"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// startTeams runs phei with agent teams, as `phei serve` wires them.
func startTeams(t *testing.T) *httptest.Server {
	t.Helper()
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{ID: "alice", TokenSHA256: []string{hash("tok-alice")}, Routes: []config.Route{{Driver: "inbox"}}}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := New(cfg, host, nil, log)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	_ = host.Register(context.Background(), drivers.Inbox{})
	tm, _ := teams.New(b, nil, log)
	b.OnSessionClose(tm.SessionClosed)
	ws.SetTeams(tm)
	ms := mcpserver.New(b, "test", "", nil)
	ms.SetTeams(tm)
	srv := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return ms.MCP() }))
	t.Cleanup(srv.Close)
	return srv
}

// TestTeamOverMCP: two agents form a team; the subordinate's question
// reaches the leader, who answers it; the leader hands a task to a worker
// through the API and gets its result.
func TestTeamOverMCP(t *testing.T) {
	srv := startTeams(t)
	lead, sub := connect(t, srv.URL, "tok-alice", "claude-code"), connect(t, srv.URL, "tok-alice", "codex")

	out := call(t, lead, "team_membership", map[string]any{"action": "start", "name": "shop"})
	team := out["team"].(map[string]any)
	leadID := team["members"].([]any)[0].(map[string]any)["sessionId"].(string)
	if !strings.Contains(out["note"].(string), leadID) {
		t.Fatalf("start: %v", out)
	}
	if out := call(t, sub, "team_status", nil); out["in_team"] != false || len(out["agents"].([]any)) != 1 {
		t.Fatalf("status before joining: %v", out)
	}
	call(t, sub, "team_membership", map[string]any{"action": "join", "session_id": leadID})

	asked := call(t, sub, "ask_user", map[string]any{"prompt": "Which database?", "kind": "choice", "wait_seconds": 0,
		"options": []map[string]any{{"id": "pg", "label": "Postgres"}, {"id": "my", "label": "MySQL"}}})
	if asked["status"] != "pending" || !strings.Contains(asked["note"].(string), "team leader") {
		t.Fatalf("ask: %v", asked)
	}
	got := call(t, lead, "check_messages", nil)
	msgs, _ := got["from_agents"].([]any)
	if len(msgs) != 1 || len(got["from_human"].([]any)) != 0 {
		t.Fatalf("leader got %v", got)
	}
	q := msgs[0].(map[string]any)
	if q["kind"] != "question" || q["question_id"] != asked["question_id"] || !strings.Contains(q["from"].(string), "codex") {
		t.Fatalf("question message: %v", q)
	}
	call(t, lead, "team_question", map[string]any{"action": "answer", "question_id": q["question_id"], "answer": "pg"})
	ans := call(t, sub, "await_answer", map[string]any{"question_id": asked["question_id"], "wait_seconds": 0})
	if ans["status"] != "answered" || ans["answer"] != "pg" || ans["via"] != "team" || !strings.Contains(ans["answered_by"].(string), "team leader") {
		t.Fatalf("answer: %v", ans)
	}

	// A worker joins over the API and takes the leader's task.
	code, reg := api(t, http.MethodPost, srv.URL+"/api/teams/workers", "tok-alice", map[string]any{"name": "box1", "team": "shop"})
	if code != http.StatusOK {
		t.Fatalf("register: %d %v", code, reg)
	}
	worker := reg["session_id"].(string)
	task := call(t, lead, "team_task", map[string]any{"action": "delegate", "title": "Add an index", "instructions": "users.email, branch db"})["task"].(map[string]any)
	code, next := api(t, http.MethodPost, srv.URL+"/api/teams/workers/"+worker+"/next?wait=1s", "tok-alice", map[string]any{"load1": 0.5})
	if code != http.StatusOK || next["id"] != task["id"] {
		t.Fatalf("next: %d %v", code, next)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/workers/w-bob-box1/next", "tok-alice", nil); code != http.StatusNotFound {
		t.Fatalf("someone else's worker: %d", code)
	}
	code, done := api(t, http.MethodPost, srv.URL+"/api/teams/tasks/"+task["id"].(string)+"/complete", "tok-alice",
		map[string]any{"session_id": worker, "ok": true, "result": "index added on branch db"})
	if code != http.StatusOK || done["status"] != "done" {
		t.Fatalf("complete: %d %v", code, done)
	}
	res := call(t, lead, "check_messages", nil)["from_agents"].([]any)[0].(map[string]any)
	if res["kind"] != "result" || !strings.Contains(res["text"].(string), "index added") {
		t.Fatalf("result: %v", res)
	}

	// The human sees the team.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/teams", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"name":"shop"`) || strings.Count(string(body), `"sessionId"`) < 3 {
		t.Fatalf("teams: %s", body)
	}
}

// TestUserSetsTheLeader: the human makes an agent lead over the API; the
// agents can't move a pinned lead, and the new leader is told.
func TestUserSetsTheLeader(t *testing.T) {
	srv := startTeams(t)
	first, second := connect(t, srv.URL, "tok-alice", "claude-code"), connect(t, srv.URL, "tok-alice", "codex")
	team := call(t, first, "team_membership", map[string]any{"action": "start", "name": "shop"})["team"].(map[string]any)
	firstID := team["members"].([]any)[0].(map[string]any)["sessionId"].(string)
	joined := call(t, second, "team_membership", map[string]any{"action": "join", "session_id": firstID})["team"].(map[string]any)
	secondID := joined["members"].([]any)[1].(map[string]any)["sessionId"].(string)

	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/shop/leader", "tok-alice", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("no session: %d", code)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/nope/leader", "tok-alice", map[string]any{"session_id": secondID}); code != http.StatusNotFound {
		t.Fatalf("unknown team: %d", code)
	}
	code, got := api(t, http.MethodPost, srv.URL+"/api/teams/shop/leader", "tok-alice", map[string]any{"session_id": secondID})
	if code != http.StatusOK || got["pinned"] != secondID {
		t.Fatalf("set: %d %v", code, got)
	}
	status := call(t, second, "team_status", nil)
	if status["team"].(map[string]any)["role"] != "leader" {
		t.Fatalf("second's role: %v", status)
	}
	notes, _ := status["from_agents"].([]any)
	if len(notes) != 1 || !strings.Contains(notes[0].(map[string]any)["text"].(string), "The human made you the leader") {
		t.Fatalf("second was told %v", notes)
	}
	res, err := first.CallTool(context.Background(), &mcp.CallToolParams{Name: "team_membership",
		Arguments: map[string]any{"action": "lead"}})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "only they can change that") {
		t.Fatalf("an agent took the pinned lead: %v %+v", err, res)
	}
}
