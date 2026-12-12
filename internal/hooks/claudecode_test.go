package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/drivers"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/teams"
	"github.com/dateo/phei/pkg/driver"
)

// fixture is phei with one user, alice, reached through the inbox.
type fixture struct {
	t   *testing.T
	b   *broker.Broker
	h   *ClaudeCode
	set *settings.Manager
}

func setup(t *testing.T, mode string) *fixture {
	t.Helper()
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{ID: "alice", Routes: []config.Route{{Driver: "inbox"}}}}}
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
	set, _ := settings.New(nil)
	if _, err := set.SetQuestionMode("alice", mode); err != nil {
		t.Fatal(err)
	}
	h := NewClaudeCode(b, set, log)
	h.Poll = 5 * time.Millisecond
	return &fixture{t: t, b: b, h: h, set: set}
}

// event sends a hook event of session s1 and returns the hook's output.
func (f *fixture) event(name string, fields map[string]any, wait time.Duration) map[string]any {
	f.t.Helper()
	in := map[string]any{"session_id": "s1", "hook_event_name": name, "cwd": "/home/alice/shop"}
	for k, v := range fields {
		in[k] = v
	}
	body, _ := json.Marshal(in)
	out, err := f.h.Handle(context.Background(), "alice", body, wait)
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	return out
}

func (f *fixture) run(id string) broker.RunView {
	f.t.Helper()
	_, runs := f.b.Inbox("alice")
	for _, r := range runs {
		if r.ID == id {
			return r
		}
	}
	f.t.Fatalf("no run %s", id)
	return broker.RunView{}
}

func (f *fixture) send(run, kind, text string) {
	f.t.Helper()
	if _, err := f.b.SendMessage("alice", "", run, kind, text); err != nil {
		f.t.Fatal(err)
	}
}

// startTurn submits a prompt and returns the run phei made for the turn.
func (f *fixture) startTurn(prompt string) string {
	f.t.Helper()
	ctx := hookContext(f.event("UserPromptSubmit", map[string]any{"prompt": prompt}, 0))
	_, runs := f.b.Inbox("alice")
	for _, r := range runs {
		if r.Status == broker.RunActive && strings.Contains(ctx, r.ID) {
			return r.ID
		}
	}
	f.t.Fatalf("no active run named in %q", ctx)
	return ""
}

func hookContext(out map[string]any) string {
	hso, _ := out["hookSpecificOutput"].(map[string]any)
	s, _ := hso["additionalContext"].(string)
	return s
}

func bash(cmd string) map[string]any {
	return map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": cmd}}
}

// TestTurnIsARun: a prompt starts a run named after it, and Claude learns
// the run's id; when Claude stops, the run ends with its last message.
func TestTurnIsARun(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	run := f.startTurn("<pasted_content id=\"1\">\nFix the checkout bug\nand more\n</pasted_content id=\"1\">")
	if r := f.run(run); r.Title != "shop: Fix the checkout bug" || r.Agent != "claude-code" {
		t.Fatalf("run: %+v", r)
	}
	if out := f.event("PreToolUse", bash("go test ./..."), 0); out != nil {
		t.Fatalf("a quiet tool call got %v", out)
	}
	if out := f.event("Stop", map[string]any{"last_assistant_message": "Fixed: the cart total was rounded twice."}, 0); out != nil {
		t.Fatalf("stop: %v", out)
	}
	if r := f.run(run); r.Status != broker.RunSuccess || !strings.Contains(r.Message+r.Summary, "rounded twice") {
		t.Fatalf("ended run: %+v", r)
	}

	// A turn that never reached Stop was interrupted.
	first := f.startTurn("one")
	second := f.startTurn("two")
	if f.run(first).Status != broker.RunCancelled || f.run(second).Status != broker.RunActive {
		t.Fatalf("runs: %+v %+v", f.run(first), f.run(second))
	}
	// The session ends: so does its active run.
	f.event("SessionEnd", nil, 0)
	if f.run(second).Status != broker.RunAbandoned {
		t.Fatalf("after the session: %+v", f.run(second))
	}
}

