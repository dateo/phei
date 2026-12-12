package web

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
)

var reportSourceRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// report: POST /api/reports {source, title, summary, urgency} sends the user
// a finished notice (broker.Report) under the session phei-report-<source>,
// e.g. the stack's weekly token summary. Admin only, like other services.
func (s *Server) report(w http.ResponseWriter, r *http.Request, p string) {
	var in struct {
		Source  string `json:"source"`
		Title   string `json:"title"`
		Summary string `json:"summary"`
		Urgency string `json:"urgency"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil || !reportSourceRe.MatchString(in.Source) {
		writeErr(w, http.StatusBadRequest, "send {\"source\": \"a-name\", \"title\": ..., \"summary\": ...}")
		return
	}
	sid := "phei-report-" + in.Source
	if _, err := s.b.OpenSession(sid, p, in.Source); err != nil {
		writeBrokerErr(w, err)
		return
	}
	v, err := s.b.Report(r.Context(), sid, in.Title, in.Summary, in.Urgency)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(v)
}
