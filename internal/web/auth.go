package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/tokens"
)

// authOptions tells the login page how one can log in.
func (s *Server) authOptions(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{"token": true, "oidc": nil}
	if s.oidc != nil {
		out["oidc"] = map[string]string{"name": s.oidc.cfg.Name}
	}
	writeJSON(w, out)
}

// oidcLogin is the OpenID Connect login. The provider is discovered on the
// first login, so phei starts even while the identity provider is down.
type oidcLogin struct {
	cfg      *config.OIDC
	redirect string

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
}

func (o *oidcLogin) setup(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider != nil {
		return nil
	}
	p, err := oidc.NewProvider(ctx, o.cfg.Issuer)
	if err != nil {
		return err
	}
	o.provider = p
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID})
	o.oauth = oauth2.Config{
		ClientID: o.cfg.ClientID, ClientSecret: o.cfg.ClientSecret,
		Endpoint: p.Endpoint(), RedirectURL: o.redirect, Scopes: o.cfg.Scopes,
	}
	return nil
}

// loginState travels in a short-lived signed cookie from the start of a
// login to its callback.
type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"x"`
	Expires  int64  `json:"e"`
}

const stateCookie = "phei_login"

func random() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// oidcStart sends the browser to the identity provider.
func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	if err := s.oidc.setup(r.Context()); err != nil {
		s.log.Error("oidc discovery failed", "issuer", s.oidc.cfg.Issuer, "err", err)
		authPage(w, http.StatusBadGateway, "The login service cannot be reached right now. Try again in a moment.")
		return
	}
	st := loginState{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(),
		Next: safeNext(r.URL.Query().Get("next")), Expires: time.Now().Add(10 * time.Minute).Unix()}
	b, _ := json.Marshal(st)
	val := base64.RawURLEncoding.EncodeToString(b)
	// Lax, not Strict: the callback is a navigation from the provider's site.
	http.SetCookie(w, &http.Cookie{
		Name: stateCookie, Value: val + "." + s.sign("l", val), Path: "/auth/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure(), MaxAge: 600,
	})
	url := s.oidc.oauth.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier))
	http.Redirect(w, r, url, http.StatusFound)
}

// safeNext keeps a post-login target on this site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return "/"
	}
	return next
}

// oidcCallback finishes a login: checks state, exchanges the code (with the
// PKCE verifier), verifies the ID token and its nonce, and maps the
// configured claim to a phei user.
func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: "", Path: "/auth/", MaxAge: -1})
	st, err := s.readLoginState(r)
	if err != nil {
		s.log.Info("oidc login refused", "err", err)
		authPage(w, http.StatusBadRequest, "This login took too long or did not start here. Please log in again.")
		return
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		authPage(w, http.StatusUnauthorized, "The login service said: "+e+" "+q.Get("error_description"))
		return
	}
	if q.Get("state") != st.State {
		authPage(w, http.StatusBadRequest, "This login does not match the one started here. Please log in again.")
		return
	}
	if err := s.oidc.setup(r.Context()); err != nil {
		authPage(w, http.StatusBadGateway, "The login service cannot be reached right now.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tok, err := s.oidc.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		s.log.Warn("oidc code exchange failed", "err", err)
		authPage(w, http.StatusBadGateway, "The login could not be completed. Please try again.")
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := s.oidc.verifier.Verify(ctx, raw)
	if err != nil {
		s.log.Warn("oidc id token refused", "err", err)
		authPage(w, http.StatusUnauthorized, "The login could not be verified.")
		return
	}
	if idt.Nonce != st.Nonce {
		authPage(w, http.StatusUnauthorized, "The login could not be verified.")
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		authPage(w, http.StatusUnauthorized, "The login could not be verified.")
		return
	}
	claim := s.oidc.cfg.Claim
	value, _ := claims[claim].(string)
	if v, ok := claims["email_verified"].(bool); claim == "email" && (ok && !v || !ok && s.oidc.cfg.RequireVerifiedEmail) {
		value = ""
	}
	u := s.cfg.UserByOIDC(value)
	if value == "" || u == nil {
		s.log.Info("oidc login of no phei user", "claim", claim, "value", value)
		authPage(w, http.StatusForbidden, fmt.Sprintf("You logged in as %q, who is not a phei user here. Ask whoever runs phei to add you.", value))
		return
	}
	s.setSession(w, u.ID)
	s.log.Info("oidc login", "user", u.ID)
	// Not a redirect: a Strict session cookie is not sent on a redirect
	// chain that began at the provider, so continue with a same-site page.
	next := html.EscapeString(st.Next)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>phei</title><a href="%s">Continue</a>`, next, next)
}

