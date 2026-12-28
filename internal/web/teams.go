package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/dateo/phei/internal/teams"
)

// SetTeams wires agent teams and the worker API.
func (s *Server) SetTeams(m *teams.Manager) { s.teams = m }

func (s *Server) teamRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/teams", s.authed(s.listTeams))
	mux.HandleFunc("POST /api/teams/{team}/leader", s.admin(s.setLeader))
	// Standing teams (by agent) the user makes and changes.
	mux.HandleFunc("POST /api/teams", s.admin(s.createTeam))
	mux.HandleFunc("PATCH /api/teams/{team}", s.admin(s.updateTeam))
	mux.HandleFunc("DELETE /api/teams/{team}", s.admin(s.deleteTeam))
	mux.HandleFunc("POST /api/teams/{team}/members", s.admin(s.addMember))
	mux.HandleFunc("DELETE /api/teams/{team}/members/{session}", s.admin(s.removeMember))
	mux.HandleFunc("POST /api/teams/workers", s.authed(s.registerWorker))
	mux.HandleFunc("POST /api/teams/workers/{id}/next", s.authed(s.nextTask))
	mux.HandleFunc("DELETE /api/teams/workers/{id}", s.authed(s.leaveWorker))
	mux.HandleFunc("POST /api/teams/tasks/{id}/complete", s.authed(s.completeTask))
	mux.HandleFunc("POST /api/teams/tasks/{id}/usage", s.admin(s.taskUsage))
	mux.HandleFunc("POST /api/teams/tasks/{id}/budget", s.admin(s.taskBudget))
	mux.HandleFunc("POST /api/teams/tasks/{id}/check", s.admin(s.taskCheck))
	mux.HandleFunc("POST /api/teams/tasks/{id}/move", s.admin(s.moveTask))
	mux.HandleFunc("POST /api/teams/{team}/tasks", s.admin(s.assignTask))
	mux.HandleFunc("POST /api/teams/tasks/{id}/start", s.admin(s.startTask))
	mux.HandleFunc("GET /api/teams/playbooks", s.authed(s.listPlaybooks))
	mux.HandleFunc("GET /api/teams/playbooks/{id}", s.authed(s.getPlaybook))
	mux.HandleFunc("POST /api/teams/playbooks", s.admin(s.savePlaybook))
	mux.HandleFunc("PUT /api/teams/playbooks/{id}", s.admin(s.savePlaybook))
	mux.HandleFunc("DELETE /api/teams/playbooks/{id}", s.admin(s.deletePlaybook))
}

func (s *Server) noTeams(w http.ResponseWriter) bool {
	if s.teams == nil {
		writeErr(w, http.StatusNotImplemented, "teams are not available on this server")
		return true
	}
	return false
}

// listTeams shows the user's teams: members with their pressure, tasks.
func (s *Server) listTeams(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	out := []teams.View{}
	for _, t := range s.teams.Teams(p) {
		if v, ok := s.teams.ViewOf(p, t.ID); ok {
			out = append(out, v)
		}
	}
	writeJSON(w, out)
}

// setLeader makes an agent lead the user's team: {session_id, pin}; pin
// (default true) keeps agents from moving the lead away from it.
func (s *Server) setLeader(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
		Pin       *bool  `json:"pin"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || in.SessionID == "" {
		writeErr(w, http.StatusBadRequest, "send {\"session_id\": the member to lead, \"pin\": true (default) or false}")
		return
	}
	t, err := s.teams.SetLeader(p, r.PathValue("team"), in.SessionID, in.Pin == nil || *in.Pin)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

var workerName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// workerSession is a worker's session id: stable, so a restarted worker is
// the same team member. A worker's name has no @, so the id names one user
// and worker: "w-x@a-b" is worker x of user a-b, "w-b-x@a" worker b-x of a.
func workerSession(principal, name string) string { return "w-" + name + "@" + principal }

// isWorkerOf says whether sid is a worker session of principal.
func isWorkerOf(sid, principal string) bool {
	name, user, ok := strings.Cut(strings.TrimPrefix(sid, "w-"), "@")
	return ok && strings.HasPrefix(sid, "w-") && user == principal && workerName.MatchString(name)
}

// registerWorker puts a headless worker into a team: {name, team}.
func (s *Server) registerWorker(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Name string `json:"name"`
		Team string `json:"team"`
		Host string `json:"host"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || !workerName.MatchString(in.Name) || strings.TrimSpace(in.Team) == "" {
		writeErr(w, http.StatusBadRequest, "send {\"name\": letters, digits, . _ -; \"team\": a team's name or id}")
		return
	}
	sid := workerSession(p, in.Name)
	if _, err := s.b.OpenSession(sid, p, "phei-worker "+in.Name); err != nil {
		writeBrokerErr(w, err)
		return
	}
	t, err := s.teams.Join(p, sid, in.Team, "", true)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	s.teams.Report(sid, func(i *teams.Info) { i.Host, i.State = in.Host, teams.StateIdle })
	writeJSON(w, map[string]any{"session_id": sid, "team": t})
}

