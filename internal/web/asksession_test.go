package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestAskUsesTheHookSession: an MCP connection that names a Claude process
// with a hook session (X-Phei-Proc, X-Phei-Agent) asks as that session, so
// the question belongs to Claude's conversation (cc-…), also after an MCP
// reconnect. Without such a session it asks as the MCP connection.
func TestAskUsesTheHookSession(t *testing.T) {
	srv, _ := startTeamsManager(t, nil)
	body := map[string]any{"session_id": "h1", "hook_event_name": "SessionStart", "cwd": "/src/shop",
		"phei": map[string]any{"agent": "claude-1", "proc": "box:100"}}
	if code, out := api(t, http.MethodPost, srv.URL+"/api/hooks/claude-code", "tok-alice", body); code != http.StatusOK {
		t.Fatalf("hook: %d %v", code, out)
	}
	connectAs := func(proc string) *mcp.ClientSession {
		c := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1"}, nil)
		cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp",
			HTTPClient: &http.Client{Transport: headers{map[string]string{"X-Phei-Proc": proc, "X-Phei-Agent": "claude-1"}, bearer{"tok-alice"}}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
	sessionOf := func(qid string) string {
		_, inbox := api(t, http.MethodGet, srv.URL+"/api/inbox", "tok-alice", nil)
		for _, q := range inbox["questions"].([]any) {
			if q := q.(map[string]any); q["id"] == qid {
				return q["sessionId"].(string)
			}
		}
		t.Fatalf("question %s not in the inbox", qid)
		return ""
	}

	same := connectAs("box:100")
	qid := callTool(t, same, "ask_user", map[string]any{"prompt": "Ship?", "kind": "confirm", "wait_seconds": 0})["question_id"].(string)
	if sid := sessionOf(qid); sid != "cc-h1" {
		t.Fatalf("asked as %q, want the hook session cc-h1", sid)
	}
	if out := callTool(t, same, "await_answer", map[string]any{"question_id": qid, "wait_seconds": 0}); out["status"] != "pending" {
		t.Fatalf("await: %v", out)
	}
	if out := callTool(t, same, "cancel_question", map[string]any{"question_id": qid}); out["status"] != "cancelled" {
		t.Fatalf("cancel: %v", out)
	}

	other := connectAs("box:200")
	qid = callTool(t, other, "ask_user", map[string]any{"prompt": "Ship?", "kind": "confirm", "wait_seconds": 0})["question_id"].(string)
	if sid := sessionOf(qid); strings.HasPrefix(sid, "cc-") || sid == "" {
		t.Fatalf("asked as %q, want the MCP session", sid)
	}
	if out := callTool(t, other, "cancel_question", map[string]any{"question_id": qid}); out["status"] != "cancelled" {
		t.Fatalf("cancel: %v", out)
	}
}
