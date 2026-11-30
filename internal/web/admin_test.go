package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/tokens"
)

// TestAdminToken: the user's admin token (admin_sha256, the stack's broker)
// and a browser login may change teams; an agent's token may not.
func TestAdminToken(t *testing.T) {
	srv, ws := start(t)
	ws.cfg.Users[0].AdminSHA256 = []string{hash("tok-admin")}

	req := func(token string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return r
	}
	if !ws.isAdmin(req("tok-admin")) || ws.isAdmin(req("tok-alice")) || ws.isAdmin(req("")) {
		t.Fatal("admin by token")
	}
	if code, _ := api(t, http.MethodGet, srv.URL+"/api/me", "tok-admin", nil); code != http.StatusOK {
		t.Fatalf("the admin token alone does not authenticate: %d", code)
	}
	// A browser login is the user at the inbox.
	cookie := login(t, srv.URL, "tok-alice")
	r := req("")
	r.AddCookie(cookie)
	if !ws.isAdmin(r) {
		t.Fatal("a browser login is not admin")
	}
	// Changing a team's leader needs admin.
	if code, _ := api(t, http.MethodPost, srv.URL+"/api/teams/shop/leader", "tok-alice", map[string]any{"session_id": "x"}); code != http.StatusForbidden {
		t.Fatalf("agent token set a leader: %d", code)
	}
}

// TestNoAdminTokensMeansEveryTokenIsAdmin: a user without admin_sha256 keeps
// today's behaviour (e.g. phei team lead with their token).
func TestNoAdminTokensMeansEveryTokenIsAdmin(t *testing.T) {
	_, ws := start(t)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer tok-bob")
	if !ws.isAdmin(r) {
		t.Fatal("bob has no admin tokens configured, so his token is the user's")
	}
}

// login signs in to the web inbox with a token and returns the session cookie.
func login(t *testing.T, base, token string) *http.Cookie {
	t.Helper()
	resp, err := http.Post(base+"/api/login", "application/json", strings.NewReader(`{"token":"`+token+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Value != "" {
			return c
		}
	}
	t.Fatalf("no session cookie (%d)", resp.StatusCode)
	return nil
}

// I4: without admin_sha256, tokens the user made in the inbox are theirs too.
func TestSelfMadeTokensWithoutAdminTokens(t *testing.T) {
	cfg := &config.Config{Secret: "test", Users: []config.User{{ID: "bob", TokenSHA256: []string{hash("tok-bob")}}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tok, _ := tokens.New(nil, log)
	secret, _, err := tok.Create("bob", "laptop", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ws := New(cfg, nil, tok, log)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	if !ws.isAdmin(r) {
		t.Fatal("bob's self-made token lost the leader switch")
	}
}
