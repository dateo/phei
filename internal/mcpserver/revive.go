package mcpserver

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// The MCP Go SDK keeps sessions in memory: after phei restarts, every
// request of a connected agent gets 404 and, by the spec, the client has to
// start over, which not every client does well. Revive makes a restart
// invisible: it remembers how each session was initialized and, when the
// SDK no longer knows a session it remembers, initializes it again under
// the same id and then serves the request.

// SessionRecord is how a session was started.
type SessionRecord struct {
	ID   string `json:"id"`
	User string `json:"user"`
	// Credential is the credential of the token that started the session
	// (broker.WithCredential): only that token revives it, not another
	// token of the same user. Records from before it existed have none and
	// are not revived.
	Credential string          `json:"credential,omitempty"`
	Params     json.RawMessage `json:"params"` // the client's initialize params
	Created    time.Time       `json:"created"`
}

// SessionStore keeps session records across restarts.
type SessionStore interface {
	PutSession(SessionRecord) error
	GetSession(id string) (SessionRecord, bool, error)
	DeleteSession(id string) error
}

const (
	sessionHeader  = "Mcp-Session-Id"
	versionHeader  = "Mcp-Protocol-Version"
	maxReplayBytes = 4 << 20
)

// nextSessionID is the GetSessionID of every server: the id a revival asks
// for, or a new random one.
func (s *Server) nextSessionID() string {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if id := s.slot; id != "" {
		s.slot = ""
		return id
	}
	return randomID()
}

func randomID() string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	b := make([]byte, 26)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// Revive wraps the streamable HTTP handler (inside the bearer-token check).
// A nil store leaves next as it is.
func (s *Server) Revive(next http.Handler, store SessionStore) http.Handler {
	if store == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, cred := "", ""
		if ti := auth.TokenInfoFromContext(r.Context()); ti != nil {
			user = ti.UserID
			cred, _ = ti.Extra["credential"].(string)
		}
		id := r.Header.Get(sessionHeader)
		switch {
		case id == "" && r.Method == http.MethodPost:
			s.serveNew(w, r, next, store, user, cred)
			return
		case id != "" && r.Method == http.MethodDelete:
			next.ServeHTTP(w, r)
			_ = store.DeleteSession(id)
			return
		case id == "":
			next.ServeHTTP(w, r)
			return
		}
		// A known session, or one phei forgot: try, and revive on 404.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxReplayBytes+1))
		if err != nil || len(body) > maxReplayBytes {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		first := &notFoundCatcher{ResponseWriter: w}
		next.ServeHTTP(first, withBody(r, body))
		if !first.caught {
			return
		}
		rec, ok, err := store.GetSession(id)
		if err != nil || !ok || rec.User != user || rec.Credential != cred {
			first.release()
			return
		}
		if err := s.revive(r, next, rec); err != nil {
			s.reviveErr(err)
			first.release()
			return
		}
		next.ServeHTTP(w, withBody(r, body))
	})
}

// serveNew serves a request that starts a session and records how it did.
// New sessions take turns, so a revival's id goes to the revival.
func (s *Server) serveNew(w http.ResponseWriter, r *http.Request, next http.Handler, store SessionStore, user, cred string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxReplayBytes+1))
	if err != nil || len(body) > maxReplayBytes {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var msg struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	_ = json.Unmarshal(body, &msg)
	s.newMu.Lock()
	rw := &headerSpy{ResponseWriter: w}
	next.ServeHTTP(rw, withBody(r, body))
	s.newMu.Unlock()
	if id := rw.Header().Get(sessionHeader); msg.Method == "initialize" && id != "" && rw.status < 300 {
		_ = store.PutSession(SessionRecord{ID: id, User: user, Credential: cred, Params: msg.Params, Created: time.Now()})
	}
}

// revive initializes session rec.ID again, as its client once did.
func (s *Server) revive(orig *http.Request, next http.Handler, rec SessionRecord) error {
	s.newMu.Lock()
	defer s.newMu.Unlock()
	s.slotMu.Lock()
	s.slot = rec.ID
	s.slotMu.Unlock()
	defer func() { // never leave the slot for someone else
		s.slotMu.Lock()
		s.slot = ""
		s.slotMu.Unlock()
	}()

	init, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "phei-revive", "method": "initialize", "params": rec.Params})
	rr := httptest.NewRecorder()
	next.ServeHTTP(rr, synthetic(orig, init, ""))
	if got := rr.Header().Get(sessionHeader); rr.Code >= 300 || got != rec.ID {
		return errors.New("revive: initialize gave " + rr.Result().Status + ", session " + got)
	}
	note, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	rr = httptest.NewRecorder()
	next.ServeHTTP(rr, synthetic(orig, note, rec.ID))
	if rr.Code >= 300 {
		return errors.New("revive: initialized gave " + rr.Result().Status)
	}
	return nil
}

func (s *Server) reviveErr(err error) {
	if s.onReviveError != nil {
		s.onReviveError(err)
	}
}

// synthetic is a POST of body on behalf of orig's client (same auth, URL).
func synthetic(orig *http.Request, body []byte, session string) *http.Request {
	r := orig.Clone(orig.Context())
	r.Method = http.MethodPost
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header = orig.Header.Clone()
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Del(sessionHeader)
	if session != "" {
		r.Header.Set(sessionHeader, session)
	}
	return r
}

func withBody(r *http.Request, body []byte) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(body))
	r2.ContentLength = int64(len(body))
	return r2
}

// notFoundCatcher holds back a 404 so the request can be revived and
// served again; any other response goes straight through.
type notFoundCatcher struct {
	http.ResponseWriter
	caught  bool
	decided bool
	header  http.Header
	body    bytes.Buffer
}

func (c *notFoundCatcher) Header() http.Header {
	if c.caught {
		return c.header
	}
	return c.ResponseWriter.Header()
}

func (c *notFoundCatcher) WriteHeader(code int) {
	if c.decided {
		return
	}
	c.decided = true
	if code == http.StatusNotFound {
		c.caught = true
		c.header = c.ResponseWriter.Header().Clone()
		return
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *notFoundCatcher) Write(b []byte) (int, error) {
	if !c.decided {
		c.WriteHeader(http.StatusOK)
	}
	if c.caught {
		return c.body.Write(b)
	}
	return c.ResponseWriter.Write(b)
}

func (c *notFoundCatcher) Flush() {
	if !c.caught {
		if f, ok := c.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// release sends the held-back 404 after all.
func (c *notFoundCatcher) release() {
	for k, v := range c.header {
		c.ResponseWriter.Header()[k] = v
	}
	c.ResponseWriter.WriteHeader(http.StatusNotFound)
	_, _ = c.ResponseWriter.Write(c.body.Bytes())
}

func (c *notFoundCatcher) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := c.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

// headerSpy remembers the status written.
type headerSpy struct {
	http.ResponseWriter
	status int
}

func (h *headerSpy) WriteHeader(code int) {
	if h.status == 0 {
		h.status = code
	}
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerSpy) Write(b []byte) (int, error) {
	if h.status == 0 {
		h.status = http.StatusOK
	}
	return h.ResponseWriter.Write(b)
}

func (h *headerSpy) Flush() {
	if f, ok := h.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