// TestMessagesReachClaude: prompts arrive as context with the next tool
// call, once; a status request is answered for Claude; a stop turns every
// further tool call away and ends the run as cancelled.
func TestMessagesReachClaude(t *testing.T) {
	f := setup(t, settings.ModeLocal)
	run := f.startTurn("Refactor the cart")

	f.send(run, broker.MsgPrompt, "also update the docs")
	got := hookContext(f.event("PreToolUse", bash("make"), 0))
	if !strings.Contains(got, "> also update the docs") || !strings.Contains(got, "through phei") {
		t.Fatalf("context: %q", got)
	}
	if out := f.event("PreToolUse", bash("make"), 0); out != nil {
		t.Fatalf("delivered twice: %v", out)
	}

	f.send(run, broker.MsgStatus, "")
	f.event("PreToolUse", map[string]any{"tool_name": "Edit", "tool_input": map[string]any{"file_path": "cart.go"}}, 0)
	if r := f.run(run); !strings.Contains(r.Message, "3 tool calls") || !strings.Contains(r.Message, "edit cart.go") {
		t.Fatalf("status: %q", r.Message)
	}

	f.send(run, broker.MsgStop, "")
	for range 2 {
		out := f.event("PreToolUse", bash("rm -rf build"), 0)
		hso, _ := out["hookSpecificOutput"].(map[string]any)
		if hso["permissionDecision"] != "deny" || !strings.Contains(hso["permissionDecisionReason"].(string), "asked you through phei to stop") {
			t.Fatalf("after a stop: %v", out)
		}
	}
	f.event("Stop", map[string]any{"last_assistant_message": "Stopped after the cart."}, 0)
	if r := f.run(run); r.Status != broker.RunCancelled {
		t.Fatalf("run: %+v", r)
	}
}

