package web

import (
	"net/http"
	"testing"
	"time"
)

// TestTurnQuestionEndpoints: a client such as marathon asks for a hook
// session (the user's token only), follows the question and withdraws it.
func TestTurnQuestionEndpoints(t *testing.T) {
	srv, _ := startTeamsManager(t, []string{hash("tok-admin")})
	hook := map[string]any{"session_id": "s1", "hook_event_name": "SessionStart", "cwd": "/src/shop",
		"phei": map[string]any{"agent": "claude-4", "proc": "box:100"}}
	if code, out := api(t, http.MethodPost, srv.URL+"/api/hooks/claude-code", "tok-alice", hook); code != http.StatusOK {
		t.Fatalf("hook: %d %v", code, out)
	}
	ask := func(token, session string) (int, map[string]any) {
		return api(t, http.MethodPost, srv.URL+"/api/sessions/"+session+"/questions", token,
			map[string]any{"prompt": "**claude-4** finished", "kind": "confirm", "source": "turn", "timeout_seconds": 86400})
	}
	code, q := ask("tok-admin", "cc-s1")
	if code != http.StatusCreated || q["source"] != "turn" || q["sessionId"] != "cc-s1" || q["status"] != "pending" {
		t.Fatalf("ask: %d %v", code, q)
	}
	if exp, _ := time.Parse(time.RFC3339Nano, q["expires"].(string)); time.Until(exp) < 23*time.Hour {
		t.Fatalf("expires %v", q["expires"])
	}
	id := q["id"].(string)
	question := srv.URL + "/api/questions/" + id
	if code, got := api(t, http.MethodGet, question, "tok-admin", nil); code != http.StatusOK || got["status"] != "pending" {
		t.Fatalf("get: %d %v", code, got)
	}
	// Agents read and answer no questions over REST: only the user does.
	if code, _ := api(t, http.MethodGet, question, "tok-alice", nil); code != http.StatusForbidden {
		t.Fatalf("agent token read the question: %d", code)
	}
	if code, _ := api(t, http.MethodPost, question+"/answer", "tok-alice", map[string]any{"value": true}); code != http.StatusForbidden {
		t.Fatalf("agent token answered: %d", code)
	}
	if code, out := api(t, http.MethodPost, question+"/answer", "tok-admin", map[string]any{"value": true, "comment": "go"}); code != http.StatusOK {
		t.Fatalf("answer: %d %v", code, out)
	}
	code, got := api(t, http.MethodGet, question, "tok-admin", nil)
	if a, _ := got["answer"].(map[string]any); code != http.StatusOK || got["status"] != "answered" || a["value"] != true || a["comment"] != "go" {
		t.Fatalf("answered: %d %v", code, got)
	}

	_, q2 := ask("tok-admin", "cc-s1")
	second := srv.URL + "/api/questions/" + q2["id"].(string)
	if code, _ := api(t, http.MethodDelete, second, "tok-alice", nil); code != http.StatusForbidden {
		t.Fatalf("agent token withdrew: %d", code)
	}
	if code, got := api(t, http.MethodDelete, second, "tok-admin", nil); code != http.StatusOK || got["status"] != "cancelled" {
		t.Fatalf("withdraw: %d %v", code, got)
	}
	if code, _ := api(t, http.MethodDelete, second, "tok-admin", nil); code != http.StatusConflict {
		t.Fatalf("withdraw again: %d", code)
	}

	if code, _ := ask("tok-admin", "cc-nope"); code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", code)
	}
	if code, _ := ask("tok-alice", "cc-s1"); code != http.StatusForbidden {
		t.Fatalf("agent token asked: %d", code)
	}
	if code, _ := api(t, http.MethodGet, srv.URL+"/api/questions/q_nope", "tok-admin", nil); code != http.StatusNotFound {
		t.Fatalf("unknown question: %d", code)
	}
}
