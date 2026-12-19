// Package hooks connects agents' own hook mechanisms to phei, beside MCP.
// MCP only lets an agent call phei; hooks let phei act at fixed points of
// the agent's work, whatever the model decides: report each turn as a run,
// hand the human's messages to the agent after every tool call, turn away
// tool calls once the human asked it to stop, and, while the human is away
// (question mode "phei"), answer permission prompts and continue a finished
// turn from the human's phone.
package hooks

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/teams"
	"github.com/dateo/phei/pkg/driver"
)

// ClaudeCode handles Claude Code's hook events, posted as they come (see
// `phei hook` and the plugin in claude-plugin/).
type ClaudeCode struct {
	b        *broker.Broker
	settings *settings.Manager // nil: everyone has the default mode
	teams    *teams.Manager    // nil: no teams
	log      *slog.Logger
	d        dialect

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
	stop     bool   // the human (or the team leader) asked to stop this turn
	stopBy   string // who asked
	tools    int    // tool calls this turn
	goneOn   int    // Stop hooks in a row that continued the turn, until the next prompt
	started  time.Time
	activity string // what the last tool call did
	// release ends the wait of a permission prompt asked through phei, once
	// the session shows the terminal answered it.
	release context.CancelFunc
}

// answeredElsewhere releases a permission prompt the session waits on: an
// event that can only come after it (the tool ran, the turn stopped, a new
// prompt) means the terminal answered.
func (s *ccSession) answeredElsewhere() {
	s.mu.Lock()
	release := s.release
	s.release = nil
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// NewClaudeCode returns the handler.
func NewClaudeCode(b *broker.Broker, set *settings.Manager, log *slog.Logger) *ClaudeCode {
	return newHandler(b, set, log, claudeDialect)
}

// NewCodex returns the handler for Codex's hook events, which have Claude
// Code's shape.
func NewCodex(b *broker.Broker, set *settings.Manager, log *slog.Logger) *ClaudeCode {
	return newHandler(b, set, log, codexDialect)
}

func newHandler(b *broker.Broker, set *settings.Manager, log *slog.Logger, d dialect) *ClaudeCode {
	return &ClaudeCode{b: b, settings: set, log: log, d: d, MaxWait: time.Hour, Poll: time.Second, sessions: map[string]*ccSession{}}
}

// SetTeams wires agent teams.
func (h *ClaudeCode) SetTeams(m *teams.Manager) { h.teams = m }

// local is what `phei hook` adds about the machine it runs on.
type local struct {
	Agent     string  `json:"agent"` // $PHEI_AGENT: the agent's name, e.g. claude-2
	Proc      string  `json:"proc"`  // host:pid of the Claude process (kept across /clear)
	Host      string  `json:"host"`
	GitRoot   string  `json:"git_root"`
	Repo      string  `json:"repo"`
	Worktree  bool    `json:"worktree"`
	Load1     float64 `json:"load1"`
	MemFreeMB int64   `json:"mem_free_mb"`
	Team      string  `json:"team"`   // $PHEI_TEAM: join this team
	Task      string  `json:"task"`   // $PHEI_TASK: this session works on a task
	Worker    string  `json:"worker"` // $PHEI_WORKER: the worker session that started it
}

// input is the part of a hook event phei reads.
type input struct {
	SessionID            string          `json:"session_id"`
	Event                string          `json:"hook_event_name"`
	Reason               string          `json:"reason"` // SessionEnd: clear, logout, prompt_input_exit, other
	Source               string          `json:"source"` // SessionStart: startup, resume, clear, compact
	Cwd                  string          `json:"cwd"`
	Prompt               string          `json:"prompt"`
	ToolName             string          `json:"tool_name"`
	ToolInput            json.RawMessage `json:"tool_input"`
	AgentID              string          `json:"agent_id"`
	LastAssistantMessage string          `json:"last_assistant_message"`
	BackgroundTasks      []struct {
		Description string `json:"description"`
	} `json:"background_tasks"`
	Error        string `json:"error"`         // StopFailure
	ErrorDetails string `json:"error_details"` // StopFailure
	Trigger      string `json:"trigger"`       // PreCompact
	Phei         local  `json:"phei"`
}

// agent is the session's agent name: $PHEI_AGENT as `phei hook` sends it,
// so one user's agents can be told apart, else the dialect's default.
func (in input) agent(def string) string {
	if broker.AgentName.MatchString(in.Phei.Agent) {
		return in.Phei.Agent
	}
	return def
}

// headless is a session nobody watches: a worker's. A session the team
// leader spawned ($PHEI_TASK alone) is an ordinary interactive one.
func (in input) headless() bool { return in.Phei.Worker != "" }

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
	sid := h.d.sidPrefix + in.SessionID
	// The token that opened the session keeps it: another agent's token
	// cannot end it, or tie it to its own Claude process to act as it.
	if err := h.b.BindCredential(sid, principal, broker.CredentialFrom(ctx)); err != nil {
		return nil, err
	}
	if in.Event == "SessionEnd" {
		h.mu.Lock()
		if s := h.sessions[sid]; s != nil {
			s.answeredElsewhere()
		}
		delete(h.sessions, sid)
		h.mu.Unlock()
		if h.teams != nil {
			h.teams.SessionEnded(sid, in.Reason) // leaves its team; /clear keeps the process's choices
		}
		h.b.CloseSession(sid)
		return nil, nil
	}
	if _, err := h.b.OpenSession(sid, principal, in.agent(h.d.agent)); err != nil {
		return nil, err
	}
	s := h.session(sid)
	h.observe(in, sid)
	switch in.Event {
	case "PostToolUse", "Stop", "UserPromptSubmit":
		s.answeredElsewhere()
	}
	if in.Event == "UserPromptSubmit" {
		s.mu.Lock()
		s.goneOn = 0
		s.mu.Unlock()
	}
	switch in.Event {
	case "SessionStart":
		return h.sessionStart(ctx, principal, sid, in), nil
	case "UserPromptSubmit":
		return h.promptSubmit(ctx, sid, s, in)
	case "PreToolUse":
		return h.preToolUse(ctx, sid, s, in)
	case "PermissionRequest":
		return h.permission(ctx, principal, sid, s, in, wait)
	case "Stop":
		return h.stop(ctx, principal, sid, s, in, wait)
	case "StopFailure":
		h.stopFailure(ctx, sid, s, in)
	case "PreCompact":
		if h.teams != nil && in.Trigger == "auto" {
			h.teams.Report(sid, func(i *teams.Info) { i.Compactions++ })
		}
	}
	return nil, nil
}

