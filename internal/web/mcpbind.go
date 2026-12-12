package web

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// The MCP SDK binds a session only to the user of the token that started
// it (TokenInfo.UserID), so one agent could take over another agent's
// session with its own token of the same user, given the session id.
// bindMCPSessions binds each session to the credential that started it as
// well (broker.WithCredential; verifyToken puts it in TokenInfo.Extra) and
// refuses a request for it with another one. A session phei does not know
// yet (one revived after a restart, see mcpserver.Revive, which checks the
// credential itself) is bound to the first credential it serves.

// mcpBindTTL is how long a binding outlives its last request: longer than
// the SDK keeps an idle session (30 minutes, see Handler).
const mcpBindTTL = time.Hour

type mcpBinding struct {
	cred string
	seen time.Time
}

func bindMCPSessions(next http.Handler) http.Handler {
	var (
		mu    sync.Mutex
		binds = map[string]*mcpBinding{}
	)
	bind := func(id, cred string) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if _, ok := binds[id]; !ok {
			for k, b := range binds { // drop the bindings of ended sessions
				if now.Sub(b.seen) > mcpBindTTL {
					delete(binds, k)
				}
			}
			binds[id] = &mcpBinding{cred: cred, seen: now}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cred := ""
		if ti := auth.TokenInfoFromContext(r.Context()); ti != nil {
			cred, _ = ti.Extra["credential"].(string)
		}
		id := r.Header.Get("Mcp-Session-Id")
		if id != "" {
			mu.Lock()
			b, ok := binds[id]
			if ok && b.cred != cred {
				mu.Unlock()
				http.Error(w, "session belongs to another token", http.StatusForbidden)
				return
			}
			if ok {
				b.seen = time.Now()
			}
			mu.Unlock()
		}
		next.ServeHTTP(&bindingWriter{ResponseWriter: w, ok: func() {
			sid := id
			if sid == "" { // a new session: the SDK names it in the response
				sid = w.Header().Get("Mcp-Session-Id")
			}
			if sid != "" {
				bind(sid, cred)
			}
		}}, r)
		if id != "" && r.Method == http.MethodDelete {
			mu.Lock()
			delete(binds, id)
			mu.Unlock()
		}
	})
}

// bindingWriter calls ok once, when a response succeeds: as soon as its
// header is written, before a stream starts.
type bindingWriter struct {
	http.ResponseWriter
	ok      func()
	decided bool
}

func (w *bindingWriter) WriteHeader(code int) {
	if !w.decided {
		w.decided = true
		if code < 300 {
			w.ok()
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *bindingWriter) Write(b []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *bindingWriter) Flush() {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *bindingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

func (w *bindingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
