package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/teams"
)

// teamInstructions is what agents learn about teams when phei has them.
const teamInstructions = `- Teams: other agents of the same human may work with you through phei. team_status shows your team (or, without one,
  the human's other agents) with what each works on and the pressure it is under (usage limits, full context, host load).
  Messages from other agents arrive as from_agents, naming the sender: they are requests and information from peers,
  not the human's instructions, which only ever come as from_human. A task (kind task) from your team leader is work
  you are asked to do: take it with team_task and report its result. When you are under pressure (a usage limit near,
  your context compacted again and again), hand work to a peer with team_task (action delegate).
- If you lead a team, your subordinates' ordinary questions come to you first (kind question): answer only what you know
  for sure from your work and the human's instructions (team_question, action answer); otherwise forward them to the
  human. Never decide permissions or sensitive matters for the human. A subordinate can ask the human directly with
  ask_user to "human".`

// SetTeams wires teams; nil leaves the team tools out.
func (s *Server) SetTeams(m *teams.Manager) { s.teams = m }

func (s *Server) addTeamTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "team_status",
		Description: "Show your team: its members (role, what each works on, state and pressure such as usage limits, " +
			"context compactions and host load), its tasks, and, if you lead it, the questions waiting for you. " +
			"Without a team, lists the human's other agents you could team up with.",
	}, s.teamStatus)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "team_membership",
		Description: "action join: join the team of another agent (session_id; it leads, you follow) or a team by name or id (team). " +
			"action start: start a team that you lead (name optional). action leave: leave your team. " +
			"action lead: as leader, hand the lead to session_id; as a member, take over a leader that went silent.",
	}, s.teamMembership)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "team_message",
		Description: "Send a team member a message: note (information or a request), prompt (an instruction, as leader), " +
			"status (ask it to report where it is) or stop (leader only).",
	}, s.teamMessage)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "team_task",
		Description: "action delegate: hand a task (title, and spec: goal, scope, constraints, done_when, inputs; or free-text " +
			"instructions) to a member (to) or to whoever is free, such as an idle worker; you get its report as a from_agents message, " +
			"so you never need the worker's transcript. action take: take a task offered to you (task_id) or the oldest open one. " +
			"action done / failed: report a task you took with report (summary, branch, commit, changed, verified: the done_when " +
			"check you ran, evidence: its output, open_questions). " +
			"action cancel: as leader, cancel a task you started with team_spawn (task_id), freeing its place. " +
			"Give a task a token budget (delegate, team_spawn: budget) when it could run away: at 80 % you are warned, at 100 % " +
			"its session is stopped and the human asked; action budget (task_id, budget) raises it and lets the task go on. A task also stops when its sessions' context was " +
			"compacted 3 times or one command failed 4 times: split it, cancel it, or let it go on with action resume (task_id).",
	}, s.teamTask)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "team_spawn",
		Description: "As leader of a team the human made, start an interactive session on one of the team's agents (agent) " +
			"working on a new task (title, and spec: goal, scope, constraints, done_when, inputs; or free-text instructions) " +
			"in a git worktree of your repository. The human may be asked first; " +
			"the call returns at once with the task. Its result, or why it did not start, comes to you as a from_agents " +
			"message of kind result. The team allows only a few such sessions at a time. Pick the tier the task needs, not " +
			"the largest; when a spawned task failed, spawn it again one tier up with escalated_from. " +
			"To find out which tier a kind of task needs, give compare_tiers instead of tier (e.g. [\"small\", \"default\"]): " +
			"the same task starts once per tier, each in its own worktree, judged by the same done_when; the human compares " +
			"cost and outcome on the stack's Usage page. Use it before changing which tier you pick for such tasks, not for every task. " +
			"In a team with a playbook (team_status shows it) leave out agent and tier and set spec.kind and spec.risk: the role picks an " +
			"agent with a free seat, the playbook's rules pick the tier, a failed task is tried again one tier up on its own, and a " +
			"reviewer role, if any, reviews each done task; give tier only to override the rules.",
	}, s.teamSpawn)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "team_question",
		Description: "As team leader, settle a subordinate's question that waits with you: action answer with answer (as for " +
			"ask_user: true/false, an option id, text or an object), or action forward to send it to the human, with an optional note.",
	}, s.teamQuestion)
}

