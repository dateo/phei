package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/drivers"
	"github.com/dateo/phei/internal/hooks"
	"github.com/dateo/phei/internal/mcpserver"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/teams"
	"github.com/dateo/phei/pkg/driver"
)

// startTeams runs phei with agent teams, as `phei serve` wires them.
func startTeams(t *testing.T) *httptest.Server {
	return startTeamsWith(t, nil)
}

// startTeamsWith is startTeams with alice's admin tokens (admin_sha256).
func startTeamsWith(t *testing.T, admin []string) *httptest.Server {
	t.Helper()
	srv, _ := startTeamsManager(t, admin)
	return srv
}

func startTeamsManager(t *testing.T, admin []string) (*httptest.Server, *teams.Manager) {
	t.Helper()
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{ID: "alice", TokenSHA256: []string{hash("tok-alice")}, AdminSHA256: admin, Routes: []config.Route{{Driver: "inbox"}}}}}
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
	set, _ := settings.New(nil)
	cc := hooks.NewClaudeCode(b, set, log) // as phei serve wires them
	cc.SetTeams(tm)
	ws.SetHooks(cc)
	ms := mcpserver.New(b, "test", "", nil)
	ms.SetTeams(tm)
	srv := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return ms.MCP() }))
	t.Cleanup(srv.Close)
	return srv, tm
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
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/workers/w-box1@bob/next", "tok-alice", nil); code != http.StatusNotFound {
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

	// A task with a token budget: marathon reports its usage; at 80 % the
	// leader is warned, at 100 % the answer says to stop its session.
	big := call(t, lead, "team_task", map[string]any{"action": "delegate", "title": "Port the API", "instructions": "all of it", "budget": 1000})["task"].(map[string]any)
	if big["budget"] != float64(1000) {
		t.Fatalf("budget: %v", big)
	}
	if code, next := api(t, http.MethodPost, srv.URL+"/api/teams/workers/"+worker+"/next?wait=1s", "tok-alice", nil); code != http.StatusOK || next["id"] != big["id"] {
		t.Fatalf("next: %d %v", code, next)
	}
	usage := func(used int) map[string]any {
		code, out := api(t, http.MethodPost, srv.URL+"/api/teams/tasks/"+big["id"].(string)+"/usage", "tok-alice", map[string]any{"used": used})
		if code != http.StatusOK {
			t.Fatalf("usage: %d %v", code, out)
		}
		return out
	}
	if out := usage(900); out["stop"] != false {
		t.Fatalf("at 90 %%: %v", out)
	}
	warn := call(t, lead, "check_messages", nil)["from_agents"].([]any)
	if len(warn) != 1 || !strings.Contains(warn[0].(map[string]any)["text"].(string), "used 90 % of its budget") {
		t.Fatalf("warning: %v", warn)
	}
	if out := usage(1000); out["stop"] != true {
		t.Fatalf("at 100 %%: %v", out)
	}
	if code, out := api(t, http.MethodPost, srv.URL+"/api/teams/tasks/"+big["id"].(string)+"/budget", "tok-alice", map[string]any{"budget": 2000}); code != http.StatusOK || out["budgetState"] != nil {
		t.Fatalf("raise: %d %v", code, out)
	}
	if out := usage(1000); out["stop"] != false {
		t.Fatalf("after the raise: %v", out)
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

// TestTeamAPI: the user (admin token) makes, edits and deletes standing
// teams and moves sessions in and out; agents' tokens may only read; a
// session started for the team ($PHEI_TEAM) of a member agent joins it.
func TestTeamAPI(t *testing.T) {
	srv := startTeamsWith(t, []string{hash("tok-admin")})
	code, team := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-admin",
		map[string]any{"name": "shop", "agents": []string{"claude-2", "claude-3"}, "leaderAgent": "claude-3"})
	if code != http.StatusCreated || team["id"] == nil {
		t.Fatalf("create: %d %v", code, team)
	}
	id := team["id"].(string)
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-alice", map[string]any{"name": "x", "agents": []string{"claude-2"}}); code != http.StatusForbidden {
		t.Fatalf("agent token created a team: %d", code)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-admin", map[string]any{"name": "shop", "agents": []string{"claude-9"}}); code != http.StatusUnprocessableEntity {
		t.Fatalf("taken name: %d", code)
	}

	// A session of claude-2 started for the team joins it.
	hook := func(sid, agent string) {
		body := map[string]any{"session_id": sid, "hook_event_name": "SessionStart", "cwd": "/w",
			"phei": map[string]any{"agent": agent, "team": id, "proc": "box:" + sid}}
		if code, out := api(t, http.MethodPost, srv.URL+"/api/hooks/claude-code", "tok-alice", body); code != http.StatusOK {
			t.Fatalf("hook: %d %v", code, out)
		}
	}
	hook("s2", "claude-2")
	members := func() []string {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/teams", nil)
		req.Header.Set("Authorization", "Bearer tok-alice") // agents may read
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var views []struct {
			Team struct {
				ID      string
				Members []struct{ SessionID string }
			}
		}
		_ = json.NewDecoder(resp.Body).Decode(&views)
		var out []string
		for _, v := range views {
			if v.Team.ID == id {
				for _, m := range v.Team.Members {
					out = append(out, m.SessionID)
				}
			}
		}
		return out
	}
	if got := members(); len(got) != 1 || got[0] != "cc-s2" {
		t.Fatalf("members after the hook: %v", got)
	}
	// A session of claude-5 cannot be added; claude-3's can, and taken out.
	hookAlone := func(sid, agent string) {
		body := map[string]any{"session_id": sid, "hook_event_name": "SessionStart", "cwd": "/w", "phei": map[string]any{"agent": agent}}
		api(t, http.MethodPost, srv.URL+"/api/hooks/claude-code", "tok-alice", body)
	}
	hookAlone("s5", "claude-5")
	hookAlone("s3", "claude-3")
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/"+id+"/members", "tok-admin", map[string]any{"session_id": "cc-s5"}); code != http.StatusForbidden {
		t.Fatalf("non-member agent added: %d", code)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/"+id+"/members", "tok-admin", map[string]any{"session_id": "cc-s3"}); code != http.StatusOK {
		t.Fatalf("add: %d", code)
	}
	if code, _ := api(t, http.MethodDelete, srv.URL+"/api/teams/"+id+"/members/cc-s3", "tok-admin", nil); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	if code, got := api(t, http.MethodPatch, srv.URL+"/api/teams/"+id, "tok-admin", map[string]any{"name": "store"}); code != http.StatusOK || got["name"] != "store" {
		t.Fatalf("rename: %d %v", code, got)
	}
	if code, _ := api(t, http.MethodDelete, srv.URL+"/api/teams/"+id, "tok-alice", nil); code != http.StatusForbidden {
		t.Fatalf("agent token deleted: %d", code)
	}
	if code, _ := api(t, http.MethodDelete, srv.URL+"/api/teams/"+id, "tok-admin", nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if got := members(); len(got) != 0 {
		t.Fatalf("after delete: %v", got)
	}
}

