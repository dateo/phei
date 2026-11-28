// Package hooks connects agents' own hook mechanisms to phei, beside MCP.
// MCP only lets an agent call phei; hooks let phei act at fixed points of
// the agent's work, whatever the model decides: report each turn as a run,
// hand the human's messages to the agent after every tool call, turn away
// tool calls once the human asked it to stop, and, while the human is away
// (question mode "phei"), answer permission prompts and continue a finished
// turn from the human's phone.
package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/settings"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// ClaudeCode handles Claude Code's hook events, posted as they come (see
// `phei hook` and the plugin in claude-plugin/).
type ClaudeCode struct {
	b        *broker.Broker
	settings *settings.Manager // nil: everyone has the default mode
	log      *slog.Logger

	// MaxWait caps how long a hook waits for the human; Poll is how often
	// it looks for their messages meanwhile.
	MaxWait time.Duration
	Poll    time.Duration

	mu       sync.Mutex
	sessions map[string]*ccSession
}

// ccSession is what phei keeps about one Claude Code session.
type ccSession struct {
	mu       sync.Mutex
	run      string // the current turn's run, "" between turns
	stop     bool   // the human asked to stop this turn
	tools    int    // tool calls this turn
	started  time.Time
	activity string // what the last tool call did
}

// NewClaudeCode returns the handler.
func NewClaudeCode(b *broker.Broker, set *settings.Manager, log *slog.Logger) *ClaudeCode {
	return &ClaudeCode{b: b, settings: set, log: log, MaxWait: time.Hour, Poll: time.Second, sessions: map[string]*ccSession{}}
}

// input is the part of a hook event phei reads.
type input struct {
	SessionID            string          `json:"session_id"`
	Event                string          `json:"hook_event_name"`
	Cwd                  string          `json:"cwd"`
	Prompt               string          `json:"prompt"`
	ToolName             string          `json:"tool_name"`
	ToolInput            json.RawMessage `json:"tool_input"`
	AgentID              string          `json:"agent_id"`
	LastAssistantMessage string          `json:"last_assistant_message"`
	BackgroundTasks      []struct {
		Description string `json:"description"`
	} `json:"background_tasks"`
}

// Handle answers one hook event of principal's Claude Code. wait is how long
// the hook may wait for the human (0: MaxWait). It returns the hook's JSON
// output, or nil for none.
func (h *ClaudeCode) Handle(ctx context.Context, principal string, body []byte, wait time.Duration) (map[string]any, error) {
	var in input
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("%w: hook input: %v", broker.ErrInvalid, err)
	}
	if in.SessionID == "" || in.Event == "" {
		return nil, fmt.Errorf("%w: hook input needs session_id and hook_event_name", broker.ErrInvalid)
	}
	if wait <= 0 || wait > h.MaxWait {
		wait = h.MaxWait
	}
	sid := "cc-" + in.SessionID
	if in.Event == "SessionEnd" {
		h.mu.Lock()
		delete(h.sessions, sid)
		h.mu.Unlock()
		h.b.CloseSession(sid)
		return nil, nil
	}
	if _, err := h.b.OpenSession(sid, principal, "claude-code"); err != nil {
		return nil, err
	}
	s := h.session(sid)
	switch in.Event {
	case "UserPromptSubmit":
		return h.promptSubmit(ctx, sid, s, in)
	case "PreToolUse":
		return h.preToolUse(ctx, sid, s, in)
	case "PermissionRequest":
		return h.permission(ctx, principal, sid, s, in, wait)
	case "Stop":
		return h.stop(ctx, principal, sid, s, in, wait)
	}
	return nil, nil // SessionStart and others: the session is open
}

func (h *ClaudeCode) session(sid string) *ccSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[sid]
	if !ok {
		s = &ccSession{}
		h.sessions[sid] = s
	}
	return s
}

func (h *ClaudeCode) mode(principal string) string {
	if h.settings == nil {
		return settings.Default().QuestionMode
	}
	return h.settings.Get(principal).QuestionMode
}

