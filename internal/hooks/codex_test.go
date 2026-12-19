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

// setupCodex is setup with the Codex dialect's handler.
func setupCodex(t *testing.T, mode string) *fixture {
	t.Helper()
	f := setup(t, mode)
	f.h = NewCodex(f.b, f.set, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.h.Poll = 5 * time.Millisecond
	return f
}

// TestCodexTurnIsARun: a Codex turn is a run described as Codex's, and the
// Stop hook ends it.
func TestCodexTurnIsARun(t *testing.T) {
	f := setupCodex(t, settings.ModeMirror)
	run := f.startTurn("Fix the checkout bug")
	r := f.run(run)
	if r.Title != "shop: Fix the checkout bug" || !strings.HasPrefix(r.Summary, "Codex in ") {
		t.Fatalf("run: %+v", r)
	}
	if out := f.event("Stop", map[string]any{"last_assistant_message": "Fixed."}, 0); out != nil {
		t.Fatalf("stop: %v", out)
	}
	if r := f.run(run); r.Status != broker.RunSuccess {
		t.Fatalf("ended run: %+v", r)
	}
}

// TestCodexMessagesArriveAsContext: a human message comes back with the next
// tool call as additional context.
func TestCodexMessagesArriveAsContext(t *testing.T) {
	f := setupCodex(t, settings.ModeLocal)
	run := f.startTurn("Refactor the cart")
	f.send(run, broker.MsgPrompt, "also update the docs")
	out := f.event("PreToolUse", bash("make"), 0)
	if got := hookContext(out); !strings.Contains(got, "also update the docs") {
		t.Fatalf("context: %q", got)
	}
	if hso, _ := out["hookSpecificOutput"].(map[string]any); hso["hookEventName"] != "PreToolUse" {
		t.Fatalf("event name: %v", out)
	}
}

// TestCodexPermissionShapes: Codex takes only allow or deny with a message
// from a permission hook.
func TestCodexPermissionShapes(t *testing.T) {
	f := setupCodex(t, settings.ModePhei)
	f.startTurn("Clean up")
	for _, answer := range []string{"true", "false"} {
		done := f.permissionAsync("rm -rf node_modules")
		q := f.pending()
		if !strings.HasPrefix(q.Prompt, "Codex wants to ") {
			t.Fatalf("prompt: %q", q.Prompt)
		}
		if _, err := f.b.Answer(context.Background(), q.ID, "alice", "matrix", json.RawMessage(answer)); err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(<-done)
		want := `{"hookSpecificOutput":{"decision":{"behavior":"allow"},"hookEventName":"PermissionRequest"}}`
		if answer == "false" {
			want = `{"hookSpecificOutput":{"decision":{"behavior":"deny","message":"The human denied this through phei (alice via matrix)."},"hookEventName":"PermissionRequest"}}`
		}
		if string(got) != want {
			t.Fatalf("%s: got %s", answer, got)
		}
	}
}

// TestCodexStopContinuesWithBlock: a reply while Stop waits continues the
// turn the way Codex reads it, as a block with a reason.
func TestCodexStopContinuesWithBlock(t *testing.T) {
	f := setupCodex(t, settings.ModePhei)
	run := f.startTurn("Write the release notes")
	done := make(chan map[string]any)
	go func() {
		done <- f.event("Stop", map[string]any{"last_assistant_message": "Draft is in NOTES.md."}, 5*time.Second)
	}()
	eventually(t, "the waiting note", func() bool { return strings.Contains(f.run(run).Message, "waiting for you") })
	f.send(run, broker.MsgPrompt, "add a section on upgrades")
	out := <-done
	reason, _ := out["reason"].(string)
	if out["decision"] != "block" || !strings.Contains(reason, "add a section on upgrades") {
		t.Fatalf("stop: %v", out)
	}
	if _, ok := out["hookSpecificOutput"]; ok {
		t.Fatalf("stop has hookSpecificOutput: %v", out)
	}
}

// TestCodexAndClaudeSessionsApart: one session id from both agents is two
// sessions.
func TestCodexAndClaudeSessionsApart(t *testing.T) {
	f := setup(t, settings.ModeMirror)
	cx := NewCodex(f.b, f.set, slog.New(slog.NewTextHandler(io.Discard, nil)))
	body, _ := json.Marshal(map[string]any{"session_id": "same", "hook_event_name": "UserPromptSubmit", "cwd": "/w/shop", "prompt": "hi"})
	for _, h := range []*ClaudeCode{f.h, cx} {
		if _, err := h.Handle(context.Background(), "alice", body, 0); err != nil {
			t.Fatal(err)
		}
	}
	_, runs := f.b.Inbox("alice")
	got := map[string]bool{}
	for _, r := range runs {
		got[r.SessionID] = true
	}
	if len(got) != 2 || !got["cc-same"] || !got["cx-same"] {
		t.Fatalf("sessions: %v", got)
	}
}

// TestCodexDefaultAgentName: without $PHEI_AGENT the agent is "codex".
func TestCodexDefaultAgentName(t *testing.T) {
	f := setupCodex(t, settings.ModeMirror)
	if r := f.run(f.startTurn("hi")); r.Agent != "codex" {
		t.Fatalf("agent: %q", r.Agent)
	}
}

// TestCodexJoinsTeamFromEnv: a Codex session started for a team joins it.
func TestCodexJoinsTeamFromEnv(t *testing.T) {
	f := setupCodex(t, settings.ModePhei)
	tm, err := teams.New(f.b, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetTeams(tm)
	_, _ = f.b.OpenSession("lead", "alice", "claude-code")
	if _, err := tm.Create("alice", "lead", "shop"); err != nil {
		t.Fatal(err)
	}
	out := f.event("SessionStart", map[string]any{"phei": map[string]any{"team": "shop"}}, 0)
	if !strings.Contains(hookContext(out), "team shop") {
		t.Fatalf("start: %v", out)
	}
	if team, ok := tm.TeamOf("cx-s1"); !ok || team.Leader() != "lead" {
		t.Fatalf("team: %+v", team)
	}
}

// stopWithNews sends the run a prompt and stops the turn, so Stop has news to
// continue with.
func stopWithNews(f *fixture, run string) map[string]any {
	f.t.Helper()
	f.send(run, broker.MsgPrompt, "one more thing")
	return f.event("Stop", map[string]any{"last_assistant_message": "Done."}, 0)
}

// TestCodexStopContinuationsCapped: Codex has no cap of its own, so phei ends
// the turn after eight continuations in a row, as Claude Code does itself.
func TestCodexStopContinuationsCapped(t *testing.T) {
	f := setupCodex(t, settings.ModeLocal)
	run := f.startTurn("Answer the team")
	for i := 1; i <= 8; i++ {
		if out := stopWithNews(f, run); out["decision"] != "block" {
			t.Fatalf("stop %d: %v", i, out)
		}
	}
	if out := stopWithNews(f, run); out != nil {
		t.Fatalf("stop 9: %v", out)
	}
}

// TestCodexStopCapResetsOnPrompt: a new prompt starts the count again.
func TestCodexStopCapResetsOnPrompt(t *testing.T) {
	f := setupCodex(t, settings.ModeLocal)
	run := f.startTurn("Answer the team")
	for i := 0; i < 8; i++ {
		stopWithNews(f, run)
	}
	if out := stopWithNews(f, run); out != nil {
		t.Fatalf("capped stop: %v", out)
	}
	run = f.startTurn("and again")
	if out := stopWithNews(f, run); out["decision"] != "block" {
		t.Fatalf("stop after the prompt: %v", out)
	}
}

// TestClaudeStopNotCappedByPhei: Claude Code stops itself after eight, so phei
// keeps its hands off.
func TestClaudeStopNotCappedByPhei(t *testing.T) {
	f := setup(t, settings.ModeLocal)
	run := f.startTurn("Answer the team")
	for i := 1; i <= 9; i++ {
		if out := stopWithNews(f, run); hookContext(out) == "" {
			t.Fatalf("stop %d: %v", i, out)
		}
	}
}
