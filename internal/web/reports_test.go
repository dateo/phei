package web

import (
	"net/http"
	"testing"
)

// TestReports: a service (the stack's broker, with the admin token) sends a
// finished notice; an agent's token may not, and the source must be a name.
func TestReports(t *testing.T) {
	srv, ws := start(t)
	ws.cfg.Users[0].AdminSHA256 = []string{hash("tok-admin")}
	body := map[string]any{"source": "marathon", "title": "Weekly token summary", "summary": "12 tasks done, $4.10 each"}
	code, out := api(t, http.MethodPost, srv.URL+"/api/reports", "tok-admin", body)
	if code != http.StatusCreated {
		t.Fatalf("report: %d %v", code, out)
	}
	if out["status"] != "success" || out["title"] != "Weekly token summary" || out["sessionId"] != "phei-report-marathon" || out["ended"] == nil {
		t.Fatalf("report run: %v", out)
	}
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/reports", "tok-alice", body); code != http.StatusForbidden {
		t.Fatalf("an agent token sent a report: %d", code)
	}
	for _, c := range []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"source": "Marathon!", "title": "t", "summary": "s"}, http.StatusBadRequest},
		{map[string]any{"source": "marathon", "title": "", "summary": "s"}, http.StatusUnprocessableEntity},
		{map[string]any{"source": "marathon", "title": "t", "summary": " "}, http.StatusUnprocessableEntity},
	} {
		if code, _ := api(t, http.MethodPost, srv.URL+"/api/reports", "tok-admin", c.body); code != c.want {
			t.Fatalf("%v: %d, want %d", c.body, code, c.want)
		}
	}
}
