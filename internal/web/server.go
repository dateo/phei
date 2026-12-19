// Package web is phei's HTTP side: the MCP endpoint, the web inbox and its
// API (which the TUI uses too), signed answer links, and /inbound/<driver>/
// for channel callbacks (Teams, WhatsApp, ...), handed to the driver.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dateo/phei/drivers/webpush"
	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/internal/hooks"
	"github.com/dateo/phei/internal/plugins"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/teams"
	"github.com/dateo/phei/internal/tokens"
	"github.com/dateo/phei/internal/usage"
	"github.com/dateo/phei/pkg/driver"
)

//go:embed static
var static embed.FS

const cookieName = "phei"

// Server is the HTTP server.
type Server struct {
	cfg      *config.Config
	b        *broker.Broker
	host     *plugins.Host
	tokens   *tokens.Manager
	settings *settings.Manager // nil: everyone has the defaults
	usage    *usage.Manager    // nil: no usage reports
	ccHooks  *hooks.ClaudeCode // nil: no agent hooks
	cxHooks  *hooks.ClaudeCode // nil: no Codex hooks
	teams    *teams.Manager    // nil: no agent teams
	push     *webpush.Driver   // nil: no browser push notifications
	log      *slog.Logger
	secret   []byte
	oidc     *oidcLogin // nil without oidc in the config
	// mcpWrap wraps the MCP handler inside the token check (session revival).
	mcpWrap func(http.Handler) http.Handler
}

// New returns a server. The secret comes from the config, or is random.
// tok holds the tokens users make themselves.
func New(cfg *config.Config, host *plugins.Host, tok *tokens.Manager, log *slog.Logger) *Server {
	secret := []byte(cfg.Secret)
	if len(secret) == 0 {
		secret = make([]byte, 32)
		_, _ = rand.Read(secret)
		log.Warn("no secret configured: answer links and logins end with this process")
	}
	s := &Server{cfg: cfg, host: host, tokens: tok, log: log, secret: secret}
	if cfg.OIDC != nil {
		s.oidc = &oidcLogin{cfg: cfg.OIDC, redirect: cfg.PublicURL + "/auth/callback"}
	}
	return s
}

// SetMCPWrap wraps the streamable HTTP handler, inside the token check.
func (s *Server) SetMCPWrap(f func(http.Handler) http.Handler) { s.mcpWrap = f }

// SetUsage wires usage reports.
func (s *Server) SetUsage(m *usage.Manager) { s.usage = m }

// SetHooks wires Claude Code's hooks.
func (s *Server) SetHooks(h *hooks.ClaudeCode) { s.ccHooks = h }

// SetCodexHooks wires Codex's hooks.
func (s *Server) SetCodexHooks(h *hooks.ClaudeCode) { s.cxHooks = h }

// SetSettings wires the users' settings.
func (s *Server) SetSettings(m *settings.Manager) { s.settings = m }

// SetBroker wires the broker (it needs Link, so it is built after the server).
func (s *Server) SetBroker(b *broker.Broker) { s.b = b }

