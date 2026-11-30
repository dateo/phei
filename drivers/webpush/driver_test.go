package webpush

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/dateo/phei/pkg/driver"
)

func unb64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The example of RFC 8291, Appendix A.
func TestEncryptMatchesRFC8291(t *testing.T) {
	as, err := ecdh.P256().NewPrivateKey(unb64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := encryptWith([]byte("When I grow up, I want to be a watermelon"),
		unb64(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"),
		unb64(t, "BTBZMqHH6r4Tts7J_aSIgg"), as, unb64(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if g := base64.RawURLEncoding.EncodeToString(got); g != want {
		t.Fatalf("got  %s\nwant %s", g, want)
	}
}

// browser is a subscribed browser: it decrypts what it gets.
type browser struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newBrowser(t *testing.T) *browser {
	t.Helper()
	p, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return &browser{priv: p, auth: auth}
}

func (b *browser) p256dh() string {
	return base64.RawURLEncoding.EncodeToString(b.priv.PublicKey().Bytes())
}
func (b *browser) authKey() string { return base64.RawURLEncoding.EncodeToString(b.auth) }

// decrypt is the browser's side of RFC 8291.
func (b *browser) decrypt(t *testing.T, body []byte) []byte {
	t.Helper()
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if rs != recordSize || idlen != 65 {
		t.Fatalf("header: rs %d, idlen %d", rs, idlen)
	}
	asPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idlen])
	if err != nil {
		t.Fatal(err)
	}
	secret, err := b.priv.ECDH(asPub)
	if err != nil {
		t.Fatal(err)
	}
	info := append(append([]byte("WebPush: info\x00"), b.priv.PublicKey().Bytes()...), asPub.Bytes()...)
	ikm, _ := hkdf.Key(sha256.New, secret, b.auth, string(info), 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, body[21+idlen:], nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if plain[len(plain)-1] != 0x02 {
		t.Fatalf("last record delimiter %x", plain[len(plain)-1])
	}
	return plain[:len(plain)-1]
}

func TestEncryptRoundTrip(t *testing.T) {
	br := newBrowser(t)
	msg := []byte(`{"hello":"world"}`)
	body, err := encrypt(msg, br.priv.PublicKey().Bytes(), br.auth)
	if err != nil {
		t.Fatal(err)
	}
	if got := br.decrypt(t, body); string(got) != string(msg) {
		t.Fatalf("got %q", got)
	}
}

func TestKeysAreMadeOnceAndKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "vapid.pem")
	k1, created, err := LoadOrCreateKeys(path)
	if err != nil || !created {
		t.Fatalf("first start: created %v, %v", created, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v, %v", st.Mode(), err)
	}
	k2, created, err := LoadOrCreateKeys(path)
	if err != nil || created {
		t.Fatalf("second start: created %v, %v", created, err)
	}
	if k1.PublicKey() != k2.PublicKey() || len(unb64(t, k1.PublicKey())) != 65 {
		t.Fatalf("keys differ: %s %s", k1.PublicKey(), k2.PublicKey())
	}
	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreateKeys(path); err == nil {
		t.Fatal("a broken key file must not be replaced silently")
	}
}

// pushService is a fake push service for any number of browsers.
type pushService struct {
	t   *testing.T
	srv *httptest.Server
	pub *ecdsa.PublicKey

	mu       sync.Mutex
	browsers map[string]*browser // by path
	gone     map[string]bool
	got      map[string][]message
	headers  []http.Header
}

func newPushService(t *testing.T) *pushService {
	p := &pushService{t: t, browsers: map[string]*browser{}, gone: map[string]bool{}, got: map[string][]message{}}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(p.handle))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *pushService) handle(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.headers = append(p.headers, r.Header.Clone())
	if p.gone[r.URL.Path] {
		w.WriteHeader(http.StatusGone)
		return
	}
	br := p.browsers[r.URL.Path]
	if br == nil {
		http.NotFound(w, r)
		return
	}
	// The VAPID JWT: signed with the key the browser subscribed with, for
	// this origin.
	authz := r.Header.Get("Authorization")
	tok, k, ok := strings.Cut(strings.TrimPrefix(authz, "vapid t="), ", k=")
	if !ok || !strings.HasPrefix(authz, "vapid t=") {
		p.t.Errorf("authorization %q", authz)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if want, _ := p.pub.ECDH(); k != base64.RawURLEncoding.EncodeToString(want.Bytes()) {
		p.t.Errorf("k is not the key the browser subscribed with: %s", k)
	}
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(tok, claims, func(*jwt.Token) (any, error) { return p.pub, nil },
		jwt.WithValidMethods([]string{"ES256"}), jwt.WithAudience(p.srv.URL)); err != nil {
		p.t.Errorf("jwt: %v", err)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Header.Get("Content-Encoding") != "aes128gcm" || r.Header.Get("TTL") == "" {
		p.t.Errorf("headers %v", r.Header)
	}
	body, _ := io.ReadAll(r.Body)
	var m message
	if err := json.Unmarshal(br.decrypt(p.t, body), &m); err != nil {
		p.t.Errorf("payload: %v", err)
	}
	p.got[r.URL.Path] = append(p.got[r.URL.Path], m)
	w.WriteHeader(http.StatusCreated)
}

func (p *pushService) messages(path string) []message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]message(nil), p.got[path]...)
}