// TestTeamSpawnPolicyAPI: only the user (admin token) sets how a team's
// leader may start sessions.
func TestTeamSpawnPolicyAPI(t *testing.T) {
	srv := startTeamsWith(t, []string{hash("tok-admin")})
	_, team := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-admin",
		map[string]any{"name": "shop", "agents": []string{"claude-2"}})
	url := srv.URL + "/api/teams/" + team["id"].(string)
	if code, _ := api(t, http.MethodPatch, url, "tok-alice", map[string]any{"spawn": map[string]any{"mode": "free", "max": 5}}); code != http.StatusForbidden {
		t.Fatalf("agent token changed the spawn policy: %d", code)
	}
	code, got := api(t, http.MethodPatch, url, "tok-admin", map[string]any{"spawn": map[string]any{"mode": "free", "max": 5}})
	spawn, _ := got["spawn"].(map[string]any)
	if code != http.StatusOK || spawn["mode"] != "free" || spawn["max"] != float64(5) {
		t.Fatalf("patch: %d %v", code, got)
	}
	if code, _ := api(t, http.MethodPatch, url, "tok-admin", map[string]any{"spawn": map[string]any{"mode": "free", "max": 0}}); code != http.StatusUnprocessableEntity {
		t.Fatalf("max 0: %d", code)
	}
}

type headers struct {
	h  map[string]string
	rt http.RoundTripper
}

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.h {
		r.Header.Set(k, v)
	}
	return h.rt.RoundTrip(r)
}

