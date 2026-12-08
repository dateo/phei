package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/pkg/driver"
)

// askForSession opens a question for one of the user's sessions, as the
// agent's ask_user would, for a client that asks on the agent's behalf
// (marathon asks about a finished turn's open points, source "turn"). The
// question goes out by the user's question mode and routes like any other.
func (s *Server) askForSession(w http.ResponseWriter, r *http.Request, p string) {
	var in struct {
		Prompt         string          `json:"prompt"`
		Kind           string          `json:"kind"`
		Options        []driver.Option `json:"options"`
		Schema         json.RawMessage `json:"schema"`
		TimeoutSeconds int             `json:"timeout_seconds"`
		Urgency        string          `json:"urgency"`
		Source         string          `json:"source"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil || in.Prompt == "" {
		writeErr(w, http.StatusBadRequest, "send {\"prompt\": ..., \"kind\": ..., \"source\": ...}")
		return
	}
	sid := r.PathValue("session")
	if !s.ownSession(p, sid) {
		writeBrokerErr(w, fmt.Errorf("%w: session %q", broker.ErrNotFound, sid))
		return
	}
	q, err := s.b.Ask(r.Context(), sid, broker.AskRequest{
		Prompt: in.Prompt, Kind: in.Kind, Options: in.Options, Schema: in.Schema, Urgency: in.Urgency,
		Timeout: time.Duration(in.TimeoutSeconds) * time.Second, Source: in.Source,
	})
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(q)
}

// ownSession says whether sid is one of p's sessions.
func (s *Server) ownSession(p, sid string) bool {
	for _, x := range s.b.Sessions(p) {
		if x.ID == sid {
			return true
		}
	}
	return false
}

// question is one of the user's questions, settled or not, with its answer.
func (s *Server) question(w http.ResponseWriter, r *http.Request, p string) {
	q, err := s.b.Question(p, r.PathValue("id"))
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, q)
}

// withdrawQuestion cancels an open question, for a client whose person
// settled the matter elsewhere.
func (s *Server) withdrawQuestion(w http.ResponseWriter, r *http.Request, p string) {
	q, err := s.b.Question(p, r.PathValue("id"))
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	v, err := s.b.Cancel(r.Context(), q.SessionID, q.ID)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, v)
}