// promptSubmit starts a run for the turn, and tells Claude about it.
func (h *ClaudeCode) promptSubmit(ctx context.Context, sid string, s *ccSession, in input) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != "" {
		// No Stop hook ran for the last turn: it was interrupted.
		_, _ = h.b.EndRun(ctx, sid, s.run, broker.RunCancelled, "Interrupted at the terminal.")
	}
	project := filepath.Base(in.Cwd)
	r, err := h.b.StartRun(ctx, sid, clip(project+": "+firstLine(in.Prompt), 100), "Claude Code in "+in.Cwd, "")
	if err != nil {
		return nil, err
	}
	s.run, s.stop, s.tools, s.started, s.activity = r.ID, false, 0, time.Now(), ""
	return withContext("UserPromptSubmit", fmt.Sprintf("phei reports this turn to the human as run %s, and ends it when you stop. "+
		"For milestones, call notify_progress with run_id %s rather than notify_start or notify_end. "+
		"Messages the human sends you through phei arrive as hook context while you work.", r.ID, r.ID)), nil
}

// preToolUse hands Claude the human's messages, and turns tool calls away
// once the human asked it to stop.
func (h *ClaudeCode) preToolUse(ctx context.Context, sid string, s *ccSession, in input) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools++
	s.activity = describe(in.ToolName, in.ToolInput)
	prompts, status, stop := h.take(sid, s.run)
	if stop {
		s.stop = true
	}
	if status {
		h.reportStatus(ctx, sid, s)
	}
	if s.stop {
		reason := "The human asked you through phei to stop. Don't start anything new: end your turn now and say where you left off."
		if len(prompts) > 0 {
			reason += "\n\n" + promptText(prompts)
		}
		return map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		}}, nil
	}
	if len(prompts) > 0 {
		return withContext("PreToolUse", promptText(prompts)), nil
	}
	return nil, nil
}

// permission puts a permission prompt to the human while they are away;
// otherwise it only tells them Claude waits at the terminal.
func (h *ClaudeCode) permission(ctx context.Context, principal, sid string, s *ccSession, in input, wait time.Duration) (map[string]any, error) {
	switch in.ToolName {
	case "AskUserQuestion", "ExitPlanMode":
		return nil, nil // they need the terminal's own dialog
	}
	what := describe(in.ToolName, in.ToolInput)
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if h.mode(principal) != settings.ModePhei {
		if run != "" {
			_, _ = h.b.Progress(ctx, sid, run, "Waiting for your permission at the terminal: "+what, "", 0)
		}
		return nil, nil
	}
	q, err := h.b.Ask(ctx, sid, broker.AskRequest{
		Prompt:    fmt.Sprintf("Claude Code wants to %s (in %s). Allow it?", what, filepath.Base(in.Cwd)),
		Kind:      driver.KindConfirm,
		Timeout:   wait,
		Urgency:   "high",
		Sensitive: true, // commands and paths can hold secrets
	})
	if err != nil {
		return nil, err
	}
	got, err := h.b.Await(ctx, sid, q.ID, wait)
	if err != nil || got.Status != broker.StatusAnswered || got.Answer == nil {
		// No answer: the terminal asks, as without phei.
		_, _ = h.b.Cancel(context.WithoutCancel(ctx), sid, q.ID)
		return nil, nil
	}
	decision := map[string]any{"behavior": "allow"}
	if string(got.Answer.Value) != "true" {
		decision = map[string]any{"behavior": "deny", "message": "The human denied this through phei (" + got.Answer.By + " via " + got.Answer.Via + ")."}
	}
	return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": decision}}, nil
}

