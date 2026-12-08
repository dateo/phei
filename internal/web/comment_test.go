package web

import (
	"net/http"
	"strings"
	"testing"
)

// TestAnswerCommentReachesTheAgent: the human answers no and says why; the
// agent that asked gets both.
func TestAnswerCommentReachesTheAgent(t *testing.T) {
	ts, _ := start(t)
	agent := connect(t, ts.URL, "tok-alice", "claude-code")
	q := call(t, agent, "ask_user", map[string]any{"prompt": "Will you create these DNS records?", "kind": "confirm", "wait_seconds": 0})
	id := q["question_id"].(string)

	code, out := api(t, http.MethodPost, ts.URL+"/api/questions/"+id+"/answer", "tok-alice",
		map[string]any{"value": false, "comment": "  the firewall must change too  "})
	if code != http.StatusOK {
		t.Fatalf("answer: %d %v", code, out)
	}
	if a := out["answer"].(map[string]any); a["comment"] != "the firewall must change too" {
		t.Fatalf("stored answer: %v", a)
	}
	got := call(t, agent, "await_answer", map[string]any{"question_id": id, "wait_seconds": 0})
	if got["answer"] != false || got["comment"] != "the firewall must change too" {
		t.Fatalf("await: %v", got)
	}
}

func TestAnswerWithoutCommentHasNone(t *testing.T) {
	ts, _ := start(t)
	agent := connect(t, ts.URL, "tok-alice", "claude-code")
	id := call(t, agent, "ask_user", map[string]any{"prompt": "Ship?", "kind": "confirm", "wait_seconds": 0})["question_id"].(string)
	if code, out := api(t, http.MethodPost, ts.URL+"/api/questions/"+id+"/answer", "tok-alice", map[string]any{"value": true, "comment": "   "}); code != http.StatusOK {
		t.Fatalf("answer: %d %v", code, out)
	}
	got := call(t, agent, "await_answer", map[string]any{"question_id": id, "wait_seconds": 0})
	if _, ok := got["comment"]; ok || got["answer"] != true {
		t.Fatalf("await: %v", got)
	}
}

// TestAnswerCommentIsCapped: up to 2000 characters; a longer one is refused
// and leaves the question open.
func TestAnswerCommentIsCapped(t *testing.T) {
	ts, _ := start(t)
	agent := connect(t, ts.URL, "tok-alice", "claude-code")
	id := call(t, agent, "ask_user", map[string]any{"prompt": "Ship?", "kind": "confirm", "wait_seconds": 0})["question_id"].(string)
	url := ts.URL + "/api/questions/" + id + "/answer"
	if code, _ := api(t, http.MethodPost, url, "tok-alice", map[string]any{"value": true, "comment": strings.Repeat("ä", 2001)}); code != http.StatusUnprocessableEntity {
		t.Fatalf("too long: %d", code)
	}
	if code, out := api(t, http.MethodPost, url, "tok-alice", map[string]any{"value": true, "comment": strings.Repeat("ä", 2000)}); code != http.StatusOK {
		t.Fatalf("at the cap: %d %v", code, out)
	}
}

// TestLeaderAnswerComment: a team leader answering a held question can add
// a comment too.
func TestLeaderAnswerComment(t *testing.T) {
	srv := startTeams(t)
	lead, sub := connect(t, srv.URL, "tok-alice", "claude-code"), connect(t, srv.URL, "tok-alice", "codex")
	team := call(t, lead, "team_membership", map[string]any{"action": "start", "name": "shop"})["team"].(map[string]any)
	leadID := team["members"].([]any)[0].(map[string]any)["sessionId"].(string)
	call(t, sub, "team_membership", map[string]any{"action": "join", "session_id": leadID})
	asked := call(t, sub, "ask_user", map[string]any{"prompt": "Postgres?", "kind": "confirm", "wait_seconds": 0})
	call(t, lead, "team_question", map[string]any{"action": "answer", "question_id": asked["question_id"], "answer": true, "comment": "the shop already runs it"})
	ans := call(t, sub, "await_answer", map[string]any{"question_id": asked["question_id"], "wait_seconds": 0})
	if ans["answer"] != true || ans["comment"] != "the shop already runs it" {
		t.Fatalf("answer: %v", ans)
	}
}
