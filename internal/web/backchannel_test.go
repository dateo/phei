package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func send(t *testing.T, srv *httptest.Server, token string, body map[string]any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/messages", strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func fromHuman(out map[string]any) []map[string]any {
	var msgs []map[string]any
	list, _ := out["from_human"].([]any)
	for _, m := range list {
		msgs = append(msgs, m.(map[string]any))
	}
	return msgs
}

func TestBackChannel(t *testing.T) {
	srv, _, b := startModes(t)
	agent := connect(t, srv.URL, "tok-mia", "claude-code")
	if !strings.Contains(agent.InitializeResult().Instructions, "check_messages") {
		t.Fatal("the instructions do not explain the back-channel")
	}
	run := call(t, agent, "notify_start", map[string]any{"title": "migrate"})
	runID := run["run_id"].(string)

	// Stop, for the run: it arrives with the next phei call, once.
	if code, m := send(t, srv, "tok-mia", map[string]any{"kind": "stop", "run_id": runID}); code != http.StatusAccepted || m["delivered"] != nil {
		t.Fatalf("send: %d %v", code, m)
	}
	got := fromHuman(call(t, agent, "notify_progress", map[string]any{"run_id": runID, "message": "step 2"}))
	if len(got) != 1 || got[0]["kind"] != "stop" || got[0]["run_id"] != runID {
		t.Fatalf("progress result: %v", got)
	}
	if again := fromHuman(call(t, agent, "notify_progress", map[string]any{"run_id": runID, "message": "step 3"})); len(again) != 0 {
		t.Fatalf("delivered twice: %v", again)
	}
	if msgs := b.Messages("mia"); len(msgs) != 1 || msgs[0].Delivered == nil {
		t.Fatalf("not marked delivered: %+v", msgs)
	}

	// A prompt and a status request, for the session, via check_messages.
	sessions := b.Sessions("mia")
	sid := sessions[len(sessions)-1].ID
	send(t, srv, "tok-mia", map[string]any{"kind": "prompt", "text": "also update the changelog", "session_id": sid})
	send(t, srv, "tok-mia", map[string]any{"kind": "status", "session_id": sid})
	got = fromHuman(call(t, agent, "check_messages", map[string]any{}))
	if len(got) != 2 || got[0]["kind"] != "prompt" || got[0]["text"] != "also update the changelog" || got[1]["kind"] != "status" {
		t.Fatalf("check_messages: %v", got)
	}
	if out := call(t, agent, "check_messages", map[string]any{}); out["note"] != "Nothing from the human." {
		t.Fatalf("empty check: %v", out)
	}
}

func TestStopEndsAWait(t *testing.T) {
	srv, _, b := startModes(t)
	agent := connect(t, srv.URL, "tok-mia", "claude-code")
	q := call(t, agent, "ask_user", map[string]any{"prompt": "Which branch?", "wait_seconds": 0})
	sessions := b.Sessions("mia")
	sid := sessions[len(sessions)-1].ID
	go func() {
		time.Sleep(300 * time.Millisecond)
		send(t, srv, "tok-mia", map[string]any{"kind": "stop", "session_id": sid})
	}()
	start := time.Now()
	out := call(t, agent, "await_answer", map[string]any{"question_id": q["question_id"], "wait_seconds": 50})
	if got := fromHuman(out); len(got) != 1 || got[0]["kind"] != "stop" || out["status"] != "pending" {
		t.Fatalf("await: %v", out)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("the stop waited %s", took)
	}
}

func TestRunMessagesReachAReconnectedAgent(t *testing.T) {
	srv, _, _ := startModes(t)
	first := connect(t, srv.URL, "tok-mia", "claude-code")
	runID := call(t, first, "notify_start", map[string]any{"title": "long job"})["run_id"].(string)

	// The agent lost its session without closing it (phei restarted, the
	// network dropped) and comes back in a new one; the run is still on.
	again := connect(t, srv.URL, "tok-mia", "claude-code")
	if code, out := send(t, srv, "tok-mia", map[string]any{"kind": "status", "run_id": runID}); code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	if got := fromHuman(call(t, again, "check_messages", map[string]any{"run_id": runID})); len(got) != 1 || got[0]["kind"] != "status" {
		t.Fatalf("reconnected agent: %v", got)
	}
}

func TestBackChannelChecks(t *testing.T) {
	srv, _, b := startModes(t)
	agent := connect(t, srv.URL, "tok-mia", "claude-code")
	runID := call(t, agent, "notify_start", map[string]any{"title": "x"})["run_id"].(string)
	sessions := b.Sessions("mia")
	sid := sessions[len(sessions)-1].ID
	other := connect(t, srv.URL, "tok-pia", "codex")

	cases := map[string]struct {
		token string
		body  map[string]any
		code  int
	}{
		"empty prompt":         {"tok-mia", map[string]any{"kind": "prompt", "text": " ", "run_id": runID}, http.StatusUnprocessableEntity},
		"unknown kind":         {"tok-mia", map[string]any{"kind": "reboot", "run_id": runID}, http.StatusUnprocessableEntity},
		"no target":            {"tok-mia", map[string]any{"kind": "stop"}, http.StatusBadRequest},
		"two targets":          {"tok-mia", map[string]any{"kind": "stop", "run_id": runID, "session_id": sid}, http.StatusBadRequest},
		"someone else's run":   {"tok-pia", map[string]any{"kind": "stop", "run_id": runID}, http.StatusNotFound},
		"someone else's agent": {"tok-pia", map[string]any{"kind": "stop", "session_id": sid}, http.StatusNotFound},
	}
	for name, c := range cases {
		if code, out := send(t, srv, c.token, c.body); code != c.code {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	// pia's agent never sees mia's messages.
	send(t, srv, "tok-mia", map[string]any{"kind": "stop", "session_id": sid})
	if got := fromHuman(call(t, other, "check_messages", map[string]any{"run_id": runID})); len(got) != 0 {
		t.Fatalf("leaked: %v", got)
	}
	// An ended run takes no more messages.
	call(t, agent, "notify_end", map[string]any{"run_id": runID, "status": "success", "summary": "done"})
	if code, _ := send(t, srv, "tok-mia", map[string]any{"kind": "stop", "run_id": runID}); code != http.StatusConflict {
		t.Fatalf("ended run: %d", code)
	}
}