// Handler serves everything; mcpServer is the MCP front-end.
func (s *Server) Handler(mcpServer func(*http.Request) *mcp.Server) http.Handler {
	mux := http.NewServeMux()

	streamable := mcp.NewStreamableHTTPHandler(mcpServer, &mcp.StreamableHTTPOptions{SessionTimeout: 30 * time.Minute})
	var mcpHandler http.Handler = streamable
	if s.mcpWrap != nil {
		mcpHandler = s.mcpWrap(streamable)
	}
	mux.Handle("/mcp", auth.RequireBearerToken(s.verifyToken, nil)(bindMCPSessions(mcpHandler)))

	mux.HandleFunc("GET /api/auth", s.authOptions)
	mux.HandleFunc("GET /auth/login", s.oidcStart)
	mux.HandleFunc("GET /auth/callback", s.oidcCallback)
	// What only the user does (not their agents) needs a human credential:
	// see human.
	mux.HandleFunc("GET /api/tokens", s.human(s.listTokens))
	mux.HandleFunc("POST /api/tokens", s.human(s.createToken))
	mux.HandleFunc("DELETE /api/tokens/{id}", s.human(s.revokeToken))
	mux.HandleFunc("PUT /api/settings", s.human(s.putSettings))
	mux.HandleFunc("POST /api/usage", s.authed(s.reportUsage))
	mux.HandleFunc("GET /api/usage", s.authed(s.usageSummary))
	mux.HandleFunc("POST /api/hooks/claude-code", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		s.agentHook(w, r, p, s.ccHooks, "claude code hook")
	}))
	mux.HandleFunc("POST /api/hooks/codex", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		s.agentHook(w, r, p, s.cxHooks, "codex hook")
	}))
	s.teamRoutes(mux)
	s.pushRoutes(mux)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /api/me", s.authed(s.me))
	mux.HandleFunc("GET /api/inbox", s.human(s.inbox))
	mux.HandleFunc("GET /api/events", s.human(s.events))
	mux.HandleFunc("GET /api/sessions", s.authed(s.sessions))
	mux.HandleFunc("GET /api/drivers", s.authed(s.drivers))
	mux.HandleFunc("POST /api/questions/{id}/answer", s.human(s.answer))
	mux.HandleFunc("GET /api/questions/{id}", s.human(s.question))
	mux.HandleFunc("DELETE /api/questions/{id}", s.admin(s.withdrawQuestion))
	mux.HandleFunc("POST /api/sessions/{session}/questions", s.admin(s.askForSession))
	mux.HandleFunc("POST /api/messages", s.human(s.sendMessage))
	mux.HandleFunc("POST /api/reports", s.admin(s.report))
	mux.HandleFunc("GET /api/link/{id}", s.linkQuestion)
	mux.HandleFunc("POST /api/link/{id}/answer", s.linkAnswer)
	// Channels call back with GET (verification handshakes) and POST.
	mux.HandleFunc("GET /inbound/{driver}/{rest...}", s.inbound)
	mux.HandleFunc("POST /inbound/{driver}/{rest...}", s.inbound)

	// One page serves the inbox and answer links.
	sub, _ := fs.Sub(static, "static")
	index := func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, sub, "index.html") }
	mux.HandleFunc("GET /{$}", index)
	mux.HandleFunc("GET /q/{id}", index)
	// The dateo tokens and IBM Plex (from @dateo/tokens, scripts/dateo-tokens.sh).
	dateo, _ := fs.Sub(sub, "dateo")
	mux.Handle("GET /dateo/", http.StripPrefix("/dateo/", http.FileServerFS(dateo)))
	return securityHeaders(mux)
}

// pageCSP lets the page run only its own scripts: the inline ones of
// index.html, by hash, and files of this server. Agents put text into the
// page, so a script that slipped through escaping still does not run.
var pageCSP = func() string {
	page, _ := static.ReadFile("static/index.html")
	hashes := ""
	for _, m := range regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllSubmatch(page, -1) {
		sum := sha256.Sum256(m[1])
		hashes += " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	return "default-src 'self'; script-src 'self'" + hashes + "; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
		"form-action 'self'; frame-ancestors 'none'"
}()

// securityHeaders sets what every response of phei carries: no framing
// (answer links could be clicked through another site), no sniffing, and no
// referrer (an answer link's signature is in its URL).
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pageCSP)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// userByToken returns the user a bearer token belongs to: one from the
// config, or one the user made.
func (s *Server) userByToken(secret string) *config.User {
	if u := s.cfg.UserByToken(secret); u != nil {
		return u
	}
	if s.tokens == nil {
		return nil
	}
	if t, ok := s.tokens.Lookup(secret); ok {
		return s.cfg.User(t.User) // nil once the user is gone from the config
	}
	return nil
}

func (s *Server) verifyToken(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	u := s.userByToken(token)
	if u == nil {
		return nil, auth.ErrInvalidToken
	}
	// UserID also binds each MCP session to its user: another token cannot
	// take a session over.
	return &auth.TokenInfo{UserID: u.ID, Expiration: time.Now().Add(24 * time.Hour),
		Extra: map[string]any{"credential": credentialOf(token)}}, nil
}

// credential names the bearer token of r (broker.WithCredential), "" for a
// browser login.
func (s *Server) credential(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return credentialOf(strings.TrimPrefix(h, "Bearer "))
	}
	return ""
}

func credentialOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:12])
}

// Link implements broker.LinkFunc.
func (s *Server) Link(questionID, principal string, expires time.Time) string {
	exp := strconv.FormatInt(expires.Unix(), 10)
	q := url.Values{"p": {principal}, "e": {exp}, "s": {s.sign("q", questionID, principal, exp)}}
	return s.cfg.PublicURL + "/q/" + questionID + "?" + q.Encode()
}