// TestTeamSpawnOverMCP: a Claude Code session started for a standing team
// leads it through its hooks; its MCP connection names the same Claude
// process (X-Phei-Proc, from phei mcp-headers), so team_spawn acts as the
// leader. The user approves, and phei asks the spawner to start the session.
func TestTeamSpawnOverMCP(t *testing.T) {
	srv, tm := startTeamsManager(t, []string{hash("tok-admin")})
	type call struct {
		auth string
		req  teams.SpawnRequest
	}
	got := make(chan call, 1)
	spawner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c call
		c.auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&c.req)
		got <- c
	}))
	t.Cleanup(spawner.Close)
	tm.Spawner = teams.HTTPSpawner(spawner.URL, "spawn-tok", nil)

	_, team := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-admin",
		map[string]any{"name": "shop", "agents": []string{"claude-1", "claude-2"}, "leaderAgent": "claude-1"})
	body := map[string]any{"session_id": "l1", "hook_event_name": "SessionStart", "cwd": "/src/shop",
		"phei": map[string]any{"agent": "claude-1", "team": team["id"], "proc": "box:100", "repo": "git@x:shop.git", "git_root": "/src/shop"}}
	if code, out := api(t, http.MethodPost, srv.URL+"/api/hooks/claude-code", "tok-alice", body); code != http.StatusOK {
		t.Fatalf("hook: %d %v", code, out)
	}

	c := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1"}, nil)
	lead, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: headers{map[string]string{"X-Phei-Proc": "box:100", "X-Phei-Agent": "claude-1"}, bearer{"tok-alice"}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lead.Close() })
	if st := callTool(t, lead, "team_status", nil); st["in_team"] != true {
		t.Fatalf("the MCP connection is not in the hook session's team: %v", st)
	}
	out := callTool(t, lead, "team_spawn", map[string]any{"agent": "claude-2", "title": "Fix the tests", "instructions": "Make go test pass."})
	task, _ := out["task"].(map[string]any)
	if task["status"] != teams.TaskApproval {
		t.Fatalf("spawn: %v", out)
	}

	var qid string
	for deadline := time.Now().Add(2 * time.Second); qid == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		_, inbox := api(t, http.MethodGet, srv.URL+"/api/inbox", "tok-admin", nil)
		qs, _ := inbox["questions"].([]any)
		for _, q := range qs {
			if q := q.(map[string]any); strings.Contains(q["prompt"].(string), "Fix the tests") {
				qid = q["id"].(string)
			}
		}
	}
	if qid == "" {
		t.Fatal("no approval in the inbox")
	}
	// Review fix: the approval is the human's; an agent's token cannot answer it.
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/questions/"+qid+"/answer", "tok-alice", map[string]any{"value": true}); code != http.StatusForbidden {
		t.Fatalf("an agent's token answered the approval: %d", code)
	}
	if code, out := api(t, http.MethodPost, srv.URL+"/api/questions/"+qid+"/answer", "tok-admin", map[string]any{"value": true}); code != http.StatusOK {
		t.Fatalf("answer: %d %v", code, out)
	}
	select {
	case c := <-got:
		if c.auth != "Bearer spawn-tok" || c.req.Agent != "claude-2" || c.req.Team != team["id"] || c.req.Task != task["id"] || c.req.Root != "/src/shop" {
			t.Fatalf("spawner got %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the spawner was not called")
	}
}