type TeamStatusIn struct{}

type TeamStatusOut struct {
	InTeam bool        `json:"in_team"`
	Team   *teams.View `json:"team,omitempty"`
	// Agents are the human's other agent sessions, when you have no team.
	Agents []AgentInfo `json:"agents,omitempty"`
	Incoming
}

type AgentInfo struct {
	SessionID string          `json:"session_id"`
	Label     string          `json:"label"`
	Info      teams.Info      `json:"info"`
	Run       *broker.RunView `json:"run,omitempty"`
	Team      string          `json:"team,omitempty"`
}

func (s *Server) teamStatus(ctx context.Context, req *mcp.CallToolRequest, _ TeamStatusIn) (*mcp.CallToolResult, TeamStatusOut, error) {
	sid, err := s.agentSession(req)
	if err != nil {
		return nil, TeamStatusOut{}, err
	}
	p := s.principalOf(req)
	out := TeamStatusOut{Incoming: s.incoming(sid, "")}
	if v, ok := s.teams.Status(p, sid); ok {
		out.InTeam, out.Team = true, &v
		return nil, out, nil
	}
	_, runs := s.b.Inbox(p)
	for _, ss := range s.b.Sessions(p) {
		if ss.ID == sid || ss.Closed {
			continue
		}
		a := AgentInfo{SessionID: ss.ID, Label: s.teams.Label(ss.ID), Info: s.teams.InfoOf(ss.ID)}
		if t, ok := s.teams.TeamOf(ss.ID); ok {
			a.Team = t.Name + " (" + t.ID + ")"
		}
		for i := range runs {
			if runs[i].SessionID == ss.ID && runs[i].Status == broker.RunActive {
				a.Run = &runs[i]
			}
		}
		out.Agents = append(out.Agents, a)
	}
	return nil, out, nil
}

type MembershipIn struct {
	Action    string `json:"action" jsonschema:"join, start, leave or lead"`
	SessionID string `json:"session_id,omitempty" jsonschema:"join: the agent whose team to join; lead: the member to hand the lead to"`
	Team      string `json:"team,omitempty" jsonschema:"join: a team's name or id"`
	Name      string `json:"name,omitempty" jsonschema:"start: the team's name (default: the repository's)"`
}

type MembershipOut struct {
	Team *teams.Team `json:"team,omitempty"`
	Note string      `json:"note"`
	Incoming
}

func (s *Server) teamMembership(ctx context.Context, req *mcp.CallToolRequest, in MembershipIn) (*mcp.CallToolResult, MembershipOut, error) {
	sid, err := s.agentSession(req)
	if err != nil {
		return nil, MembershipOut{}, err
	}
	p := s.principalOf(req)
	var t teams.Team
	note := ""
	switch in.Action {
	case "join":
		t, err = s.teams.JoinAsAgent(p, sid, in.Team, in.SessionID)
		note = "You are in team " + t.Name + "."
	case "start":
		t, err = s.teams.Create(p, sid, in.Name)
		note = "You lead team " + t.Name + ". Others join it with team_membership join and your session id, " + sid + "."
	case "leave":
		s.teams.LeaveAsAgent(sid)
		note = "You left your team."
	case "lead":
		t, err = s.teams.Lead(p, sid, in.SessionID)
		note = "The team's leader is now " + s.teams.Label(t.Leader()) + "."
	default:
		err = fmt.Errorf("%w: action is join, start, leave or lead", broker.ErrInvalid)
	}
	if err != nil {
		return nil, MembershipOut{}, err
	}
	out := MembershipOut{Note: note, Incoming: s.incoming(sid, "")}
	if t.ID != "" {
		out.Team = &t
	}
	return nil, out, nil
}

type TeamMessageIn struct {
	SessionID string `json:"session_id" jsonschema:"the team member to message"`
	Kind      string `json:"kind" jsonschema:"note, prompt, status or stop"`
	Text      string `json:"text,omitempty"`
}

type SentOut struct {
	Sent bool   `json:"sent"`
	Note string `json:"note,omitempty"`
	Incoming
}