func (s *Server) sign(parts ...string) string {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// principal returns the user of a request: a bearer token (TUI, scripts) or
// the inbox cookie.
func (s *Server) principal(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		if u := s.userByToken(strings.TrimPrefix(h, "Bearer ")); u != nil {
			return u.ID
		}
		return ""
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return ""
	}
	user, exp, sig := parts[0], parts[1], parts[2]
	if !hmac.Equal([]byte(sig), []byte(s.sign(cookieLabel, user, exp))) {
		return ""
	}
	if n, err := strconv.ParseInt(exp, 10, 64); err != nil || time.Now().Unix() > n {
		return ""
	}
	id, err := hex.DecodeString(user)
	if err != nil || s.cfg.User(string(id)) == nil {
		return ""
	}
	return string(id)
}

func (s *Server) authed(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := s.principal(r)
		if p == "" {
			msg := "log in"
			if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				msg = "unknown token"
			}
			writeErr(w, http.StatusUnauthorized, msg)
			return
		}
		h(w, r, p)
	}
}

// isAdmin tells whether the request comes from the user rather than one of
// their agents: an admin token (admin_sha256), or the user logged in to the
// web inbox. A browser login counts as the user, since /api/login takes only
// admin tokens from a user who has them, and OIDC is the user themselves.
// A user without admin tokens cannot tell their tokens apart: every one of
// them counts as the user, as before admin tokens existed.
func (s *Server) isAdmin(r *http.Request) bool {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok := strings.TrimPrefix(h, "Bearer ")
		if s.cfg.IsAdminToken(tok) {
			return true
		}
		// Tokens the user made in the inbox: theirs unless they set admin tokens.
		u := s.userByToken(tok)
		return u != nil && len(u.AdminSHA256) == 0
	}
	return s.principal(r) != ""
}

// human is authed for what only the user may do, not their agents: read the
// inbox, answer questions, send prompts to sessions, manage tokens. An agent
// token that could do these could answer the other agents' questions and
// permission prompts, or prompt them in the user's name.
func (s *Server) human(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		if !s.isAdmin(r) {
			writeErr(w, http.StatusForbidden, "only the user may do this, not an agent token: use an admin token or log in")
			return
		}
		h(w, r, p)
	})
}

// admin is authed for changes only the user may make.
func (s *Server) admin(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		if !s.isAdmin(r) {
			writeErr(w, http.StatusForbidden, "only the user may change teams")
			return
		}
		h(w, r, p)
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	tok := strings.TrimSpace(in.Token)
	u := s.userByToken(tok)
	if u == nil {
		writeErr(w, http.StatusUnauthorized, "unknown token")
		return
	}
	// A login counts as the user (isAdmin), so a user with admin tokens logs
	// in with one of them, not with an agent's token.
	if len(u.AdminSHA256) > 0 && !s.cfg.IsAdminToken(tok) {
		writeErr(w, http.StatusForbidden, "log in with an admin token: this one is an agent's")
		return
	}
	s.setSession(w, u.ID)
	writeJSON(w, map[string]string{"id": u.ID, "name": u.Name})
}

// cookieLabel signs session cookies. It changed from "c" when /api/login
// stopped taking agent tokens from users with admin tokens: logins made
// before then end.
const cookieLabel = "c2"

// sessionTTL is how long a login lasts.
const sessionTTL = 7 * 24 * time.Hour

// setSession logs the browser in as user.
func (s *Server) setSession(w http.ResponseWriter, userID string) {
	user := hex.EncodeToString([]byte(userID))
	exp := strconv.FormatInt(time.Now().Add(sessionTTL).Unix(), 10)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: user + "." + exp + "." + s.sign(cookieLabel, user, exp), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.secure(),
		MaxAge: int(sessionTTL.Seconds()),
	})
}

func (s *Server) secure() bool { return strings.HasPrefix(s.cfg.PublicURL, "https://") }

func (s *Server) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) me(w http.ResponseWriter, _ *http.Request, p string) {
	u := s.cfg.User(p)
	writeJSON(w, map[string]any{"id": u.ID, "name": u.Name, "question_mode": s.settings.Get(p).QuestionMode})
}