func (s *Server) readLoginState(r *http.Request) (loginState, error) {
	c, err := r.Cookie(stateCookie)
	if err != nil {
		return loginState{}, errors.New("no login state")
	}
	val, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(s.sign("l", val))) {
		return loginState{}, errors.New("login state not signed by us")
	}
	b, err := base64.RawURLEncoding.DecodeString(val)
	if err != nil {
		return loginState{}, err
	}
	var st loginState
	if err := json.Unmarshal(b, &st); err != nil {
		return loginState{}, err
	}
	if time.Now().Unix() > st.Expires {
		return loginState{}, errors.New("login state expired")
	}
	return st, nil
}

func authPage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>phei</title>`+
		`<body style="font:15px system-ui,sans-serif;max-width:560px;margin:40px auto;padding:0 16px"><h1 style="font-size:20px">phei</h1><p>%s</p><p><a href="/">Back to phei</a></p>`,
		html.EscapeString(msg))
}

// tokenView is a token as its owner sees it: never the hash.
type tokenView struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Prefix   string     `json:"prefix"`
	Created  time.Time  `json:"created"`
	Expires  *time.Time `json:"expires,omitempty"`
	LastUsed *time.Time `json:"lastUsed,omitempty"`
}

func viewOf(t tokens.Token) tokenView {
	return tokenView{ID: t.ID, Name: t.Name, Prefix: t.Prefix, Created: t.Created, Expires: t.Expires, LastUsed: t.LastUsed}
}

func (s *Server) listTokens(w http.ResponseWriter, _ *http.Request, p string) {
	out := []tokenView{}
	if s.tokens != nil {
		for _, t := range s.tokens.List(p) {
			out = append(out, viewOf(t))
		}
	}
	writeJSON(w, out)
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, p string) {
	if s.tokens == nil {
		writeErr(w, http.StatusNotImplemented, "tokens are not available on this server")
		return
	}
	var in struct {
		Name string `json:"name"`
		Days int    `json:"days"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"name\": ..., \"days\": ...}")
		return
	}
	if in.Days < 0 || in.Days > 3650 {
		writeErr(w, http.StatusUnprocessableEntity, "days must be between 0 (no expiry) and 3650")
		return
	}
	secret, t, err := s.tokens.Create(p, in.Name, time.Duration(in.Days)*24*time.Hour)
	if errors.Is(err, tokens.ErrInvalid) {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		s.log.Error("token not created", "user", p, "err", err)
		writeErr(w, http.StatusInternalServerError, "the token could not be saved")
		return
	}
	s.log.Info("token created", "user", p, "token", t.ID, "name", t.Name)
	writeJSON(w, map[string]any{"token": secret, "info": viewOf(t), "url": s.cfg.PublicURL})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request, p string) {
	if s.tokens == nil {
		writeErr(w, http.StatusNotFound, "no such token")
		return
	}
	id := r.PathValue("id")
	if err := s.tokens.Revoke(p, id); err != nil {
		if errors.Is(err, tokens.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "no such token")
			return
		}
		writeErr(w, http.StatusInternalServerError, "the token could not be revoked")
		return
	}
	s.log.Info("token revoked", "user", p, "token", id)
	w.WriteHeader(http.StatusNoContent)
}