// stop ends the turn's run, or, while the human is away, waits for them to
// reply and has Claude go on with it.
func (h *ClaudeCode) stop(ctx context.Context, principal, sid string, s *ccSession, in input, wait time.Duration) (map[string]any, error) {
	s.mu.Lock()
	if s.run == "" {
		s.mu.Unlock()
		return nil, nil
	}
	last := clip(strings.TrimSpace(in.LastAssistantMessage), 1500)
	prompts, _, stop := h.take(sid, s.run)
	if stop {
		s.stop = true
	}
	switch {
	case s.stop:
		h.end(ctx, sid, s, broker.RunCancelled, "Stopped as you asked. "+last)
	case len(prompts) > 0: // sent while Claude wrote its answer
		out := h.goOn(ctx, sid, s.run, prompts)
		s.mu.Unlock()
		return out, nil
	case len(in.BackgroundTasks) > 0:
		_, _ = h.b.Progress(ctx, sid, s.run, "Waiting for background work: "+in.BackgroundTasks[0].Description, "", 0)
	case h.mode(principal) != settings.ModePhei:
		h.end(ctx, sid, s, broker.RunSuccess, last)
	default:
		run := s.run
		s.mu.Unlock()
		out, done := h.awaitReply(ctx, sid, run, last, wait)
		s.mu.Lock()
		if done && s.run == run {
			h.end(context.WithoutCancel(ctx), sid, s, broker.RunSuccess, last)
		}
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()
	return nil, nil
}

// awaitReply waits for the human to answer a finished turn: a prompt has
// Claude go on (out), anything else ends the turn (done).
func (h *ClaudeCode) awaitReply(ctx context.Context, sid, run, last string, wait time.Duration) (out map[string]any, done bool) {
	waiting := "Done, waiting for you: reply to this run to go on.\n\n" + last
	_, _ = h.b.Progress(ctx, sid, run, waiting, "", 0)
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(h.Poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, true
		case <-deadline.C:
			return nil, true
		case <-tick.C:
		}
		prompts, status, stop := h.take(sid, run)
		switch {
		case len(prompts) > 0:
			return h.goOn(ctx, sid, run, prompts), false
		case stop:
			return nil, true
		case status:
			_, _ = h.b.Progress(ctx, sid, run, waiting, "", 0)
		}
	}
}

// goOn has Claude continue the turn with the human's messages.
func (h *ClaudeCode) goOn(ctx context.Context, sid, run string, prompts []string) map[string]any {
	_, _ = h.b.Progress(ctx, sid, run, "Going on with: "+clip(prompts[len(prompts)-1], 200), "", 0)
	return withContext("Stop", promptText(prompts))
}

func (h *ClaudeCode) end(ctx context.Context, sid string, s *ccSession, status, summary string) {
	if _, err := h.b.EndRun(ctx, sid, s.run, status, summary); err != nil {
		h.log.Debug("claude code hook: end run", "run", s.run, "err", err)
	}
	s.run, s.stop = "", false
}

// take collects the human's messages for the session and its run.
func (h *ClaudeCode) take(sid, run string) (prompts []string, status, stop bool) {
	for _, m := range h.b.TakeMessages(sid, run) {
		switch m.Kind {
		case broker.MsgPrompt:
			prompts = append(prompts, m.Text)
		case broker.MsgStatus:
			status = true
		case broker.MsgStop:
			stop = true
		}
	}
	return prompts, status, stop
}

// reportStatus answers a status request on Claude's behalf.
func (h *ClaudeCode) reportStatus(ctx context.Context, sid string, s *ccSession) {
	if s.run == "" {
		return
	}
	msg := fmt.Sprintf("Working for %s, %d tool calls so far. Now: %s", time.Since(s.started).Round(time.Second), s.tools, s.activity)
	_, _ = h.b.Progress(ctx, sid, s.run, msg, "", 0)
}

func promptText(prompts []string) string {
	var b strings.Builder
	b.WriteString("The human sent you this through phei. Take it as if they had typed it to you:")
	for _, p := range prompts {
		b.WriteString("\n\n> ")
		b.WriteString(strings.ReplaceAll(strings.TrimSpace(p), "\n", "\n> "))
	}
	return b.String()
}

func withContext(event, text string) map[string]any {
	return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": event, "additionalContext": text}}
}

// describe says in a few words what a tool call does.
func describe(tool string, raw json.RawMessage) string {
	var in struct {
		Command     string `json:"command"`
		Description string `json:"description"`
		FilePath    string `json:"file_path"`
		Path        string `json:"path"`
		Pattern     string `json:"pattern"`
		URL         string `json:"url"`
	}
	_ = json.Unmarshal(raw, &in)
	switch {
	case in.Command != "":
		return "run `" + clip(firstLine(in.Command), 120) + "`"
	case in.FilePath != "":
		return strings.ToLower(tool) + " " + in.FilePath
	case in.URL != "":
		return strings.ToLower(tool) + " " + in.URL
	case in.Pattern != "":
		return strings.ToLower(tool) + " " + clip(in.Pattern, 80)
	case in.Path != "":
		return strings.ToLower(tool) + " " + in.Path
	case in.Description != "":
		return "use " + tool + ": " + clip(in.Description, 120)
	}
	return "use " + tool
}

// firstLine is the first line of a prompt that says something, skipping
// the markers around pasted text.
func firstLine(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "<pasted_content") && !strings.HasPrefix(l, "</pasted_content") {
			return l
		}
	}
	return "(empty prompt)"
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}