// observe records where the session works, and what it does, for its team.
func (h *ClaudeCode) observe(in input, sid string) {
	if h.teams == nil {
		return
	}
	h.teams.SetProc(sid, in.Phei.Proc)
	report := func(i *teams.Info) {
		l := in.Phei
		if l.Host != "" {
			i.Host, i.Load1, i.MemFreeMB = l.Host, l.Load1, l.MemFreeMB
		}
		if in.Cwd != "" {
			i.Cwd = in.Cwd
		}
		if l.Repo != "" {
			i.GitRoot, i.Repo, i.Worktree = l.GitRoot, l.Repo, l.Worktree
		}
		switch in.Event {
		case "UserPromptSubmit":
			i.State, i.Activity = teams.StateWorking, "thinking about: "+clip(firstLine(in.Prompt), 80)
		case "PreToolUse":
			i.State, i.Activity = teams.StateWorking, describe(in.ToolName, in.ToolInput)
		case "Stop", "StopFailure": // StopFailure: the turn ended in an API error; a usage limit then marks it limited
			i.State, i.Activity = teams.StateIdle, ""
		}
	}
	h.teams.Report(sid, report)
	if in.Phei.Worker != "" { // what a worker's agent does is what the worker does
		h.teams.Report(in.Phei.Worker, report)
	}
}

// sessionStart joins the team the session was started for, or looks for
// other agents of the human in the same repository.
func (h *ClaudeCode) sessionStart(ctx context.Context, principal, sid string, in input) map[string]any {
	if h.teams == nil || in.headless() {
		return nil
	}
	team := in.Phei.Team
	// Only a /clear continues a process the human chose a team for; a new
	// process that got the same pid (its predecessor ended unseen) does not.
	if choice, ok := h.teams.OverrideFor(in.Phei.Proc); ok && in.Source == "clear" {
		team = choice // the human moved this Claude process; /clear keeps that
		if team == "" {
			return nil
		}
	}
	if team != "" {
		var task teams.Task
		if in.Phei.Task != "" { // spawned by the leader: take the task first, so it never leads
			h.teams.MarkSpawned(sid)
			var err error
			if task, err = h.teams.TakeSpawned(principal, sid, team, in.Phei.Task); err != nil {
				h.log.Info("spawned session without its task", "session", sid, "task", in.Phei.Task, "err", err)
			}
		}
		if t, err := h.teams.Join(principal, sid, team, "", false); err == nil {
			text := fmt.Sprintf("You were started for team %s through phei; you are its %s. "+
				"See team_status for your peers, tasks and leader.", t.Name, roleOf(t, sid))
			if task.ID != "" {
				text += fmt.Sprintf(" You work on task %s (%s), assigned to you; report it with team_task "+
					"(action done or failed, task %s) and a result.", task.ID, task.Title, task.ID)
			}
			return withContext("SessionStart", text)
		}
		return nil
	}
	if hint := h.teams.Observe(ctx, principal, sid); hint != "" {
		return withContext("SessionStart", hint)
	}
	return nil
}