// reportUsage takes a usage report from a hook or script (cumulative per
// client_session and model; see package usage).
func (s *Server) reportUsage(w http.ResponseWriter, r *http.Request, p string) {
	if s.usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage reports are not available on this server")
		return
	}
	var in usage.Report
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send a usage report as JSON")
		return
	}
	rec, err := s.usage.Add(p, "", in)
	if errors.Is(err, usage.ErrInvalid) {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		s.log.Error("usage not saved", "user", p, "err", err)
		writeErr(w, http.StatusInternalServerError, "the report could not be saved")
		return
	}
	writeJSON(w, rec.Report)
}

// agentHook takes one Claude Code or Codex hook event (h is the agent's
// handler), as `phei hook` forwards it, and answers with the hook's output.
// ?wait (a duration) is how long the hook may wait for the human.
func (s *Server) agentHook(w http.ResponseWriter, r *http.Request, p string, h *hooks.ClaudeCode, what string) {
	if h == nil {
		writeErr(w, http.StatusNotImplemented, "hooks are not available on this server")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "send the hook's input as JSON")
		return
	}
	wait, _ := time.ParseDuration(r.URL.Query().Get("wait"))
	out, err := h.Handle(broker.WithCredential(r.Context(), s.credential(r)), p, body, wait)
	switch {
	case errors.Is(err, broker.ErrInvalid):
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, broker.ErrForbidden):
		writeErr(w, http.StatusForbidden, err.Error())
	case err != nil:
		s.log.Warn(what, "user", p, "err", err)
		writeErr(w, http.StatusInternalServerError, "the hook failed")
	case out == nil:
		writeJSON(w, map[string]any{})
	default:
		writeJSON(w, out)
	}
}

// usageSummary sums the user's usage of the last ?days (default 30).
func (s *Server) usageSummary(w http.ResponseWriter, r *http.Request, p string) {
	if s.usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage reports are not available on this server")
		return
	}
	days := 30
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 && d <= 400 {
		days = d
	}
	writeJSON(w, s.usage.Summarize(p, time.Now().Add(-time.Duration(days)*24*time.Hour)))
}

// putSettings changes the user's own settings.
func (s *Server) putSettings(w http.ResponseWriter, r *http.Request, p string) {
	if s.settings == nil {
		writeErr(w, http.StatusNotImplemented, "settings are not available on this server")
		return
	}
	var in struct {
		QuestionMode string `json:"question_mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send {\"question_mode\": \"mirror\" | \"phei\" | \"local\"}")
		return
	}
	st, err := s.settings.SetQuestionMode(p, in.QuestionMode)
	if errors.Is(err, settings.ErrInvalid) {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		s.log.Error("settings not saved", "user", p, "err", err)
		writeErr(w, http.StatusInternalServerError, "the settings could not be saved")
		return
	}
	s.log.Info("settings changed", "user", p, "question_mode", st.QuestionMode)
	writeJSON(w, st)
}

func (s *Server) inbox(w http.ResponseWriter, _ *http.Request, p string) {
	qs, runs := s.b.Inbox(p)
	var open []broker.Session
	for _, ss := range s.b.Sessions(p) {
		if !ss.Closed {
			open = append(open, ss)
		}
	}
	writeJSON(w, map[string]any{"questions": nonNil(qs), "runs": nonNil(runs), "sessions": nonNil(open), "messages": nonNil(s.b.Messages(p))})
}

// sendMessage sends an agent session (or the session of a run) a message
// over the back-channel: stop, prompt or status.
func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request, p string) {
	var in struct {
		Kind      string `json:"kind"`
		Text      string `json:"text"`
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil || (in.SessionID == "") == (in.RunID == "") {
		writeErr(w, http.StatusBadRequest, "send {\"kind\": \"stop\" | \"prompt\" | \"status\", \"text\": ..., and \"session_id\" or \"run_id\"}")
		return
	}
	m, err := s.b.SendMessage(p, in.SessionID, in.RunID, in.Kind, in.Text)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	s.log.Info("message to agent", "user", p, "kind", m.Kind, "session", m.SessionID, "run", m.RunID)
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, m)
}

func (s *Server) sessions(w http.ResponseWriter, _ *http.Request, p string) {
	writeJSON(w, nonNil(s.b.Sessions(p)))
}

func (s *Server) drivers(w http.ResponseWriter, _ *http.Request, _ string) {
	writeJSON(w, nonNil(s.host.Infos()))
}

// events streams the user's events as SSE.
func (s *Server) events(w http.ResponseWriter, r *http.Request, p string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "no streaming")
		return
	}
	ch, cancel := s.b.Subscribe(p)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	fmt.Fprint(w, ": hello\n\n")
	flusher.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		case ev, ok := <-ch:
			if !ok {
				return
			}
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
		}
		flusher.Flush()
	}
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request, p string) {
	s.doAnswer(w, r, p, "inbox")
}

func (s *Server) doAnswer(w http.ResponseWriter, r *http.Request, p, via string) {
	var in struct {
		Value   json.RawMessage `json:"value"`
		Comment string          `json:"comment"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil || len(in.Value) == 0 {
		writeErr(w, http.StatusBadRequest, "send {\"value\": ..., \"comment\": optional}")
		return
	}
	// A leader's spawn approval is the human's alone: not for an agent's token.
	if q, err := s.b.Question(p, r.PathValue("id")); err == nil && teams.HumanOnly(q) && !s.isAdmin(r) {
		writeErr(w, http.StatusForbidden, "only the user may answer this question")
		return
	}
	if via == "inbox" && r.Header.Get("X-Phei-Client") != "" {
		via = r.Header.Get("X-Phei-Client") // e.g. tui
	}
	v, err := s.b.AnswerWithComment(r.Context(), r.PathValue("id"), p, via, in.Value, in.Comment)
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, v)
}

