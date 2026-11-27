package microsoft

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

const (
	testTenant = "tenant-1"
	testAppID  = "app-1"
	testUser   = "11111111-2222-3333-4444-555555555555"
)

// call is one request the fake Microsoft received.
type call struct {
	Method, Path, Auth string
	Body               map[string]any
}

// fake plays Entra (tokens), Bot Framework (OpenID keys), the Bot
// Connector and Graph.
type fake struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu    sync.Mutex
	calls []call
}

func newFake(t *testing.T) *fake {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{t: t, key: key}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	f.mu.Lock()
	f.calls = append(f.calls, call{r.Method, r.URL.Path, r.Header.Get("Authorization"), m})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token"):
		_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
	case r.URL.Path == "/openid":
		_, _ = io.WriteString(w, `{"jwks_uri":"`+f.srv.URL+`/keys"}`)
	case r.URL.Path == "/keys":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "k1",
			"n":            base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()),
			"e":            base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes()),
			"endorsements": []string{"msteams", "outlook"},
		}}})
	case r.Method == http.MethodPost && r.URL.Path == "/teams/v3/conversations":
		_, _ = io.WriteString(w, `{"id":"a:conv-1"}`)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/activities"):
		_, _ = io.WriteString(w, `{"id":"act-1"}`)
	case r.Method == http.MethodPut:
		_, _ = io.WriteString(w, `{"id":"act-1"}`)
	case strings.HasSuffix(r.URL.Path, "/sendMail"):
		w.WriteHeader(http.StatusAccepted)
	default:
		http.NotFound(w, r)
	}
}

// requests returns the calls to paths containing part.
func (f *fake) requests(method, part string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Method == method && strings.Contains(c.Path, part) {
			out = append(out, c)
		}
	}
	return out
}

// exact returns the calls to exactly path.
func (f *fake) exact(method, path string) []call {
	var out []call
	for _, c := range f.requests(method, path) {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fake) config(outlook bool) json.RawMessage {
	c := map[string]any{
		"tenant_id": testTenant, "app_id": testAppID, "app_secret": "s3cret",
		"login_url": f.srv.URL, "openid_url": f.srv.URL + "/openid",
		"service_url": f.srv.URL + "/teams/", "graph_url": f.srv.URL + "/graph/v1.0",
	}
	if outlook {
		c["outlook"] = map[string]any{"sender": "phei@example.com", "originator_id": "orig-1"}
	}
	b, _ := json.Marshal(c)
	return b
}

func (f *fake) driver(outlook bool) *Driver {
	f.t.Helper()
	d := &Driver{HTTP: f.srv.Client()}
	if err := d.Configure(context.Background(), f.config(outlook)); err != nil {
		f.t.Fatal(err)
	}
	return d
}

// token signs what the Bot Connector would put on an activity.
func (f *fake) token(mut func(jwt.MapClaims)) string {
	claims := jwt.MapClaims{
		"iss": "https://api.botframework.com", "aud": testAppID,
		"exp": time.Now().Add(time.Hour).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(),
		"serviceurl": f.srv.URL + "/teams/",
	}
	if mut != nil {
		mut(claims)
	}
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	t.Header["kid"] = "k1"
	s, err := t.SignedString(f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// invoke is a card click as the Bot Connector sends it.
func (f *fake) invoke(channel string, verb string, data map[string]any) activity {
	v, _ := json.Marshal(map[string]any{"action": map[string]any{"type": "Action.Execute", "verb": verb, "data": data}, "trigger": "manual"})
	return activity{
		Type: "invoke", Name: "adaptiveCard/action", ChannelID: channel, ServiceURL: f.srv.URL + "/teams/",
		From:         &account{ID: "29:abc", AADObjectID: testUser},
		Conversation: &conversation{ID: "a:conv-1", ConversationType: "personal", TenantID: testTenant},
		Value:        v,
	}
}

func (f *fake) inbound(a activity, token string) driver.InboundRequest {
	b, _ := json.Marshal(a)
	h := map[string]string{"Content-Type": "application/json"}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return driver.InboundRequest{Method: http.MethodPost, Path: "/messages", Header: h, Body: b, Channel: ChannelTeams}
}

// invokeResult decodes an invoke response body.
func invokeResult(t *testing.T, resp driver.InboundResponse) (typ string, value any) {
	t.Helper()
	var out struct {
		StatusCode int    `json:"statusCode"`
		Type       string `json:"type"`
		Value      any    `json:"value"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatalf("invoke body %q: %v", resp.Body, err)
	}
	return out.Type, out.Value
}

// cardText flattens a card's texts for assertions.
func cardText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