type memStore struct {
	mu   sync.Mutex
	subs map[string]Subscription
}

func (m *memStore) PutPushSubscription(s Subscription) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subs[s.ID] = s
	return nil
}

func (m *memStore) DeletePushSubscription(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.subs, id)
	return nil
}

func (m *memStore) LoadPushSubscriptions() (out []Subscription, _ error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.subs {
		out = append(out, s)
	}
	return out, nil
}

func newDriver(t *testing.T, ps *pushService, store Store) *Driver {
	t.Helper()
	d, err := New(Options{Dir: t.TempDir(), PublicURL: "https://phei.example.org", Store: store, Client: ps.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Configure(context.Background(), json.RawMessage(`{"ttl":"2h"}`)); err != nil {
		t.Fatal(err)
	}
	ps.pub = &d.keys.priv.PublicKey
	return d
}

func (p *pushService) subscribe(t *testing.T, d *Driver, user, path string) Subscription {
	t.Helper()
	br := newBrowser(t)
	p.mu.Lock()
	p.browsers[path] = br
	p.mu.Unlock()
	s, err := d.Subscribe(user, p.srv.URL+path, br.p256dh(), br.authKey(), "Firefox on Linux")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestQuestionReachesEveryBrowserWithButtons(t *testing.T) {
	ps := newPushService(t)
	store := &memStore{subs: map[string]Subscription{}}
	d := newDriver(t, ps, store)
	ps.subscribe(t, d, "alice", "/a1")
	ps.subscribe(t, d, "alice", "/a2")
	ps.subscribe(t, d, "bob", "/b1")

	ref, err := d.Deliver(context.Background(), driver.Delivery{
		Event: driver.EventAsk, QuestionID: "q_1", Kind: driver.KindConfirm, Text: "Deploy to prod?",
		Session:   driver.Session{ID: "s1", Agent: "claude", Principal: "alice"},
		AnswerURL: "https://phei.example.org/q/q_1?p=alice&e=1&s=sig", Urgency: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/a1", "/a2"} {
		ms := ps.messages(path)
		if len(ms) != 1 {
			t.Fatalf("%s got %d messages", path, len(ms))
		}
		m := ms[0]
		if m.Type != "ask" || m.Tag != "q_1" || m.Title != "claude asks" || m.Body != "Deploy to prod?" || !m.Urgent {
			t.Errorf("%s: %+v", path, m)
		}
		if m.URL != "/q/q_1?p=alice&e=1&s=sig" || m.Answer != "/api/link/q_1/answer?p=alice&e=1&s=sig" {
			t.Errorf("links: %q %q", m.URL, m.Answer)
		}
		if len(m.Actions) != 2 || string(m.Actions[0].Value) != "true" || string(m.Actions[1].Value) != "false" {
			t.Errorf("actions: %+v", m.Actions)
		}
	}
	if len(ps.messages("/b1")) != 0 {
		t.Error("bob got alice's question")
	}
	ps.mu.Lock()
	h := ps.headers[0]
	ps.mu.Unlock()
	if h.Get("Urgency") != "high" || h.Get("TTL") != "7200" || len(h.Get("Topic")) != 32 {
		t.Errorf("headers: urgency %q ttl %q topic %q", h.Get("Urgency"), h.Get("TTL"), h.Get("Topic"))
	}

	if err := d.Close(context.Background(), ref, driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "slack"}); err != nil {
		t.Fatal(err)
	}
	ms := ps.messages("/a1")
	if len(ms) != 2 || ms[1].Type != "close" || ms[1].Tag != "q_1" || ms[1].Body != "by alice via slack" {
		t.Fatalf("close: %+v", ms)
	}
}

func TestRunsAndOtherQuestions(t *testing.T) {
	ps := newPushService(t)
	d := newDriver(t, ps, nil)
	ps.subscribe(t, d, "alice", "/a1")
	sess := driver.Session{ID: "s1", Agent: "claude", Principal: "alice"}

	ref, err := d.Deliver(context.Background(), driver.Delivery{Event: driver.EventEnd, RunID: "r_1", Status: "failure", Title: "Build", Text: "tests failed", Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	// A run's notification is not replaced when the run is closed.
	if err := d.Close(context.Background(), ref, driver.Close{Outcome: driver.OutcomeEnded}); err != nil {
		t.Fatal(err)
	}
	// Free text has no buttons; a click opens the answer page.
	if _, err := d.Deliver(context.Background(), driver.Delivery{Event: driver.EventAsk, QuestionID: "q_2", Kind: driver.KindText, Text: "Name?",
		Session: sess, AnswerURL: "https://phei.example.org/q/q_2?s=x"}); err != nil {
		t.Fatal(err)
	}
	ms := ps.messages("/a1")
	if len(ms) != 2 {
		t.Fatalf("got %+v", ms)
	}
	if ms[0].Title != "claude failed" || ms[0].Body != "Build\ntests failed" || ms[0].Tag != "r_1" || ms[0].URL != "/" {
		t.Errorf("end: %+v", ms[0])
	}
	if ms[1].Actions != nil || ms[1].Answer != "" || ms[1].URL != "/q/q_2?s=x" {
		t.Errorf("text question: %+v", ms[1])
	}
}

func TestGoneBrowsersAreForgotten(t *testing.T) {
	ps := newPushService(t)
	store := &memStore{subs: map[string]Subscription{}}
	d := newDriver(t, ps, store)
	ps.subscribe(t, d, "alice", "/a1")
	gone := ps.subscribe(t, d, "alice", "/a2")
	ps.mu.Lock()
	ps.gone["/a2"] = true
	ps.mu.Unlock()

	n, err := d.Test(context.Background(), "alice")
	if err != nil || n != 1 {
		t.Fatalf("test push: %d, %v", n, err)
	}
	if subs := d.Subscriptions("alice"); len(subs) != 1 || subs[0].ID == gone.ID {
		t.Fatalf("subscriptions: %+v", subs)
	}
	if _, ok := store.subs[gone.ID]; ok {
		t.Fatal("still in the store")
	}

	// Subscriptions come back after a restart.
	d2, err := New(Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if len(d2.Subscriptions("alice")) != 1 {
		t.Fatal("not restored")
	}
}

func TestNoBrowserIsAnError(t *testing.T) {
	ps := newPushService(t)
	d := newDriver(t, ps, nil)
	_, err := d.Deliver(context.Background(), driver.Delivery{Event: driver.EventStart, RunID: "r", Session: driver.Session{Principal: "carol"}})
	if err == nil || !strings.Contains(err.Error(), "Settings") {
		t.Fatalf("err %v", err)
	}
}

func TestSubscribeChecksItsInput(t *testing.T) {
	ps := newPushService(t)
	d := newDriver(t, ps, nil)
	br := newBrowser(t)
	for name, c := range map[string][3]string{
		"http":     {"http://push.example/x", br.p256dh(), br.authKey()},
		"bad key":  {"https://push.example/x", "AAAA", br.authKey()},
		"bad auth": {"https://push.example/x", br.p256dh(), "AAAA"},
	} {
		if _, err := d.Subscribe("alice", c[0], c[1], c[2], ""); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Browsers send padded base64 sometimes.
	s, err := d.Subscribe("alice", "https://push.example/x", br.p256dh()+"=", br.authKey()+"==", "")
	if err != nil {
		t.Fatal(err)
	}
	// The same browser, now logged in as bob, is bob's.
	if _, err := d.Subscribe("bob", "https://push.example/x", br.p256dh(), br.authKey(), ""); err != nil {
		t.Fatal(err)
	}
	if len(d.Subscriptions("alice")) != 0 || len(d.Subscriptions("bob")) != 1 {
		t.Fatal("browser not moved to bob")
	}
	if err := d.Unsubscribe("alice", s.ID); err != ErrNotFound {
		t.Fatalf("alice removed bob's browser: %v", err)
	}
	if err := d.Unsubscribe("bob", s.ID); err != nil {
		t.Fatal(err)
	}
}

func TestLongTextIsShortenedToFit(t *testing.T) {
	m := message{Type: "ask", Tag: "q", Title: "t", Body: strings.Repeat("ä\"<", 3000)}
	b, err := fit(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxPlaintext {
		t.Fatalf("%d bytes", len(b))
	}
	var back message
	if err := json.Unmarshal(b, &back); err != nil || !strings.HasSuffix(back.Body, "…") {
		t.Fatalf("%v %q", err, back.Body)
	}
}

func TestConfigure(t *testing.T) {
	dir := t.TempDir()
	d, _ := New(Options{Dir: dir, PublicURL: "http://localhost:7777", Now: func() time.Time { return time.Unix(0, 0) }})
	if err := d.Configure(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if d.subject != "mailto:phei@localhost" || d.ttl != 24*time.Hour {
		t.Errorf("defaults: %q %v", d.subject, d.ttl)
	}
	if _, err := os.Stat(filepath.Join(dir, KeyFileName)); err != nil {
		t.Errorf("no key file: %v", err)
	}
	if err := d.Configure(context.Background(), json.RawMessage(`{"subject":"ops@example.org"}`)); err == nil {
		t.Error("a subject that is no URL was taken")
	}
}