// linkPrincipal checks a signed answer link and returns its user.
func (s *Server) linkPrincipal(r *http.Request) (string, bool) {
	q := r.URL.Query()
	p, exp, sig := q.Get("p"), q.Get("e"), q.Get("s")
	if !hmac.Equal([]byte(sig), []byte(s.sign("q", r.PathValue("id"), p, exp))) {
		return "", false
	}
	// The link outlives the question by a day, so a late click still shows
	// what happened instead of an error.
	if n, err := strconv.ParseInt(exp, 10, 64); err != nil || time.Now().Unix() > n+24*3600 {
		return "", false
	}
	return p, true
}

func (s *Server) linkQuestion(w http.ResponseWriter, r *http.Request) {
	p, ok := s.linkPrincipal(r)
	if !ok {
		writeErr(w, http.StatusForbidden, "this link is invalid or expired")
		return
	}
	v, err := s.b.Question(p, r.PathValue("id"))
	if err != nil {
		writeBrokerErr(w, err)
		return
	}
	writeJSON(w, v)
}

func (s *Server) linkAnswer(w http.ResponseWriter, r *http.Request) {
	p, ok := s.linkPrincipal(r)
	if !ok {
		writeErr(w, http.StatusForbidden, "this link is invalid or expired")
		return
	}
	s.doAnswer(w, r, p, "link")
}

// inbound hands a channel callback to its driver and applies the answers
// the driver found in it. A driver that defers its response gets to see how
// each answer went first.
func (s *Server) inbound(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("driver")
	drv, info, ok := s.host.Get(name)
	if !ok || !info.Capabilities.Inbound {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	hdr := map[string]string{}
	for k := range r.Header {
		hdr[k] = r.Header.Get(k)
	}
	path := "/" + r.PathValue("rest")
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	resp, err := drv.HandleInbound(r.Context(), driver.InboundRequest{Method: r.Method, Path: path, Header: hdr, Body: body, Channel: name})
	if err != nil {
		s.log.Warn("inbound failed", "driver", name, "err", err)
		writeErr(w, http.StatusBadGateway, "driver error")
		return
	}
	var results []driver.AnswerResult
	for _, a := range resp.Answers {
		res := s.b.AnswerResult(r.Context(), name, a)
		if !res.Accepted {
			s.log.Info("inbound answer refused", "driver", name, "question", a.QuestionID, "err", res.Error)
		}
		results = append(results, res)
	}
	if resp.DeferToken != "" {
		resp, err = drv.CompleteInbound(r.Context(), resp.DeferToken, results)
		if err != nil {
			s.log.Warn("inbound completion failed", "driver", name, "err", err)
			writeErr(w, http.StatusBadGateway, "driver error")
			return
		}
	}
	for k, v := range resp.Header {
		w.Header().Set(k, v)
	}
	if resp.Status == 0 {
		resp.Status = http.StatusOK
	}
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeBrokerErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, broker.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, broker.ErrForbidden):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, broker.ErrSettled):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, broker.ErrInvalid):
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}