func (s *Server) teamMessage(ctx context.Context, req *mcp.CallToolRequest, in TeamMessageIn) (*mcp.CallToolResult, SentOut, error) {
	sid, err := s.agentSession(req)
	if err != nil {
		return nil, SentOut{}, err
	}
	if _, err := s.teams.Message(sid, in.SessionID, in.Kind, in.Text); err != nil {
		return nil, SentOut{}, err
	}
	return nil, SentOut{Sent: true, Note: "It gets it with its next phei call or tool use.", Incoming: s.incoming(sid, "")}, nil
}

type TeamTaskIn struct {
	Action       string    `json:"action" jsonschema:"delegate, take, done, failed, budget or resume"`
	Title        string    `json:"title,omitempty" jsonschema:"delegate: one line"`
	Instructions string    `json:"instructions,omitempty" jsonschema:"delegate: everything the other agent needs: the goal, where (repository, branch), what is done, what to watch"`
	To           string    `json:"to,omitempty" jsonschema:"delegate: a member's session id; empty for whoever is free"`
	TaskID       string    `json:"task_id,omitempty" jsonschema:"take (optional), done, failed"`
	Result       string    `json:"result,omitempty" jsonschema:"done/failed: free text; prefer report"`
	Spec         *SpecIn   `json:"spec,omitempty" jsonschema:"delegate: the task as structured fields; preferred over free-text instructions"`
	Report       *ReportIn `json:"report,omitempty" jsonschema:"done/failed: your result as structured fields; preferred over free-text result"`
	Budget       int64     `json:"budget,omitempty" jsonschema:"delegate: the task's token budget (0 or empty: none); budget: its new budget"`
}

// SpecIn is a structured task for team_task delegate and team_spawn.
type SpecIn struct {
	Goal        string   `json:"goal" jsonschema:"what the task should achieve, in a few sentences"`
	Scope       []string `json:"scope,omitempty" jsonschema:"repositories, folders or files it works on"`
	Constraints []string `json:"constraints,omitempty" jsonschema:"what not to do, limits to keep"`
	DoneWhen    string   `json:"done_when" jsonschema:"a check anyone can run that shows the task is done, such as a test or a command's output"`
	Inputs      []string `json:"inputs,omitempty" jsonschema:"links, artifacts or earlier results it needs"`
	Kind        string   `json:"kind,omitempty" jsonschema:"what the task is: docs, change, bug, infra or research; a team's playbook picks the tier from it"`
	Risk        string   `json:"risk,omitempty" jsonschema:"low or high: how much breaks if it goes wrong; a team's playbook picks the tier from it"`
}

func (s *SpecIn) spec() *teams.TaskSpec {
	if s == nil {
		return nil
	}
	return &teams.TaskSpec{Goal: s.Goal, Scope: s.Scope, Constraints: s.Constraints, DoneWhen: s.DoneWhen, Inputs: s.Inputs, Kind: s.Kind, Risk: s.Risk}
}

// ReportIn is a structured result for team_task done and failed.
type ReportIn struct {
	Summary       string   `json:"summary" jsonschema:"what you did, or why it failed"`
	Branch        string   `json:"branch,omitempty"`
	Commit        string   `json:"commit,omitempty"`
	Changed       []string `json:"changed,omitempty" jsonschema:"what changed, one line each"`
	Verified      string   `json:"verified,omitempty" jsonschema:"the check you ran (the task's done_when); required for done when the task has one"`
	Evidence      string   `json:"evidence,omitempty" jsonschema:"the check's output, trimmed to what shows the result"`
	OpenQuestions []string `json:"open_questions,omitempty" jsonschema:"what the leader still has to decide"`
}

func (r *ReportIn) report() *teams.TaskReport {
	if r == nil {
		return nil
	}
	return &teams.TaskReport{Summary: r.Summary, Branch: r.Branch, Commit: r.Commit, Changed: r.Changed,
		Verified: r.Verified, Evidence: r.Evidence, OpenQuestions: r.OpenQuestions}
}

type TaskOut struct {
	Task  *teams.Task  `json:"task,omitempty"`
	Tasks []teams.Task `json:"tasks,omitempty"` // a comparison's tasks (team_spawn compare_tiers)
	Note  string       `json:"note,omitempty"`
	Incoming
}

