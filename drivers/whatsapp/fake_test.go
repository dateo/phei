package whatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

const (
	phoneID     = "1234567890"
	accessToken = "EAAG-test"
	appSecret   = "app-secret"
	verifyToken = "verify-me"
	alice       = "4915111111111"
)

// fake is the Graph API's messages endpoint for phei's business number.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu     sync.Mutex
	sent   []map[string]any
	next   int
	refuse map[string]bool // recipients whose window is closed, refused at once
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, refuse: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) config(extra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"phone_number_id": %q, "access_token": %q, "app_secret": %q, "verify_token": %q,
		"api_url": %q, "template": {"name": "phei_notification"}%s}`, phoneID, accessToken, appSecret, verifyToken, f.srv.URL, extra))
}

func (f *fake) driver() *Driver {
	d := &Driver{}
	if err := d.Configure(context.Background(), f.config("")); err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v23.0/"+phoneID+"/messages" || r.Header.Get("Authorization") != "Bearer "+accessToken {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad request","code":100}}`))
		return
	}
	var m map[string]any
	_ = json.NewDecoder(r.Body).Decode(&m)
	f.mu.Lock()
	defer f.mu.Unlock()
	if m["messaging_product"] != "whatsapp" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if f.refuse[m["to"].(string)] && m["type"] != "template" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"Re-engagement message","code":131047,"error_data":{"details":"more than 24 hours"}}}`))
		return
	}
	f.next++
	id := fmt.Sprintf("wamid.%d", f.next)
	m["id"] = id
	f.sent = append(f.sent, m)
	_ = json.NewEncoder(w).Encode(map[string]any{"messaging_product": "whatsapp",
		"contacts": []any{map[string]any{"input": m["to"], "wa_id": m["to"]}}, "messages": []any{map[string]any{"id": id}}})
}

func (f *fake) messages() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.sent...)
}

func (f *fake) last() map[string]any {
	m := f.messages()
	if len(m) == 0 {
		f.t.Fatal("nothing sent")
	}
	return m[len(m)-1]
}

// get walks a message: get(m, "interactive", "body", "text").
func get(m map[string]any, path ...string) any {
	var v any = m
	for _, p := range path {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[p]
	}
	return v
}

// webhook is a signed call from Meta carrying value.
func webhook(value map[string]any) driver.InboundRequest {
	value["messaging_product"] = "whatsapp"
	value["metadata"] = map[string]any{"display_phone_number": "4915100000000", "phone_number_id": phoneID}
	body, _ := json.Marshal(map[string]any{"object": "whatsapp_business_account", "entry": []any{
		map[string]any{"id": "WABA", "changes": []any{map[string]any{"field": "messages", "value": value}}},
	}})
	m := hmac.New(sha256.New, []byte(appSecret))
	m.Write(body)
	return driver.InboundRequest{Method: http.MethodPost, Path: "/", Body: body, Channel: "whatsapp",
		Header: map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(m.Sum(nil)), "Content-Type": "application/json"}}
}

func incoming(msgs ...map[string]any) driver.InboundRequest {
	var list []any
	for _, m := range msgs {
		list = append(list, m)
	}
	return webhook(map[string]any{"contacts": []any{map[string]any{"wa_id": alice, "profile": map[string]any{"name": "Alice"}}}, "messages": list})
}

func textFrom(from, id, body, replyTo string) map[string]any {
	m := map[string]any{"from": from, "id": id, "timestamp": fmt.Sprint(time.Now().Unix()), "type": "text", "text": map[string]any{"body": body}}
	if replyTo != "" {
		m["context"] = map[string]any{"from": "4915100000000", "id": replyTo}
	}
	return m
}

func tapFrom(from, id, kind, buttonID string) map[string]any {
	key := "button_reply"
	if kind == "list_reply" {
		key = "list_reply"
	}
	return map[string]any{"from": from, "id": id, "type": "interactive",
		"interactive": map[string]any{"type": kind, key: map[string]any{"id": buttonID, "title": "x"}}}
}

func statusOf(id, st string, code int) driver.InboundRequest {
	s := map[string]any{"id": id, "status": st, "timestamp": "1", "recipient_id": alice}
	if code != 0 {
		s["errors"] = []any{map[string]any{"code": code, "title": "Re-engagement message"}}
	}
	return webhook(map[string]any{"statuses": []any{s}})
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
