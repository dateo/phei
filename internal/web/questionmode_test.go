package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/settings"
	"gitlab.autonubil.net/czeumer/phei/internal/usage"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// startModes runs phei as `phei serve` wires it: per-user settings, and an
// MCP server per question mode picked by the token's user.
func startModes(t *testing.T) (*httptest.Server, *settings.Manager, *broker.Broker) {
	t.Helper()
	var users []config.User
	for _, u := range []string{"mia", "pia", "lia", "dia"} {
		users = append(users, config.User{ID: u, TokenSHA256: []string{hash("tok-" + u)}, Routes: []config.Route{{Driver: "inbox"}}})
	}
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond}, Users: users}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	set, _ := settings.New(nil)
	for user, mode := range map[string]string{"mia": settings.ModeMirror, "pia": settings.ModePhei, "lia": settings.ModeLocal} {
		if _, err := set.SetQuestionMode(user, mode); err != nil {
			t.Fatal(err)
		}
	}
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := New(cfg, host, nil, log)
	ws.SetSettings(set)
	use, _ := usage.New(nil)
	ws.SetUsage(use)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	_ = host.Register(context.Background(), drivers.Inbox{})
	m := mcpserver.New(b, "test", "", func(u string) string { return set.Get(u).QuestionMode })
	m.SetUsage(use)
	srv := httptest.NewServer(ws.Handler(m.HTTPFactory()))
	t.Cleanup(srv.Close)
	return srv, set, b
}

func TestInstructionsFollowTheUsersQuestionMode(t *testing.T) {
	srv, set, _ := startModes(t)
	mirror := "mirror every such question: first call ask_user with wait_seconds 0"
	phei := "Ask the human only through ask_user"
	local := "use phei for notify_* reports\n  only"
	cases := map[string]struct{ want, not1, not2 string }{
		"mia": {mirror, phei, local},
		"pia": {phei, mirror, local},
		"lia": {local, mirror, phei},
		"dia": {mirror, phei, local}, // no setting: the default
	}
	for user, c := range cases {
		cs := connect(t, srv.URL, "tok-"+user, "client")
		got := cs.InitializeResult().Instructions
		if !strings.Contains(got, "phei reaches the human you work for") {
			t.Errorf("%s: shared paragraphs missing:\n%s", user, got)
		}
		if !strings.Contains(got, c.want) || strings.Contains(got, c.not1) || strings.Contains(got, c.not2) {
			t.Errorf("%s: wrong mode paragraph:\n%s", user, got)
		}
	}

	// A change applies to sessions started after it.
	before := connect(t, srv.URL, "tok-dia", "client")
	if _, err := set.SetQuestionMode("dia", settings.ModePhei); err != nil {
		t.Fatal(err)
	}
	after := connect(t, srv.URL, "tok-dia", "client")
	if !strings.Contains(after.InitializeResult().Instructions, phei) || !strings.Contains(before.InitializeResult().Instructions, mirror) {
		t.Fatal("a new mode did not reach the new session, or reached the old one")
	}
	// The running session keeps working.
	if got := call(t, before, "notify_start", map[string]any{"title": "still here"}); got["status"] != "active" {
		t.Fatalf("old session: %v", got)
	}
}

func TestMirroring(t *testing.T) {
	srv, _, b := startModes(t)
	cs := connect(t, srv.URL, "tok-mia", "client")

	// ask_user with wait_seconds 0 returns at once, pending.
	start := time.Now()
	q := call(t, cs, "ask_user", map[string]any{"prompt": "Deploy?", "kind": "confirm", "wait_seconds": 0})
	if q["status"] != "pending" || q["question_id"] == "" || time.Since(start) > 2*time.Second {
		t.Fatalf("ask_user wait 0: %v after %s", q, time.Since(start))
	}
	// The local answer won: the phei copy is withdrawn.
	got := call(t, cs, "cancel_question", map[string]any{"question_id": q["question_id"]})
	if got["status"] != "cancelled" {
		t.Fatalf("cancel: %v", got)
	}
	if qs, _ := b.Inbox("mia"); len(qs) != 0 {
		t.Fatalf("withdrawn question still open: %+v", qs)
	}

	// phei's answer won: cancelling reports it instead of failing.
	q = call(t, cs, "ask_user", map[string]any{"prompt": "Roll back?", "kind": "confirm", "wait_seconds": 0})
	if _, err := b.Answer(context.Background(), q["question_id"].(string), "mia", "inbox", json.RawMessage("true")); err != nil {
		t.Fatal(err)
	}
	got = call(t, cs, "cancel_question", map[string]any{"question_id": q["question_id"]})
	if got["status"] != "answered" || got["answer"] != true || got["via"] != "inbox" {
		t.Fatalf("cancel after a phei answer: %v", got)
	}
}

func TestSettingsAPI(t *testing.T) {
	srv, _, _ := startModes(t)
	do := func(method, path, token, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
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
	if code, me := do("GET", "/api/me", "tok-dia", ""); code != 200 || me["question_mode"] != "mirror" {
		t.Fatalf("default: %d %v", code, me)
	}
	if code, out := do("PUT", "/api/settings", "tok-dia", `{"question_mode":"local"}`); code != 200 || out["question_mode"] != "local" {
		t.Fatalf("set: %d %v", code, out)
	}
	if _, me := do("GET", "/api/me", "tok-dia", ""); me["question_mode"] != "local" {
		t.Fatalf("after set: %v", me)
	}
	if code, _ := do("PUT", "/api/settings", "tok-dia", `{"question_mode":"sometimes"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid mode: %d", code)
	}
	// One user's choice is theirs alone.
	if _, me := do("GET", "/api/me", "tok-pia", ""); me["question_mode"] != "phei" {
		t.Fatalf("pia: %v", me)
	}
}