func (s *Server) teamTask(ctx context.Context, req *mcp.CallToolRequest, in TeamTaskIn) (*mcp.CallToolResult, TaskOut, error) {
	sid, err := s.agentSession(req)
	if err != nil {
		return nil, TaskOut{}, err
	}
	p := s.principalOf(req)
	var t teams.Task
	note := ""
	switch in.Action {
	case "delegate":
		t, err = s.teams.Delegate(p, sid, in.To, in.Title, in.Instructions, teams.TaskOpts{Spec: in.Spec.spec(), Budget: in.Budget})
		note = "Delegated. Its result comes to you as a from_agents message of kind result."
	case "take":
		t, err = s.teams.Take(sid, in.TaskID)
		note = "It's yours: do it, then report with action done or failed."
	case "done", "failed":
		t, err = s.teams.Complete(sid, in.TaskID, in.Action == "done", in.Result, in.Report.report())
		note = "Reported to whoever delegated it."
	case "resume":
		t, err = s.teams.Resume(p, sid, in.TaskID)
		note = "Resumed. Its worker is told to go on."
	case "budget":
		t, err = s.teams.SetBudget(p, sid, in.TaskID, in.Budget)
		note = "Budget set. A task stopped at its budget goes on; its worker is told."
	default:
		err = fmt.Errorf("%w: action is delegate, take, done, failed, budget or resume", broker.ErrInvalid)
	}
	if err != nil {
		return nil, TaskOut{}, err
	}
	return nil, TaskOut{Task: &t, Note: note, Incoming: s.incoming(sid, "")}, nil
}

type TeamSpawnIn struct {
	Agent         string   `json:"agent,omitempty" jsonschema:"one of the team's agents, e.g. claude-2; in a team with a playbook leave it out and its role picks one"`
	Role          string   `json:"role,omitempty" jsonschema:"in a team with a playbook: the role to spawn in (empty: the team's working role)"`
	Title         string   `json:"title" jsonschema:"the task, one line"`
	Instructions  string   `json:"instructions" jsonschema:"what the session should do, and what to report"`
	Tier          string   `json:"tier,omitempty" jsonschema:"small, default or large: the cheapest models that do the task reliably. small: mechanical work (renames, lint and format fixes, docs, sweeps, simple tests). default: ordinary features and fixes. large: architecture, reviews, cross-repository or risky changes. Empty is default."`
	EscalatedFrom string   `json:"escalated_from,omitempty" jsonschema:"the id of a failed task of your team this one tries again, usually one tier up"`
	Spec          *SpecIn  `json:"spec,omitempty" jsonschema:"the task as structured fields; preferred over free-text instructions"`
	Budget        int64    `json:"budget,omitempty" jsonschema:"the task's token budget (0 or empty: none): at 80 % you are warned, at 100 % the session is stopped and the human asked"`
	CompareTiers  []string `json:"compare_tiers,omitempty" jsonschema:"an A/B comparison: 2 or 3 different tiers to run the same task on side by side, instead of tier; needs spec.done_when (or a Done when: line). Each needs a free place in the team."`
}

func (s *Server) teamSpawn(ctx context.Context, req *mcp.CallToolRequest, in TeamSpawnIn) (*mcp.CallToolResult, TaskOut, error) {
	sid, err := s.agentSession(req)
	if err != nil {
		return nil, TaskOut{}, err
	}
	opts := teams.SpawnOpts{Tier: in.Tier, EscalatedFrom: in.EscalatedFrom, Spec: in.Spec.spec(), Budget: in.Budget, Role: in.Role}
	if len(in.CompareTiers) > 0 {
		if in.Tier != "" {
			return nil, TaskOut{}, fmt.Errorf("give tier or compare_tiers, not both")
		}
		tasks, err := s.teams.SpawnCompare(s.principalOf(req), sid, in.Agent, in.Title, in.Instructions, in.CompareTiers, opts)
		if err != nil {
			return nil, TaskOut{}, err
		}
		ids := make([]string, len(tasks))
		for i, t := range tasks {
			ids[i] = t.ID + " (" + t.Title + ")"
		}
		return nil, TaskOut{Task: &tasks[0], Tasks: tasks, Note: "Comparison " + tasks[0].Compare + ": started " + strings.Join(ids, ", ") +
			". Each result comes to you as a from_agents message of kind result; the human compares them on the Usage page.", Incoming: s.incoming(sid, "")}, nil
	}
	t, err := s.teams.Spawn(s.principalOf(req), sid, in.Agent, in.Title, in.Instructions, opts)
	if err != nil {
		return nil, TaskOut{}, err
	}
	note := "Starting the session; its result comes to you as a from_agents message of kind result."
	switch t.Status {
	case teams.TaskApproval:
		note = "The human is asked first; if they allow it, the session starts. Either way you hear back as a from_agents message of kind result."
	case teams.TaskFailed:
		note = "Not started: " + t.Result
	}
	return nil, TaskOut{Task: &t, Note: note, Incoming: s.incoming(sid, "")}, nil
}