// ownWorker checks the worker session is the user's, and touches it.
func (s *Server) ownWorker(w http.ResponseWriter, p, sid string) bool {
	if !isWorkerOf(sid, p) {
		writeErr(w, http.StatusNotFound, "no such worker")
		return false
	}
	if _, err := s.b.OpenSession(sid, p, ""); err != nil {
		writeBrokerErr(w, err)
		return false
	}
	return true
}

// nextTask waits up to ?wait (default 50s) for a task for the worker and
// assigns it; 204 when none came. The body may carry the worker's load.
func (s *Server) nextTask(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	sid := r.PathValue("id")
	if !s.ownWorker(w, p, sid) {
		return
	}
	var load struct {
		Load1     float64 `json:"load1"`
		MemFreeMB int64   `json:"mem_free_mb"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&load)
	s.teams.Report(sid, func(i *teams.Info) {
		i.Load1, i.MemFreeMB = load.Load1, load.MemFreeMB
		if i.State != teams.StateLimited {
			i.State, i.Activity = teams.StateIdle, ""
		}
	})
	wait, err := time.ParseDuration(r.URL.Query().Get("wait"))
	if err != nil || wait <= 0 || wait > 5*time.Minute {
		wait = 50 * time.Second
	}
	task, ok := s.teams.NextTask(r.Context(), sid, wait)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.teams.Report(sid, func(i *teams.Info) { i.State, i.Activity = teams.StateWorking, "task "+task.ID+": "+task.Title })
	writeJSON(w, task)
}

func (s *Server) leaveWorker(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	sid := r.PathValue("id")
	if !s.ownWorker(w, p, sid) {
		return
	}
	s.teams.Leave(sid)
	s.b.CloseSession(sid)
	w.WriteHeader(http.StatusNoContent)
}

// completeTask reports a task's outcome: {session_id, ok, result, report}.
func (s *Server) completeTask(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		SessionID string            `json:"session_id"`
		OK        bool              `json:"ok"`
		Result    string            `json:"result"`
		Report    *teams.TaskReport `json:"report"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"session_id\", \"ok\", \"result\", \"report\"}")
		return
	}
	if _, err := s.b.OpenSession(in.SessionID, p, ""); err != nil {
		writeBrokerErr(w, err)
		return
	}
	t, err := s.teams.Complete(in.SessionID, r.PathValue("id"), in.OK, in.Result, in.Report)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

// createTeam makes a standing team: {name, agents, leaderAgent}.
func (s *Server) createTeam(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Name        string   `json:"name"`
		Agents      []string `json:"agents"`
		LeaderAgent string   `json:"leaderAgent"`
		Playbook    string   `json:"playbook"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"name\", \"agents\": [...], \"leaderAgent\"} or {\"name\", \"playbook\"}")
		return
	}
	var t teams.Team
	var err error
	if in.Playbook != "" {
		t, err = s.teams.CreateFromPlaybook(p, in.Name, in.Playbook)
	} else {
		t, err = s.teams.CreateStanding(p, in.Name, in.Agents, in.LeaderAgent)
	}
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(t)
}

// updateTeam changes a standing team: {name?, agents?, leaderAgent?, spawn?}.
func (s *Server) updateTeam(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Name        *string            `json:"name"`
		Agents      *[]string          `json:"agents"`
		LeaderAgent *string            `json:"leaderAgent"`
		Spawn       *teams.SpawnPolicy `json:"spawn"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"name\"?, \"agents\"?, \"leaderAgent\"?, \"spawn\"?}")
		return
	}
	t, err := s.teams.Update(p, r.PathValue("team"), in.Name, in.Agents, in.LeaderAgent, in.Spawn)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