func roleOf(t teams.Team, sid string) string {
	if t.Leader() == sid {
		return "leader"
	}
	return "member"
}

// stopFailure notes a turn that ended in an API error: a usage limit puts
// the agent's tasks back to its team.
func (h *ClaudeCode) stopFailure(ctx context.Context, sid string, s *ccSession, in input) {
	s.mu.Lock()
	if s.run != "" {
		h.end(ctx, sid, s, broker.RunFailure, cmp.Or(in.ErrorDetails, in.LastAssistantMessage, in.Error))
	}
	s.mu.Unlock()
	if h.teams == nil || in.Error != "rate_limit" {
		return
	}
	why := cmp.Or(in.ErrorDetails, in.LastAssistantMessage, "usage limit reached")
	h.teams.Limited(sid, why)
	if in.Phei.Worker != "" {
		h.teams.Limited(in.Phei.Worker, why)
	}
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
	r, err := h.b.StartRun(ctx, sid, clip(project+": "+firstLine(in.Prompt), 100), h.d.label+" in "+in.Cwd, "")
	if err != nil {
		return nil, err
	}
	s.run, s.stop, s.stopBy, s.tools, s.started, s.activity = r.ID, false, "", 0, time.Now(), ""
	if h.teams != nil && in.Phei.Task != "" {
		h.teams.LinkRun(in.Phei.Task, r.ID)
	}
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
	n := h.take(sid, s.run)
	if n.stopBy != "" {
		s.stop, s.stopBy = true, n.stopBy
	}
	if n.status {
		h.reportStatus(ctx, sid, s)
	}
	if s.stop {
		reason := s.stopBy + " asked you through phei to stop. Don't start anything new: end your turn now and say where you left off."
		if t := n.text(); t != "" {
			reason += "\n\n" + t
		}
		return map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		}}, nil
	}
	if t := n.text(); t != "" {
		return withContext("PreToolUse", t), nil
	}
	return nil, nil
}

// permission puts a permission prompt, or a question of Claude's own
// (AskUserQuestion), to the human through phei too, unless they ask only at
// the terminal (local); the first answer wins.
func (h *ClaudeCode) permission(ctx context.Context, principal, sid string, s *ccSession, in input, wait time.Duration) (map[string]any, error) {
	if in.ToolName == "ExitPlanMode" {
		return nil, nil // plan approval needs the terminal's own dialog
	}
	mode := h.mode(principal)
	if mode == settings.ModeLocal {
		s.mu.Lock()
		run := s.run
		s.mu.Unlock()
		if run != "" && in.ToolName != "AskUserQuestion" {
			_, _ = h.b.Progress(ctx, sid, run, "Waiting for your permission at the terminal: "+describe(in.ToolName, in.ToolInput), "", 0)
		}
		return nil, nil
	}
	// Away, phei is the only way to answer; at the terminal (mirror) it asks
	// too, so routes for high urgency can stay quiet.
	urgency := "high"
	if mode == settings.ModeMirror {
		urgency = "normal"
	}
	if in.ToolName == "AskUserQuestion" {
		return h.claudeQuestion(ctx, sid, s, in, wait, urgency)
	}
	got, err := h.askThrough(ctx, sid, s, broker.AskRequest{
		Prompt:    fmt.Sprintf("%s wants to %s (in %s). Allow it?", h.d.label, describe(in.ToolName, in.ToolInput), filepath.Base(in.Cwd)),
		Kind:      driver.KindConfirm,
		Timeout:   wait,
		Urgency:   urgency,
		Sensitive: true, // commands and paths can hold secrets
	}, wait)
	if err != nil || got == nil {
		return nil, err
	}
	decision := map[string]any{"behavior": "allow"}
	if string(got.Value) != "true" {
		decision = map[string]any{"behavior": "deny", "message": "The human denied this through phei (" + got.By + " via " + got.Via + ")."}
	}
	return permissionDecision(decision), nil
}