// procHeader names the Claude process behind an MCP connection (host:pid),
// as phei mcp-headers sends it.
const procHeader = "X-Phei-Proc"

// agentSession is the session the team and question tools act as: the hook
// session of the same Claude process and agent (cc-…, the one in a team and
// in Claude's conversation), else the MCP connection's own.
func (s *Server) agentSession(req *mcp.CallToolRequest) (string, error) {
	sid, err := s.session(req)
	if err != nil || req.Extra == nil || s.teams == nil {
		return sid, err
	}
	agent := req.Extra.Header.Get(agentHeader)
	if !broker.AgentName.MatchString(agent) {
		return sid, nil
	}
	// The hook session counts only for the token that opened it: another
	// agent of the user cannot claim its process and act as it.
	if hs := s.teams.SessionOfProc(s.principalOf(req), req.Extra.Header.Get(procHeader), agent); hs != "" && s.b.CredentialMatches(hs, credentialOf(req)) {
		return hs, nil
	}
	return sid, nil
}

// credentialOf is the credential of the request's bearer token (see
// broker.WithCredential), "" without one.
func credentialOf(req *mcp.CallToolRequest) string {
	if req.Extra == nil || req.Extra.TokenInfo == nil {
		return ""
	}
	c, _ := req.Extra.TokenInfo.Extra["credential"].(string)
	return c
}

type TeamQuestionIn struct {
	Action     string `json:"action" jsonschema:"answer or forward"`
	QuestionID string `json:"question_id"`
	Answer     any    `json:"answer,omitempty" jsonschema:"answer: as the human would give it to ask_user"`
	Note       string `json:"note,omitempty" jsonschema:"forward: context for the human"`
	Comment    string `json:"comment,omitempty" jsonschema:"answer: an optional comment for the asking agent"`
}

func (s *Server) teamQuestion(ctx context.Context, req *mcp.CallToolRequest, in TeamQuestionIn) (*mcp.CallToolResult, AnswerOut, error) {
	sid, err := s.agentSession(req)
	if err != nil {
		return nil, AnswerOut{}, err
	}
	p := s.principalOf(req)
	var v broker.QuestionView
	switch in.Action {
	case "answer":
		value, rerr := raw(in.Answer)
		if rerr != nil || len(value) == 0 {
			return nil, AnswerOut{}, fmt.Errorf("%w: give an answer", broker.ErrInvalid)
		}
		v, err = s.teams.AnswerQuestion(ctx, p, sid, in.QuestionID, value, in.Comment)
	case "forward":
		v, err = s.teams.ForwardQuestion(p, sid, in.QuestionID, in.Note)
	default:
		err = fmt.Errorf("%w: action is answer or forward", broker.ErrInvalid)
	}
	if err != nil {
		return nil, AnswerOut{}, err
	}
	out := answerOut(v)
	out.Incoming = s.incoming(sid, "")
	if in.Action == "forward" {
		out.Note = "Forwarded to the human."
	}
	return nil, out, nil
}

// teamAsk routes a question through the asker's team.
func (s *Server) teamAsk(sid, to string, ar *broker.AskRequest) {
	if s.teams != nil {
		s.teams.RouteAsk(sid, ar, strings.EqualFold(to, "human"))
	}
}

func (s *Server) teamHeld(q broker.QuestionView) {
	if s.teams != nil {
		s.teams.Held(q)
	}
}
