package web

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/drivers"
	"github.com/dateo/phei/internal/mcpserver"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/internal/tokens"
	"github.com/dateo/phei/pkg/driver"
)

// idp is a fake OpenID provider. The test plays the user: it registers what
// the provider would know after a login (code → email, nonce, PKCE
// challenge) and then calls phei's callback itself.
type idp struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu    sync.Mutex
	codes map[string]grant
}

type grant struct {
	email, nonce, challenge string
	verified                *bool
}

func newIDP(t *testing.T) *idp {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	p := &idp{t: t, key: key, codes: map[string]grant{}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *idp) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token",
			"jwks_uri": p.srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/keys":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(p.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.key.E)).Bytes()),
		}}})
	case "/token":
		_ = r.ParseForm()
		p.mu.Lock()
		g, ok := p.codes[r.Form.Get("code")]
		delete(p.codes, r.Form.Get("code"))
		p.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		claims := jwt.MapClaims{"iss": p.srv.URL, "aud": "phei", "sub": "sub-" + g.email, "email": g.email,
			"nonce": g.nonce, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
		if g.verified != nil {
			claims["email_verified"] = *g.verified
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		signed, _ := tok.SignedString(p.key)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": signed})
	default:
		http.NotFound(w, r)
	}
}

type authEnv struct {
	t   *testing.T
	srv *httptest.Server
	idp *idp
	tok *tokens.Manager
	cfg *config.Config
}

func startAuth(t *testing.T) *authEnv {
	t.Helper()
	p := newIDP(t)
	cfg := &config.Config{
		Secret:   "test",
		Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		OIDC:     &config.OIDC{Issuer: p.srv.URL, ClientID: "phei", ClientSecret: "x", Scopes: []string{"openid", "email"}, Claim: "email", Name: "Example SSO"},
		Users: []config.User{
			{ID: "alice", OIDC: "alice@example.com", TokenSHA256: []string{hash("tok-alice")}, Routes: []config.Route{{Driver: "inbox"}}},
			{ID: "bob", TokenSHA256: []string{hash("tok-bob")}, Routes: []config.Route{{Driver: "inbox"}}},
		},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tok, _ := tokens.New(nil, log)
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := New(cfg, host, tok, log)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	_ = host.Register(context.Background(), drivers.Inbox{})
	m := mcpserver.New(b, "test", "", nil).MCP()
	srv := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return m }))
	t.Cleanup(srv.Close)
	cfg.PublicURL = srv.URL
	ws.oidc.redirect = srv.URL + "/auth/callback"
	return &authEnv{t: t, srv: srv, idp: p, tok: tok, cfg: cfg}
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// login runs an OIDC login as email and returns phei's callback response.
// tamper may change the callback query or the grant first.
func (e *authEnv) login(email string, tamper func(q url.Values, g *grant)) *http.Response {
	e.t.Helper()
	resp, err := noRedirect.Get(e.srv.URL + "/auth/login?next=/%23tokens")
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	aq := loc.Query()
	if resp.StatusCode != http.StatusFound || aq.Get("code_challenge_method") != "S256" || aq.Get("nonce") == "" || aq.Get("redirect_uri") != e.srv.URL+"/auth/callback" {
		e.t.Fatalf("login start: %d %s", resp.StatusCode, loc)
	}
	g := grant{email: email, nonce: aq.Get("nonce"), challenge: aq.Get("code_challenge")}
	cq := url.Values{"code": {"code-1"}, "state": {aq.Get("state")}}
	if tamper != nil {
		tamper(cq, &g)
	}
	e.idp.mu.Lock()
	e.idp.codes["code-1"] = g
	e.idp.mu.Unlock()
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/auth/callback?"+cq.Encode(), nil)
	for _, c := range resp.Cookies() {
		req.AddCookie(c)
	}
	out, err := noRedirect.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func session(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == cookieName && c.Value != "" {
			return c
		}
	}
	return nil
}

func (e *authEnv) call(method, path string, auth func(*http.Request), body any) (int, map[string]any, []any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if auth != nil {
		auth(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var obj map[string]any
	var arr []any
	if json.Unmarshal(raw, &obj) != nil {
		_ = json.Unmarshal(raw, &arr)
	}
	return resp.StatusCode, obj, arr
}

func withCookie(c *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(c) } }
func withBearer(t string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+t) }
}