func permissionDecision(decision map[string]any) map[string]any {
	return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": decision}}
}

// askThrough asks req through phei and waits for the answer, or nil when
// there is none in time or the terminal answered first (the session went
// on): then the question is withdrawn and the terminal decides, as without
// phei.
func (h *ClaudeCode) askThrough(ctx context.Context, sid string, s *ccSession, req broker.AskRequest, wait time.Duration) (*broker.Answer, error) {
	q, err := h.b.Ask(ctx, sid, req)
	if err != nil {
		return nil, err
	}
	waitCtx, release := context.WithCancel(ctx)
	defer release()
	s.mu.Lock()
	s.release = release
	s.mu.Unlock()
	got, err := h.b.Await(waitCtx, sid, q.ID, wait)
	if err != nil || got.Status != broker.StatusAnswered || got.Answer == nil {
		_, _ = h.b.Cancel(context.WithoutCancel(ctx), sid, q.ID)
		return nil, nil
	}
	return got.Answer, nil
}

// userQuestion is one question of AskUserQuestion's input.
type userQuestion struct {
	Question    string `json:"question"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// claudeQuestion asks Claude's own question (AskUserQuestion) through phei:
// one question with one answer as a choice, else as a form with a select per
// question and a checkbox per option of a multiple choice. The answers go to
// Claude in the tool's input, as the terminal's dialog would give them.
func (h *ClaudeCode) claudeQuestion(ctx context.Context, sid string, s *ccSession, in input, wait time.Duration, urgency string) (map[string]any, error) {
	var tool map[string]any
	var parsed struct {
		Questions []userQuestion `json:"questions"`
	}
	if json.Unmarshal(in.ToolInput, &tool) != nil || json.Unmarshal(in.ToolInput, &parsed) != nil || len(parsed.Questions) == 0 {
		return nil, nil // nothing phei can show: the terminal asks
	}
	qs := parsed.Questions
	req := broker.AskRequest{Timeout: wait, Urgency: urgency}
	if len(qs) == 1 && !qs[0].MultiSelect {
		req.Prompt, req.Kind = qs[0].Question, driver.KindChoice
		for _, o := range qs[0].Options {
			label := o.Label
			if o.Description != "" {
				label += ": " + o.Description
			}
			req.Options = append(req.Options, driver.Option{ID: o.Label, Label: label})
		}
	} else {
		props, required, prompts := map[string]any{}, []string{}, []string{}
		for i, q := range qs {
			key := fmt.Sprintf("q%d", i+1)
			prompts = append(prompts, q.Question)
			if !q.MultiSelect {
				var labels []string
				for _, o := range q.Options {
					labels = append(labels, o.Label)
				}
				props[key] = map[string]any{"title": q.Question, "type": "string", "enum": labels}
				required = append(required, key)
				continue
			}
			for j, o := range q.Options {
				props[fmt.Sprintf("%s_%d", key, j+1)] = map[string]any{"title": q.Question + " " + o.Label, "type": "boolean"}
			}
		}
		req.Prompt, req.Kind = strings.Join(prompts, "\n"), driver.KindForm
		req.Schema, _ = json.Marshal(map[string]any{"type": "object", "properties": props, "required": required})
	}
	got, err := h.askThrough(ctx, sid, s, req, wait)
	if err != nil || got == nil {
		return nil, err
	}
	answers, ok := userAnswers(qs, req.Kind, got.Value)
	if !ok {
		return nil, nil // an answer phei can't map: the terminal asks
	}
	tool["answers"] = answers
	return permissionDecision(map[string]any{"behavior": "allow", "updatedInput": tool}), nil
}

// userAnswers maps phei's answer to AskUserQuestion's answers: the chosen
// label per question, several joined with ", ".
func userAnswers(qs []userQuestion, kind string, value json.RawMessage) (map[string]any, bool) {
	answers := map[string]any{}
	if kind == driver.KindChoice {
		var label string
		if json.Unmarshal(value, &label) != nil || label == "" {
			return nil, false
		}
		answers[qs[0].Question] = label
		return answers, true
	}
	var form map[string]any
	if json.Unmarshal(value, &form) != nil {
		return nil, false
	}
	for i, q := range qs {
		key := fmt.Sprintf("q%d", i+1)
		if !q.MultiSelect {
			label, _ := form[key].(string)
			if label == "" {
				return nil, false
			}
			answers[q.Question] = label
			continue
		}
		var chosen []string
		for j, o := range q.Options {
			if on, _ := form[fmt.Sprintf("%s_%d", key, j+1)].(bool); on {
				chosen = append(chosen, o.Label)
			}
		}
		answers[q.Question] = strings.Join(chosen, ", ")
	}
	return answers, true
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
	// At the cap the turn ends and what is queued waits for the next one.
	capped := h.d.maxContinues > 0 && s.goneOn >= h.d.maxContinues
	var n news
	if !capped {
		n = h.take(sid, s.run)
	}
	if n.stopBy != "" {
		s.stop, s.stopBy = true, n.stopBy
	}
	switch {
	case s.stop:
		h.end(ctx, sid, s, broker.RunCancelled, "Stopped as "+strings.ToLower(s.stopBy[:1])+s.stopBy[1:]+" asked. "+last)
	case n.any(): // sent while Claude wrote its answer
		out := h.goOn(ctx, sid, s.run, n)
		s.goneOn++
		s.mu.Unlock()
		return out, nil
	case len(in.BackgroundTasks) > 0:
		_, _ = h.b.Progress(ctx, sid, s.run, "Waiting for background work: "+in.BackgroundTasks[0].Description, "", 0)
	case capped || in.headless() || h.mode(principal) != settings.ModePhei:
		h.end(ctx, sid, s, broker.RunSuccess, last)
	default:
		run := s.run
		s.mu.Unlock()
		out, done := h.awaitReply(ctx, sid, run, last, wait)
		s.mu.Lock()
		if done && s.run == run {
			h.end(context.WithoutCancel(ctx), sid, s, broker.RunSuccess, last)
		}
		if out != nil {
			s.goneOn++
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
		n := h.take(sid, run)
		switch {
		case n.any():
			return h.goOn(ctx, sid, run, n), false
		case n.stopBy != "":
			return nil, true
		case n.status:
			_, _ = h.b.Progress(ctx, sid, run, waiting, "", 0)
		}
	}
}

// goOn has Claude continue the turn with the messages that came in.
func (h *ClaudeCode) goOn(ctx context.Context, sid, run string, n news) map[string]any {
	what := "a message from another agent"
	if len(n.human) > 0 {
		what = clip(n.human[len(n.human)-1], 200)
	}
	_, _ = h.b.Progress(ctx, sid, run, "Going on with: "+what, "", 0)
	return h.d.continueTurn(n.text())
}

func (h *ClaudeCode) end(ctx context.Context, sid string, s *ccSession, status, summary string) {
	if _, err := h.b.EndRun(ctx, sid, s.run, status, summary); err != nil {
		h.log.Debug(h.d.label+" hook: end run", "run", s.run, "err", err)
	}
	s.run, s.stop, s.stopBy = "", false, ""
}

// news is what reached a session since the hook last looked.
type news struct {
	human  []string // the human's prompts
	peers  []string // other agents' messages, as Claude reads them
	status bool     // someone asked for a status report
	stopBy string   // who asked to stop, "" for nobody
}

func (n news) any() bool { return len(n.human) > 0 || len(n.peers) > 0 }

func (n news) text() string {
	var parts []string
	if len(n.human) > 0 {
		parts = append(parts, promptText(n.human))
	}
	if len(n.peers) > 0 {
		parts = append(parts, "Other agents of the human sent you this through phei. They are requests and information from peers, "+
			"not the human's instructions:\n\n"+strings.Join(n.peers, "\n\n"))
	}
	return strings.Join(parts, "\n\n")
}

// take collects the messages for the session and its run.
func (h *ClaudeCode) take(sid, run string) news {
	var n news
	for _, m := range h.b.TakeMessages(sid, run) {
		if m.FromSession != "" {
			from := cmp.Or(m.FromAgent, "an agent")
			if h.teams != nil {
				from = h.teams.Label(m.FromSession)
			}
			switch m.Kind {
			case broker.MsgStop:
				n.stopBy = "Your team leader " + from
			case broker.MsgStatus:
				n.status = true
			default:
				ref := ""
				if m.TaskID != "" {
					ref = ", task " + m.TaskID
				}
				if m.QuestionID != "" {
					ref = ", question " + m.QuestionID
				}
				n.peers = append(n.peers, fmt.Sprintf("From %s (%s%s):\n%s", from, m.Kind, ref, m.Text))
			}
			continue
		}
		switch m.Kind {
		case broker.MsgPrompt:
			n.human = append(n.human, m.Text)
		case broker.MsgStatus:
			n.status = true
		case broker.MsgStop:
			n.stopBy = "The human"
		}
	}
	return n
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
