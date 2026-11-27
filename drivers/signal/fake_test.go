package signal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const phei = "+4915100000000"

type rpcCall struct {
	Method string
	Params map[string]any
}

// fake is signal-cli's HTTP daemon for phei's number: the JSON-RPC calls
// the plugin makes, and the event stream, into which a test pushes
// messages as if people sent them.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	calls     []rpcCall
	texts     map[int64]string // messages sent, by timestamp, as edited
	next      int64
	failEdits bool
	events    []string // the data of each event, ids are 1-based indexes
	streams   []chan struct{}
	lastIDs   []string // Last-Event-ID of each stream request
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, texts: map[int64]string{}, next: time.Now().UnixMilli()}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) config() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"url": %q, "account": %q}`, f.srv.URL, phei))
}

func (f *fake) driver() *Driver {
	d := &Driver{Backoff: 10 * time.Millisecond}
	if err := d.Configure(context.Background(), f.config()); err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v1/check":
	case "/api/v1/rpc":
		f.rpc(w, r)
	case "/api/v1/events":
		f.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fake) rpc(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	var req struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
		ID     any            `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, rpcCall{req.Method, req.Params})
	reply := func(result any, err *rpcError) {
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if err != nil {
			resp["error"] = err
		} else {
			resp["result"] = result
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
	if req.Params["account"] != phei {
		reply(nil, &rpcError{Code: -32602, Message: "unknown account"})
		return
	}
	switch req.Method {
	case "send":
		if ts, ok := req.Params["editTimestamp"].(float64); ok {
			if f.failEdits {
				reply(nil, &rpcError{Code: -1, Message: "edit failed"})
				return
			}
			f.texts[int64(ts)] = req.Params["message"].(string)
		}
		f.next++
		if _, edit := req.Params["editTimestamp"]; !edit {
			f.texts[f.next] = req.Params["message"].(string)
		}
		reply(map[string]any{"timestamp": f.next, "results": []any{}}, nil)
	case "sendReaction":
		f.next++
		reply(map[string]any{"timestamp": f.next}, nil)
	default:
		reply(nil, &rpcError{Code: -32601, Message: "method not implemented"})
	}
}

func (f *fake) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl := w.(http.Flusher)
	_, _ = fmt.Fprint(w, ":\n\n") // keep-alive
	fl.Flush()
	wake := make(chan struct{}, 1)
	f.mu.Lock()
	f.streams = append(f.streams, wake)
	f.lastIDs = append(f.lastIDs, r.Header.Get("Last-Event-ID"))
	sent, _ := strconv.Atoi(r.Header.Get("Last-Event-ID"))
	f.mu.Unlock()
	for {
		f.mu.Lock()
		pending := f.events[min(sent, len(f.events)):]
		f.mu.Unlock()
		for _, data := range pending {
			sent++
			_, _ = fmt.Fprintf(w, "id:%d\nevent:receive\ndata:%s\n\n", sent, data)
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case _, ok := <-wake:
			if !ok {
				return // dropped
			}
		}
	}
}

// push delivers a message to phei's number.
func (f *fake) push(env envelope) {
	b, _ := json.Marshal(event{Account: phei, Envelope: &env})
	f.mu.Lock()
	f.events = append(f.events, string(b))
	for _, s := range f.streams {
		select {
		case s <- struct{}{}:
		default:
		}
	}
	f.mu.Unlock()
}

// drop ends every event stream, as a restarting daemon would.
func (f *fake) drop() {
	f.mu.Lock()
	for _, s := range f.streams {
		close(s)
	}
	f.streams = nil
	f.mu.Unlock()
}

func (f *fake) subscribers() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.streams)
}

func (f *fake) requests(method string) []rpcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []rpcCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fake) text(ts int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.texts[ts]
}

// from builds a message from a person.
func from(number, uuid, text string, ts int64, q *quote) envelope {
	return envelope{Source: number, SourceNumber: number, SourceUUID: uuid, Timestamp: ts,
		DataMessage: &dataMessage{Timestamp: ts, Message: &text, Quote: q}}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