func (s *Server) deleteTeam(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	if err := s.teams.Delete(p, r.PathValue("team")); err != nil {
		writeBrokerErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// addMember puts a running session into a team: {session_id}.
func (s *Server) addMember(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || in.SessionID == "" {
		writeErr(w, http.StatusBadRequest, "send {\"session_id\"}")
		return
	}
	t, err := s.teams.AddSession(p, r.PathValue("team"), in.SessionID)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	if err := s.teams.RemoveSession(p, r.PathValue("team"), r.PathValue("session")); err != nil {
		writeBrokerErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// taskUsage records what a task's sessions did, {used, compactions,
// failing}, as counted by whoever runs them (marathon's broker): {task,
// stop}. stop says the task is over its budget or a circuit breaker stopped
// it, and its sessions should be interrupted.
func (s *Server) taskUsage(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in teams.Usage
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"used\", \"compactions\", \"failing\": {\"command\", \"count\"}}")
		return
	}
	t, stop, err := s.teams.ReportUsage(p, r.PathValue("id"), in)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"task": t, "stop": stop})
}

// taskCheck records what running a done task's done_when again gave:
// {state: pass|fail|error|not_runnable, command, commit, ran, exit, tail}.
func (s *Server) taskCheck(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in teams.TaskCheck
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"state\", \"command\", \"commit\", \"exit\", \"tail\"}")
		return
	}
	t, err := s.teams.RecordCheck(p, r.PathValue("id"), in)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

// moveTask hands an unfinished spawned task to another agent of its team,
// {agent, why?}, as the user; it answers the task that goes on (move.go).
func (s *Server) moveTask(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Agent string `json:"agent"`
		Why   string `json:"why"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil || in.Agent == "" {
		writeErr(w, http.StatusBadRequest, "send {\"agent\", \"why\"}")
		return
	}
	t, err := s.teams.Move(p, r.PathValue("id"), in.Agent, in.Why)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

// assignTask gives a standing team's leader a task from the user,
// {title, spec: {goal, doneWhen, ...}, root}; root is the folder to start the
// leader in when no leader session runs.
func (s *Server) assignTask(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Title string          `json:"title"`
		Spec  *teams.TaskSpec `json:"spec"`
		Root  string          `json:"root"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"title\", \"spec\": {\"goal\", \"doneWhen\"}, \"root\"}")
		return
	}
	t, err := s.teams.Assign(p, r.PathValue("team"), in.Title, in.Spec, in.Root)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

// startTask starts a session for an open task nobody took, {agent, root?}.
func (s *Server) startTask(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Agent string `json:"agent"`
		Root  string `json:"root"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"agent\", \"root\"?}")
		return
	}
	t, err := s.teams.Start(p, r.PathValue("id"), in.Agent, in.Root)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

// taskBudget sets a task's token budget, {budget}, as the user: a task stopped at its budget goes on.
func (s *Server) taskBudget(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Budget int64 `json:"budget"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"budget\"}")
		return
	}
	t, err := s.teams.SetBudget(p, "", r.PathValue("id"), in.Budget)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, t)
}

// Playbooks (teams/playbook.go): the human's team descriptions, edited in
// marathon. PUT takes the version it read and answers 409 when another save
// came in between.

func (s *Server) listPlaybooks(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	out := s.teams.Playbooks(p)
	if out == nil {
		out = []teams.Playbook{}
	}
	writeJSON(w, out)
}

func (s *Server) getPlaybook(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	pb, err := s.teams.Playbook(p, r.PathValue("id"))
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, pb)
}

func (s *Server) savePlaybook(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	var in struct {
		Name    string             `json:"name"`
		Version int                `json:"version"`
		Spec    teams.PlaybookSpec `json:"spec"`
		Note    string             `json:"note"` // why it changed, for the leaders of its teams
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"name\", \"version\", \"spec\": {\"roles\": [...], ...}, \"note\"?}")
		return
	}
	id := r.PathValue("id")
	pb, err := s.teams.SavePlaybook(p, id, in.Name, in.Version, in.Spec)
	if errors.Is(err, teams.ErrStale) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	if id != "" && strings.TrimSpace(in.Note) != "" {
		s.teams.TellPlaybookTeams(p, pb, in.Note)
	}
	w.Header().Set("Content-Type", "application/json")
	if id == "" {
		w.WriteHeader(http.StatusCreated)
	}
	_ = json.NewEncoder(w).Encode(pb)
}

func (s *Server) deletePlaybook(w http.ResponseWriter, r *http.Request, p string) {
	if s.noTeams(w) {
		return
	}
	if err := s.teams.DeletePlaybook(p, r.PathValue("id")); err != nil {
		writeBrokerErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