func TestOIDCLogin(t *testing.T) {
	e := startAuth(t)
	if code, opts, _ := e.call("GET", "/api/auth", nil, nil); code != 200 || opts["oidc"].(map[string]any)["name"] != "Example SSO" {
		t.Fatalf("auth options: %v", opts)
	}

	resp := e.login("alice@example.com", nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	c := session(resp)
	if resp.StatusCode != 200 || c == nil || !strings.Contains(string(body), `url=/#tokens`) || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("callback: %d %v %s", resp.StatusCode, c, body)
	}
	if code, me, _ := e.call("GET", "/api/me", withCookie(c), nil); code != 200 || me["id"] != "alice" {
		t.Fatalf("me: %d %v", code, me)
	}

	refused := map[string]struct {
		email  string
		tamper func(q url.Values, g *grant)
		code   int
	}{
		"not a phei user":  {"mallory@example.com", nil, http.StatusForbidden},
		"forged state":     {"alice@example.com", func(q url.Values, g *grant) { q.Set("state", "x") }, http.StatusBadRequest},
		"replayed nonce":   {"alice@example.com", func(q url.Values, g *grant) { g.nonce = "other" }, http.StatusUnauthorized},
		"stolen code":      {"alice@example.com", func(q url.Values, g *grant) { g.challenge = "not-ours" }, http.StatusBadGateway},
		"unverified email": {"alice@example.com", func(q url.Values, g *grant) { f := false; g.verified = &f }, http.StatusForbidden},
		"provider says no": {"alice@example.com", func(q url.Values, g *grant) { q.Set("error", "access_denied") }, http.StatusUnauthorized},
	}
	for name, c := range refused {
		resp := e.login(c.email, c.tamper)
		resp.Body.Close()
		if resp.StatusCode != c.code || session(resp) != nil {
			t.Errorf("%s: status %d (want %d), session %v", name, resp.StatusCode, c.code, session(resp))
		}
	}

	// A callback without the login cookie is refused too.
	resp, _ = noRedirect.Get(e.srv.URL + "/auth/callback?code=x&state=y")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback without state cookie: %d", resp.StatusCode)
	}
	if got := safeNext("//evil.example.com"); got != "/" {
		t.Fatalf("open redirect: %s", got)
	}
}

func TestOIDCRequireVerifiedEmail(t *testing.T) {
	e := startAuth(t)
	verified := func(v *bool) func(url.Values, *grant) { return func(_ url.Values, g *grant) { g.verified = v } }
	yes, no := true, false
	// By default a token without email_verified logs in (Entra ID).
	resp := e.login("alice@example.com", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("default, no claim: %d", resp.StatusCode)
	}
	e.cfg.OIDC.RequireVerifiedEmail = true
	for name, c := range map[string]struct {
		v    *bool
		code int
	}{"no claim": {nil, http.StatusForbidden}, "unverified": {&no, http.StatusForbidden}, "verified": {&yes, http.StatusOK}} {
		resp := e.login("alice@example.com", verified(c.v))
		resp.Body.Close()
		if resp.StatusCode != c.code {
			t.Errorf("required, %s: %d (want %d)", name, resp.StatusCode, c.code)
		}
	}
}

func TestUserTokens(t *testing.T) {
	e := startAuth(t)
	alice := session(e.login("alice@example.com", nil))

	code, created, _ := e.call("POST", "/api/tokens", withCookie(alice), map[string]any{"name": "laptop", "days": 90})
	secret, _ := created["token"].(string)
	if code != 200 || !strings.HasPrefix(secret, "phei_") || created["url"] != e.srv.URL {
		t.Fatalf("create: %d %v", code, created)
	}
	info := created["info"].(map[string]any)
	if _, leaked := info["hash"]; leaked || info["expires"] == nil {
		t.Fatalf("token info: %v", info)
	}

	// The token works for the API and for MCP.
	if code, me, _ := e.call("GET", "/api/me", withBearer(secret), nil); code != 200 || me["id"] != "alice" {
		t.Fatalf("api with the new token: %d %v", code, me)
	}
	cs := connect(t, e.srv.URL, secret, "claude-code")
	if got := call(t, cs, "notify_start", map[string]any{"title": "works"}); got["status"] != "active" {
		t.Fatalf("mcp with the new token: %v", got)
	}

	_, _, list := e.call("GET", "/api/tokens", withCookie(alice), nil)
	if len(list) != 1 || list[0].(map[string]any)["lastUsed"] == nil {
		t.Fatalf("list: %v", list)
	}
	if _, _, bobs := e.call("GET", "/api/tokens", withBearer("tok-bob"), nil); len(bobs) != 0 {
		t.Fatalf("bob sees %v", bobs)
	}
	id := info["id"].(string)
	if code, _, _ := e.call("DELETE", "/api/tokens/"+id, withBearer("tok-bob"), nil); code != http.StatusNotFound {
		t.Fatalf("bob revoking alice's token: %d", code)
	}
	if code, _, _ := e.call("DELETE", "/api/tokens/"+id, withCookie(alice), nil); code != http.StatusNoContent {
		t.Fatalf("revoke: %d", code)
	}
	if code, out, _ := e.call("GET", "/api/me", withBearer(secret), nil); code != http.StatusUnauthorized || out["error"] != "unknown token" {
		t.Fatalf("revoked token: %d %v", code, out)
	}
	if code, _, _ := e.call("POST", "/api/tokens", withCookie(alice), map[string]any{"name": ""}); code != http.StatusUnprocessableEntity {
		t.Fatalf("nameless token: %d", code)
	}
}