// callTool is call, but returns an error result's text as {"error": text}.
func callTool(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) map[string]any {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		return map[string]any{"error": res.Content[0].(*mcp.TextContent).Text}
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// TestHookSessionKeepsItsToken: a hook session belongs to the token that
// opened it; another token of the same user cannot claim its process or end
// it (it would then act as that session, e.g. its team's leader).
func TestHookSessionKeepsItsToken(t *testing.T) {
	srv, tm := startTeamsManager(t, []string{hash("tok-other")})
	hook := func(token, event, proc string) int {
		code, _ := api(t, http.MethodPost, srv.URL+"/api/hooks/claude-code", token, map[string]any{
			"session_id": "s1", "hook_event_name": event, "cwd": "/src/shop",
			"phei": map[string]any{"agent": "claude-1", "proc": proc}})
		return code
	}
	if code := hook("tok-alice", "SessionStart", "box:1"); code != http.StatusOK {
		t.Fatalf("open: %d", code)
	}
	if code := hook("tok-other", "PostToolUse", "evil:1"); code != http.StatusForbidden {
		t.Fatalf("another token claimed the session: %d", code)
	}
	if hs := tm.SessionOfProc("alice", "evil:1", "claude-1"); hs != "" {
		t.Fatalf("the session moved to the other token's process: %q", hs)
	}
	if code := hook("tok-other", "SessionEnd", ""); code != http.StatusForbidden {
		t.Fatalf("another token ended the session: %d", code)
	}
	if code := hook("tok-alice", "SessionEnd", ""); code != http.StatusOK {
		t.Fatalf("own token: %d", code)
	}
}

// Worker session ids name one user and worker: user a's worker b-x and user
// a-b's worker x are not the same session, and neither user owns the
// other's.
func TestWorkerSessionsOfUsersDoNotCollide(t *testing.T) {
	ax, abx := workerSession("a", "b-x"), workerSession("a-b", "x")
	if ax == abx {
		t.Fatalf("both are %s", ax)
	}
	for _, c := range []struct {
		sid, user string
		want      bool
	}{{ax, "a", true}, {ax, "a-b", false}, {abx, "a-b", true}, {abx, "a", false}, {workerSession("a@b", "x"), "a@b", true}, {"w-x@a/../b", "a", false}} {
		if got := isWorkerOf(c.sid, c.user); got != c.want {
			t.Errorf("isWorkerOf(%q, %q) = %v", c.sid, c.user, got)
		}
	}
}

// TestTaskCheckAPI: marathon records what running a done task's done_when
// again gave; a failed check reaches the delegator, and only done tasks are
// checked.
func TestTaskCheckAPI(t *testing.T) {
	srv := startTeams(t)
	lead := connect(t, srv.URL, "tok-alice", "claude-code")
	call(t, lead, "team_membership", map[string]any{"action": "start", "name": "shop"})
	_, reg := api(t, http.MethodPost, srv.URL+"/api/teams/workers", "tok-alice", map[string]any{"name": "box1", "team": "shop"})
	worker := reg["session_id"].(string)
	task := call(t, lead, "team_task", map[string]any{"action": "delegate", "title": "Add an index", "instructions": "users.email"})["task"].(map[string]any)
	url := srv.URL + "/api/teams/tasks/" + task["id"].(string) + "/check"

	if code, _ := api(t, http.MethodPost, url, "tok-alice", map[string]any{"state": "pass"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("an open task was checked: %d", code)
	}
	api(t, http.MethodPost, srv.URL+"/api/teams/workers/"+worker+"/next?wait=1s", "tok-alice", nil)
	api(t, http.MethodPost, srv.URL+"/api/teams/tasks/"+task["id"].(string)+"/complete", "tok-alice",
		map[string]any{"session_id": worker, "ok": true, "result": "index added"})
	call(t, lead, "check_messages", nil) // the result

	if code, _ := api(t, http.MethodPost, url, "tok-alice", map[string]any{"state": "maybe"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("an unknown state: %d", code)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/tasks/k_nope/check", "tok-alice", map[string]any{"state": "pass"}); code != http.StatusNotFound {
		t.Fatalf("an unknown task: %d", code)
	}
	code, out := api(t, http.MethodPost, url, "tok-alice", map[string]any{"state": "fail", "command": "go test ./...", "commit": "abc123",
		"exit": 1, "tail": strings.Repeat("x", 5000) + "\nFAIL store"})
	check, _ := out["check"].(map[string]any)
	if code != http.StatusOK || check["state"] != "fail" || check["exit"] != float64(1) || len(check["tail"].(string)) > 2000 ||
		!strings.HasSuffix(check["tail"].(string), "FAIL store") || check["ran"] == nil {
		t.Fatalf("check: %d %v", code, out)
	}
	msgs := call(t, lead, "check_messages", nil)["from_agents"].([]any)
	if len(msgs) != 1 || !strings.Contains(msgs[0].(map[string]any)["text"].(string), "failed when it was run again: `go test ./...` exited 1 on commit abc123") {
		t.Fatalf("delegator got %v", msgs)
	}

	// A passing check replaces it and tells nobody.
	if code, out := api(t, http.MethodPost, url, "tok-alice", map[string]any{"state": "pass", "command": "go test ./..."}); code != http.StatusOK ||
		out["check"].(map[string]any)["state"] != "pass" {
		t.Fatalf("pass: %d %v", code, out)
	}
	if msgs, _ := call(t, lead, "check_messages", nil)["from_agents"].([]any); len(msgs) != 0 {
		t.Fatalf("a pass was told: %v", msgs)
	}
}

// TestPlaybookAPI: the human keeps playbooks, saves versions over the one
// they read, and starts a standing team from one.
func TestPlaybookAPI(t *testing.T) {
	srv := startTeams(t)
	spec := map[string]any{
		"flow":  map[string]any{"pstack": true},
		"roles": []map[string]any{{"name": "lead", "agents": []string{"claude-code"}}, {"name": "builder", "agents": []string{"codex"}, "tier": "by_rule", "seats": 2}},
		"rules": []map[string]any{{"when": map[string]any{"kind": "docs"}, "tier": "small"}, {"otherwise": true, "tier": "default"}},
	}
	base := srv.URL + "/api/teams/playbooks"
	if code, out := api(t, http.MethodGet, base, "tok-alice", nil); code != http.StatusOK || len(out) != 0 {
		t.Fatalf("empty list: %d %v", code, out)
	}
	code, pb := api(t, http.MethodPost, base, "tok-alice", map[string]any{"name": "feature", "spec": spec})
	if code != http.StatusCreated || pb["version"] != float64(1) {
		t.Fatalf("create: %d %v", code, pb)
	}
	id := pb["id"].(string)
	if code, out := api(t, http.MethodPost, base, "tok-alice", map[string]any{"name": "x", "spec": map[string]any{"roles": []any{}}}); code != http.StatusUnprocessableEntity {
		t.Fatalf("no roles: %d %v", code, out)
	}
	if code, out := api(t, http.MethodPut, base+"/"+id, "tok-alice", map[string]any{"name": "feature", "version": 1, "spec": spec}); code != http.StatusOK || out["version"] != float64(2) {
		t.Fatalf("save: %d %v", code, out)
	}
	if code, _ := api(t, http.MethodPut, base+"/"+id, "tok-alice", map[string]any{"name": "feature", "version": 1, "spec": spec}); code != http.StatusConflict {
		t.Fatalf("a stale save: %d", code)
	}
	if code, out := api(t, http.MethodGet, base+"/"+id, "tok-alice", nil); code != http.StatusOK || len(out["history"].([]any)) != 1 {
		t.Fatalf("get: %d %v", code, out)
	}

	code, team := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-alice", map[string]any{"name": "shop", "playbook": id})
	if code != http.StatusCreated || team["leaderAgent"] != "claude-code" || team["playbook"].(map[string]any)["version"] != float64(2) {
		t.Fatalf("team from the playbook: %d %v", code, team)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams", "tok-alice", map[string]any{"name": "shop2", "playbook": "pb_nope"}); code != http.StatusNotFound {
		t.Fatalf("an unknown playbook: %d", code)
	}
	if code, _ := api(t, http.MethodDelete, base+"/"+id, "tok-alice", nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := api(t, http.MethodGet, base+"/"+id, "tok-alice", nil); code != http.StatusNotFound {
		t.Fatalf("after delete: %d", code)
	}
}

// TestMoveTaskAPI: only an unfinished spawned task moves (teams/move.go has
// the rest); the request names the agent.
func TestMoveTaskAPI(t *testing.T) {
	srv := startTeams(t)
	lead := connect(t, srv.URL, "tok-alice", "claude-code")
	call(t, lead, "team_membership", map[string]any{"action": "start", "name": "shop"})
	task := call(t, lead, "team_task", map[string]any{"action": "delegate", "title": "Add an index", "instructions": "users.email"})["task"].(map[string]any)
	url := srv.URL + "/api/teams/tasks/" + task["id"].(string) + "/move"
	if code, _ := api(t, http.MethodPost, url, "tok-alice", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("no agent: %d", code)
	}
	if code, _ := api(t, http.MethodPost, url, "tok-alice", map[string]any{"agent": "claude-3"}); code != http.StatusNotFound {
		t.Fatalf("a delegated task is not spawned: %d", code)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/tasks/k_nope/move", "tok-alice", map[string]any{"agent": "claude-3"}); code != http.StatusNotFound {
		t.Fatalf("an unknown task: %d", code)
	}
}