// TestPermissionWhileAway: with question mode "phei", a permission prompt
// becomes a question; the answer allows or denies, and no answer leaves it
// to the terminal. Otherwise the human only learns Claude waits.
func TestPermissionWhileAway(t *testing.T) {
	f := setup(t, settings.ModePhei)
	run := f.startTurn("Clean up")
	ask := func(answer string) map[string]any {
		done := make(chan map[string]any)
		go func() { done <- f.event("PermissionRequest", bash("rm -rf node_modules"), 5*time.Second) }()
		var q broker.QuestionView
		deadline := time.Now().Add(5 * time.Second)
		for q.ID == "" && time.Now().Before(deadline) {
			qs, _ := f.b.Inbox("alice")
			for _, x := range qs {
				if x.Status == broker.StatusPending {
					q = x
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !strings.Contains(q.Prompt, "run `rm -rf node_modules` (in shop)") || q.Kind != driver.KindConfirm || !q.Sensitive || q.Urgency != "high" {
			t.Fatalf("question: %+v", q)
		}
		if _, err := f.b.Answer(context.Background(), q.ID, "alice", "matrix", json.RawMessage(answer)); err != nil {
			t.Fatal(err)
		}
		return <-done
	}
	decision := func(out map[string]any) map[string]any {
		hso, _ := out["hookSpecificOutput"].(map[string]any)
		d, _ := hso["decision"].(map[string]any)
		return d
	}
	if d := decision(ask("true")); d["behavior"] != "allow" {
		t.Fatalf("yes: %v", d)
	}
	if d := decision(ask("false")); d["behavior"] != "deny" || !strings.Contains(d["message"].(string), "alice via matrix") {
		t.Fatalf("no: %v", d)
	}
	// Nobody answers: the terminal asks, and the question is withdrawn.
	if out := f.event("PermissionRequest", bash("ls"), 20*time.Millisecond); out != nil {
		t.Fatalf("unanswered: %v", out)
	}
	qs, _ := f.b.Inbox("alice")
	for _, q := range qs {
		if q.Status == broker.StatusPending {
			t.Fatalf("left open: %+v", q)
		}
	}
	// Plan approval keeps its own dialog in the terminal.
	if out := f.event("PermissionRequest", map[string]any{"tool_name": "ExitPlanMode"}, time.Second); out != nil {
		t.Fatalf("ExitPlanMode: %v", out)
	}

	// Asking only at the terminal (local), phei only says Claude is waiting there.
	_, _ = f.set.SetQuestionMode("alice", settings.ModeLocal)
	if out := f.event("PermissionRequest", bash("git push"), time.Second); out != nil {
		t.Fatalf("local: %v", out)
	}
	if r := f.run(run); !strings.Contains(r.Message, "Waiting for your permission at the terminal: run `git push`") {
		t.Fatalf("progress: %q", r.Message)
	}
}

// pending waits for the user's open question.
func (f *fixture) pending() broker.QuestionView {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		qs, _ := f.b.Inbox("alice")
		for _, q := range qs {
			if q.Status == broker.StatusPending {
				return q
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("no open question")
	return broker.QuestionView{}
}

// permissionAsync sends a permission prompt and returns where its output
// arrives.
func (f *fixture) permissionAsync(cmd string) <-chan map[string]any {
	done := make(chan map[string]any, 1)
	go func() { done <- f.event("PermissionRequest", bash(cmd), 5*time.Second) }()
	return done
}

// TestPermissionMirrored: at the terminal (mirror), a permission prompt is
// also a question in phei; an answer there decides it.
func TestPermissionMirrored(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	f.startTurn("Ship it")
	done := f.permissionAsync("git push")
	q := f.pending()
	// Normal urgency: the terminal asks too, so routes for high urgency stay quiet.
	if !strings.Contains(q.Prompt, "run `git push`") || q.Kind != driver.KindConfirm || !q.Sensitive || q.Urgency != "normal" {
		t.Fatalf("question: %+v", q)
	}
	if _, err := f.b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage("true")); err != nil {
		t.Fatal(err)
	}
	out := <-done
	hso, _ := out["hookSpecificOutput"].(map[string]any)
	if d, _ := hso["decision"].(map[string]any); d["behavior"] != "allow" {
		t.Fatalf("decision: %v", out)
	}
}

// TestPermissionAnsweredAtTerminal: when the session goes on (the tool ran,
// the turn stopped, a new prompt came), the terminal answered: the hook
// returns no decision at once and the question is withdrawn. In both modes
// that ask through phei.
func TestPermissionAnsweredAtTerminal(t *testing.T) {
	for _, mode := range []string{settings.ModeMirror, settings.ModePhei} {
		for _, next := range []string{"PostToolUse", "Stop", "UserPromptSubmit"} {
			f := setup(t, mode)
			f.startTurn("Ship it")
			done := f.permissionAsync("git push")
			q := f.pending()
			go f.event(next, bash("git push"), 50*time.Millisecond)
			select {
			case out := <-done:
				if out != nil {
					t.Fatalf("%s/%s: decided %v", mode, next, out)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s/%s: hook still waits", mode, next)
			}
			eventually(t, mode+"/"+next+": question withdrawn", func() bool {
				x, err := f.b.Question("alice", q.ID)
				return err == nil && x.Status == broker.StatusCancelled
			})
		}
	}
}

// TestContinueFromThePhone: while away, a finished turn waits for the
// human; their reply has Claude go on in the same run, a stop or no reply
// ends it.
func TestContinueFromThePhone(t *testing.T) {
	f := setup(t, settings.ModePhei)
	run := f.startTurn("Write the release notes")
	stop := func(wait time.Duration) chan map[string]any {
		done := make(chan map[string]any)
		go func() {
			done <- f.event("Stop", map[string]any{"last_assistant_message": "Draft is in NOTES.md."}, wait)
		}()
		eventually(t, "the waiting note", func() bool { return strings.Contains(f.run(run).Message, "waiting for you") })
		return done
	}

	done := stop(5 * time.Second)
	f.send(run, broker.MsgPrompt, "shorten it to five bullets")
	got := hookContext(<-done)
	if !strings.Contains(got, "> shorten it to five bullets") {
		t.Fatalf("context: %q", got)
	}
	if r := f.run(run); r.Status != broker.RunActive || !strings.Contains(r.Message, "Going on with: shorten") {
		t.Fatalf("run: %+v", r)
	}

	done = stop(5 * time.Second)
	f.send(run, broker.MsgStop, "")
	if out := <-done; out != nil {
		t.Fatalf("stop: %v", out)
	}
	if r := f.run(run); r.Status != broker.RunSuccess {
		t.Fatalf("after a stop: %+v", r)
	}

	// No reply in time: the turn ends as done.
	run = f.startTurn("Again")
	if out := f.event("Stop", map[string]any{"last_assistant_message": "ok"}, 30*time.Millisecond); out != nil {
		t.Fatalf("timeout: %v", out)
	}
	if r := f.run(run); r.Status != broker.RunSuccess {
		t.Fatalf("after the wait: %+v", r)
	}

	// Background work: the turn isn't over yet.
	run = f.startTurn("Watch the build")
	f.event("Stop", map[string]any{"background_tasks": []map[string]any{{"description": "go test ./..."}}}, time.Second)
	if r := f.run(run); r.Status != broker.RunActive || !strings.Contains(r.Message, "background work: go test") {
		t.Fatalf("background: %+v", r)
	}
}

func TestBadInput(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	for _, body := range []string{"nope", `{"hook_event_name":"Stop"}`} {
		if _, err := f.h.Handle(context.Background(), "alice", []byte(body), 0); !errors.Is(err, broker.ErrInvalid) {
			t.Fatalf("%s: %v", body, err)
		}
	}
	if _, err := f.h.Handle(context.Background(), "mallory", []byte(`{"session_id":"x","hook_event_name":"SessionStart"}`), 0); err == nil {
		t.Fatal("an unknown user opened a session")
	}
}

// TestAgentName: the session is named after $PHEI_AGENT as `phei hook` sends
// it, so several Claude Codes of one user can be told apart; without a name,
// or with one that isn't a plain name, it is claude-code.
func TestAgentName(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	for sid, agent := range map[string]any{"a": "claude-2", "b": nil, "c": "bad name!", "d": strings.Repeat("x", 65)} {
		l := map[string]any{}
		if agent != nil {
			l["agent"] = agent
		}
		f.event("SessionStart", map[string]any{"session_id": sid, "phei": l}, 0)
	}
	got := map[string]string{}
	for _, s := range f.b.Sessions("alice") {
		got[s.ID] = s.Agent
	}
	want := map[string]string{"cc-a": "claude-2", "cc-b": "claude-code", "cc-c": "claude-code", "cc-d": "claude-code"}
	for id, a := range want {
		if got[id] != a {
			t.Fatalf("%s: agent %q, want %q (all: %v)", id, got[id], a, got)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHooksInATeam: a session started for a team joins it; a peer's
// message reaches Claude as a peer's; the leader's stop holds; a usage
// limit hands the session's task back to the team; a worker's headless
// turn never waits for the human.
func TestHooksInATeam(t *testing.T) {
	f := setup(t, settings.ModePhei)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm, err := teams.New(f.b, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetTeams(tm)
	_, _ = f.b.OpenSession("lead", "alice", "codex")
	if _, err := tm.Create("alice", "lead", "shop"); err != nil {
		t.Fatal(err)
	}

	out := f.event("SessionStart", map[string]any{"phei": map[string]any{"team": "shop", "host": "box"}}, 0)
	if !strings.Contains(hookContext(out), "team shop") || !strings.Contains(hookContext(out), "member") {
		t.Fatalf("start: %v", out)
	}
	team, ok := tm.TeamOf("cc-s1")
	if !ok || team.Leader() != "lead" {
		t.Fatalf("team: %+v", team)
	}
	run := f.startTurn("Port the API")
	if _, err := tm.Message("lead", "cc-s1", broker.MsgNote, "the schema moved to db/"); err != nil {
		t.Fatal(err)
	}
	got := hookContext(f.event("PreToolUse", bash("ls"), 0))
	if !strings.Contains(got, "Other agents of the human") || !strings.Contains(got, "From codex lead") || !strings.Contains(got, "the schema moved") ||
		strings.Contains(got, "The human sent you") {
		t.Fatalf("context: %q", got)
	}
	if in := tm.InfoOf("cc-s1"); in.Host != "box" || in.State != teams.StateWorking || in.Activity != "run `ls`" {
		t.Fatalf("info: %+v", in)
	}

	task, _ := tm.Delegate("alice", "lead", "cc-s1", "Review", "branch db", teams.TaskOpts{})
	if _, err := tm.Take("cc-s1", task.ID); err != nil {
		t.Fatal(err)
	}
	f.event("StopFailure", map[string]any{"error": "rate_limit", "error_details": "429 Too Many Requests"}, 0)
	if v := tm.Task(task.ID); v.Status != teams.TaskOpen {
		t.Fatalf("task after the limit: %+v", v)
	}
	if r := f.run(run); r.Status != broker.RunFailure {
		t.Fatalf("run after the limit: %+v", r)
	}
	if in := tm.InfoOf("cc-s1"); in.State != teams.StateLimited || in.Activity != "" {
		t.Fatalf("info after the limit: %+v", in)
	}

	// Any other API error (the network is gone) leaves the session idle, not working.
	f.startTurn("Offline")
	f.event("StopFailure", map[string]any{"error": "unknown", "error_details": "EAI_AGAIN"}, 0)
	if in := tm.InfoOf("cc-s1"); in.State != teams.StateIdle || in.Activity != "" {
		t.Fatalf("info after an API error: %+v", in)
	}

	f.startTurn("Again")
	if _, err := tm.Message("lead", "cc-s1", broker.MsgStop, ""); err != nil {
		t.Fatal(err)
	}
	out = f.event("PreToolUse", bash("make"), 0)
	hso, _ := out["hookSpecificOutput"].(map[string]any)
	if hso["permissionDecision"] != "deny" || !strings.Contains(hso["permissionDecisionReason"].(string), "Your team leader codex lead") {
		t.Fatalf("leader's stop: %v", out)
	}
	f.event("Stop", nil, 0)

	// A worker's agent: away mode, yet its turn ends without waiting.
	in := map[string]any{"session_id": "s2", "hook_event_name": "UserPromptSubmit", "cwd": "/w", "prompt": "task", "phei": map[string]any{"task": task.ID, "worker": "lead"}}
	body, _ := json.Marshal(in)
	if _, err := f.h.Handle(context.Background(), "alice", body, 0); err != nil {
		t.Fatal(err)
	}
	in["hook_event_name"], in["last_assistant_message"] = "Stop", "done"
	body, _ = json.Marshal(in)
	start := time.Now()
	if out, err := f.h.Handle(context.Background(), "alice", body, time.Minute); err != nil || out != nil || time.Since(start) > 2*time.Second {
		t.Fatalf("worker stop: %v %v after %s", out, err, time.Since(start))
	}
	if v := tm.Task(task.ID); v.RunID == "" {
		t.Fatalf("the task's run isn't linked: %+v", v)
	}
}

// askUserQuestion is AskUserQuestion's tool input.
func askUserQuestion(questions ...map[string]any) map[string]any {
	return map[string]any{"tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": questions}}
}

func uq(question string, multi bool, labels ...string) map[string]any {
	var opts []any
	for _, l := range labels {
		opts = append(opts, map[string]any{"label": l, "description": "the " + l + " one"})
	}
	return map[string]any{"question": question, "header": "H", "multiSelect": multi, "options": opts}
}

// questionAsync sends AskUserQuestion's permission request and returns where
// its output arrives.
func (f *fixture) questionAsync(in map[string]any) <-chan map[string]any {
	done := make(chan map[string]any, 1)
	go func() { done <- f.event("PermissionRequest", in, 5*time.Second) }()
	return done
}

// updatedAnswers is the answers Claude gets in the tool's updated input.
func updatedAnswers(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	hso, _ := out["hookSpecificOutput"].(map[string]any)
	d, _ := hso["decision"].(map[string]any)
	in, _ := d["updatedInput"].(map[string]any)
	if d["behavior"] != "allow" || in["questions"] == nil {
		t.Fatalf("decision: %v", out)
	}
	a, _ := in["answers"].(map[string]any)
	return a
}

// TestAskUserQuestionChoice: Claude's own question (AskUserQuestion) is also
// asked through phei; one question with one answer is a choice, and the
// answer reaches Claude as the tool's answers. Answered at the terminal, the
// question is withdrawn.
func TestAskUserQuestionChoice(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	f.startTurn("Paint it")
	in := askUserQuestion(uq("Which color?", false, "Red", "Blue"))
	done := f.questionAsync(in)
	q := f.pending()
	if q.Kind != driver.KindChoice || q.Prompt != "Which color?" || len(q.Options) != 2 ||
		q.Options[1].ID != "Blue" || q.Options[1].Label != "Blue: the Blue one" || q.Urgency != "normal" {
		t.Fatalf("question: %+v", q)
	}
	if _, err := f.b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage(`"Blue"`)); err != nil {
		t.Fatal(err)
	}
	if a := updatedAnswers(t, <-done); a["Which color?"] != "Blue" || len(a) != 1 {
		t.Fatalf("answers: %v", a)
	}

	done = f.questionAsync(in)
	q = f.pending()
	go f.event("PostToolUse", map[string]any{"tool_name": "AskUserQuestion"}, 50*time.Millisecond)
	select {
	case out := <-done:
		if out != nil {
			t.Fatalf("answered at the terminal, yet decided: %v", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hook still waits")
	}
	eventually(t, "question withdrawn", func() bool {
		x, err := f.b.Question("alice", q.ID)
		return err == nil && x.Status == broker.StatusCancelled
	})
}

// TestAskUserQuestionForm: several questions, or one with several answers,
// are a form: a select per question, a checkbox per option of a multiple
// choice; the answers reach Claude per question, several joined with ", ".
func TestAskUserQuestionForm(t *testing.T) {
	f := setup(t, settings.ModePhei)
	f.startTurn("Plan the trip")
	done := f.questionAsync(askUserQuestion(uq("Where to?", false, "Rome", "Oslo"), uq("Who comes?", true, "Ann", "Bo", "Cy")))
	q := f.pending()
	var schema struct {
		Properties map[string]struct {
			Title string   `json:"title"`
			Type  string   `json:"type"`
			Enum  []string `json:"enum"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(q.Schema, &schema); err != nil || q.Kind != driver.KindForm || q.Urgency != "high" {
		t.Fatalf("question: %+v (%v)", q, err)
	}
	p := schema.Properties
	if p["q1"].Title != "Where to?" || strings.Join(p["q1"].Enum, ",") != "Rome,Oslo" ||
		p["q2_2"].Type != "boolean" || p["q2_2"].Title != "Who comes? Bo" || len(p) != 4 ||
		strings.Join(schema.Required, ",") != "q1" {
		t.Fatalf("schema: %s", q.Schema)
	}
	answer := `{"q1":"Oslo","q2_1":true,"q2_2":false,"q2_3":true}`
	if _, err := f.b.Answer(context.Background(), q.ID, "alice", "inbox", json.RawMessage(answer)); err != nil {
		t.Fatal(err)
	}
	if a := updatedAnswers(t, <-done); a["Where to?"] != "Oslo" || a["Who comes?"] != "Ann, Cy" || len(a) != 2 {
		t.Fatalf("answers: %v", a)
	}
}

// TestAskUserQuestionLocal: asking only at the terminal (local), phei stays
// out of Claude's questions.
func TestAskUserQuestionLocal(t *testing.T) {
	f := setup(t, settings.ModeLocal)
	f.startTurn("Paint it")
	if out := f.event("PermissionRequest", askUserQuestion(uq("Which color?", false, "Red", "Blue")), time.Second); out != nil {
		t.Fatalf("local: %v", out)
	}
	if qs, _ := f.b.Inbox("alice"); len(qs) != 0 {
		t.Fatalf("asked: %+v", qs)
	}
}

// cc sends a hook event of session sid with phei's local info.
func (f *fixture) cc(sid, event string, local map[string]any, more map[string]any) map[string]any {
	f.t.Helper()
	in := map[string]any{"session_id": sid, "phei": local, "cwd": "/home/alice/shop"}
	for k, v := range more {
		in[k] = v
	}
	return f.event(event, in, 0)
}

func standing(t *testing.T, f *fixture) (*teams.Manager, teams.Team) {
	t.Helper()
	tm, err := teams.New(f.b, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetTeams(tm)
	team, err := tm.CreateStanding("alice", "shop", []string{"claude-2"}, "")
	if err != nil {
		t.Fatal(err)
	}
	return tm, team
}

// TestEndedSessionLeavesItsTeam: a session that ends leaves its team; the
// standing team stays.
func TestEndedSessionLeavesItsTeam(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	tm, team := standing(t, f)
	local := map[string]any{"agent": "claude-2", "team": team.ID, "proc": "box:1"}
	f.cc("s1", "SessionStart", local, nil)
	if _, ok := tm.TeamOf("cc-s1"); !ok {
		t.Fatal("not in the team it was started for")
	}
	f.cc("s1", "SessionEnd", local, map[string]any{"reason": "logout"})
	if _, ok := tm.TeamOf("cc-s1"); ok {
		t.Fatal("an ended session is still in the team")
	}
	if len(tm.Teams("alice")) != 1 {
		t.Fatal("the standing team went with its session")
	}
}

// TestClearKeepsTheUsersChoice: /clear makes a new session of the same
// Claude process; the human's choice for that process holds, not $PHEI_TEAM.
func TestClearKeepsTheUsersChoice(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	tm, team := standing(t, f)
	local := map[string]any{"agent": "claude-2", "team": team.ID, "proc": "box:1"}
	f.cc("s1", "SessionStart", local, nil)
	if err := tm.RemoveSession("alice", team.ID, "cc-s1"); err != nil {
		t.Fatal(err)
	}
	f.cc("s1", "SessionEnd", local, map[string]any{"reason": "clear"})
	f.cc("s2", "SessionStart", local, map[string]any{"source": "clear"})
	if _, ok := tm.TeamOf("cc-s2"); ok {
		t.Fatal("/clear undid the human's choice")
	}
	// Moved to another team: /clear lands there.
	other, _ := tm.CreateStanding("alice", "docs", []string{"claude-2"}, "")
	if _, err := tm.AddSession("alice", other.ID, "cc-s2"); err != nil {
		t.Fatal(err)
	}
	f.cc("s2", "SessionEnd", local, map[string]any{"reason": "clear"})
	f.cc("s3", "SessionStart", local, map[string]any{"source": "clear"})
	if got, ok := tm.TeamOf("cc-s3"); !ok || got.ID != other.ID {
		t.Fatalf("after /clear: %+v %v", got, ok)
	}
}

// TestClearInAnUntouchedSessionRejoins: without a choice of the human, a
// /clear rejoins the team the process was started for.
func TestClearInAnUntouchedSessionRejoins(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	tm, team := standing(t, f)
	local := map[string]any{"agent": "claude-2", "team": team.ID, "proc": "box:1"}
	f.cc("s1", "SessionStart", local, nil)
	f.cc("s1", "SessionEnd", local, map[string]any{"reason": "clear"})
	f.cc("s2", "SessionStart", local, nil)
	if got, ok := tm.TeamOf("cc-s2"); !ok || got.ID != team.ID {
		t.Fatalf("after /clear: %+v %v", got, ok)
	}
}

// TestOverrideEndsWithTheProcess: when the Claude process ends, its
// override goes; the next process follows $PHEI_TEAM again.
func TestOverrideEndsWithTheProcess(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	tm, team := standing(t, f)
	local := map[string]any{"agent": "claude-2", "team": team.ID, "proc": "box:1"}
	f.cc("s1", "SessionStart", local, nil)
	_ = tm.RemoveSession("alice", team.ID, "cc-s1")
	f.cc("s1", "SessionEnd", local, map[string]any{"reason": "logout"})
	f.cc("s2", "SessionStart", local, nil) // a new process may reuse the pid
	if _, ok := tm.TeamOf("cc-s2"); !ok {
		t.Fatal("the ended process's override still applies")
	}
}

// I6: a choice is kept only for /clear; a new process that happens to get
// the same pid (no SessionEnd seen, e.g. a killed container) follows
// $PHEI_TEAM.
func TestChoiceOnlyForClear(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	tm, team := standing(t, f)
	local := map[string]any{"agent": "claude-2", "team": team.ID, "proc": "box:1"}
	f.cc("s1", "SessionStart", local, nil)
	_ = tm.RemoveSession("alice", team.ID, "cc-s1") // and then the process is killed: no SessionEnd
	f.cc("s2", "SessionStart", local, map[string]any{"source": "startup"})
	if _, ok := tm.TeamOf("cc-s2"); !ok {
		t.Fatal("a new process inherited an old choice through its pid")
	}
}
