// Package whatsapp is the phei driver for WhatsApp, through the WhatsApp
// Business Cloud API with a business number of phei's own.
//
// Questions come with reply buttons (yes/no, up to three options) or a
// list (up to ten); other questions are answered by replying. Meta delivers
// what people send to phei's webhook, /inbound/whatsapp.
//
// WhatsApp only lets a business write freely within 24 hours of the
// person's last message. Outside that window phei sends an approved
// template saying what is waiting, and sends the question itself once the
// person answers it or writes.
package whatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// Config is the drivers.whatsapp section of phei's config.
type Config struct {
	// PhoneNumberID is the id Meta gives phei's business number (not the
	// number itself).
	PhoneNumberID string `json:"phone_number_id"`
	// AccessToken is a system user's token with whatsapp_business_messaging;
	// AccessTokenEnv names an environment variable holding it.
	AccessToken    string `json:"access_token"`
	AccessTokenEnv string `json:"access_token_env"`
	// AppSecret is the Meta app's secret, which signs the webhook calls.
	AppSecret    string `json:"app_secret"`
	AppSecretEnv string `json:"app_secret_env"`
	// VerifyToken is the token entered with the webhook URL in the app's
	// settings; Meta sends it back once to confirm the URL.
	VerifyToken    string `json:"verify_token"`
	VerifyTokenEnv string `json:"verify_token_env"`
	// Template is sent outside the 24-hour window.
	Template *Template `json:"template"`
	// APIVersion is the Graph API version; default v23.0.
	APIVersion string `json:"api_version"`
	// APIURL is the Graph API; default https://graph.facebook.com.
	APIURL string `json:"api_url"`
}

// Template is an approved message template with one body parameter, which
// phei fills with a one-line summary, and best a quick reply button.
type Template struct {
	Name string `json:"name"`
	// Language is the template's language code; default en.
	Language string `json:"language"`
}

// window is shorter than WhatsApp's 24 hours, so a message started just
// before the end does not fail.
const window = 24*time.Hour - 10*time.Minute

// errReengage is the code of a message WhatsApp refused because the
// 24-hour window had closed.
const errReengage = 131047

// Driver serves the whatsapp channel.
type Driver struct {
	// HTTP is the client for the Graph API; nil means a default.
	HTTP *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	cfg Config
	api *api

	mu         sync.Mutex
	questions  map[string]*question   // question id → question
	byMsg      map[string]*question   // message id → the question it asks
	lastIn     map[string]time.Time   // wa id → when they last wrote
	closed     map[string]bool        // wa ids whose window is known closed
	queue      map[string][]*question // wa id → questions waiting for the window
	sent       map[string]sentMsg     // message id → what it was, until delivered
	recipients map[string]bool        // wa ids phei wrote to
	seen       map[string]time.Time   // incoming message ids handled
	pending    map[string][]feedback  // token → how to tell people the results
}

type question struct {
	d      driver.Delivery
	to     string
	msgID  string // the message asking it; "" while queued
	closed bool
}

type sentMsg struct {
	to  string
	del driver.Delivery
	q   *question // nil for runs
	at  time.Time
}

// feedback is where to tell someone how an answer went.
type feedback struct {
	to    string
	msgID string // their message
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:    "whatsapp",
		Version: "0.1.0",
		// Messages to the Cloud API are decrypted at Meta: not secure, so
		// sensitive questions only get the link.
		Capabilities: driver.Capabilities{Buttons: true, FreeText: true, Forms: true, Inbound: true},
	}, nil
}

func env(v, name string) string {
	if name != "" {
		return os.Getenv(name)
	}
	return v
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	c.AccessToken = env(c.AccessToken, c.AccessTokenEnv)
	c.AppSecret = env(c.AppSecret, c.AppSecretEnv)
	c.VerifyToken = env(c.VerifyToken, c.VerifyTokenEnv)
	if c.PhoneNumberID == "" || c.AccessToken == "" || c.AppSecret == "" || c.VerifyToken == "" {
		return errors.New("whatsapp: phone_number_id, access_token, app_secret and verify_token (or their _env) are required")
	}
	if c.Template != nil {
		if c.Template.Name == "" {
			return errors.New("whatsapp: template.name is required")
		}
		if c.Template.Language == "" {
			c.Template.Language = "en"
		}
	}
	if c.APIVersion == "" {
		c.APIVersion = "v23.0"
	}
	if c.APIURL == "" {
		c.APIURL = "https://graph.facebook.com"
	}
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = c
	d.api = &api{http: hc, token: c.AccessToken,
		url: strings.TrimSuffix(c.APIURL, "/") + "/" + c.APIVersion + "/" + url.PathEscape(c.PhoneNumberID) + "/messages"}
	if d.questions == nil {
		d.questions, d.byMsg, d.lastIn, d.closed = map[string]*question{}, map[string]*question{}, map[string]time.Time{}, map[string]bool{}
		d.queue, d.sent, d.recipients = map[string][]*question{}, map[string]sentMsg{}, map[string]bool{}
		d.seen, d.pending = map[string]time.Time{}, map[string][]feedback{}
	}
	return nil
}

func (d *Driver) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// waID is a phone number as WhatsApp writes it: digits only.
func waID(s string) (string, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "+")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune(" -.()", r):
		default:
			return "", false
		}
	}
	return b.String(), b.Len() >= 7
}

// windowOpen says whether phei may write freely to to. Not knowing counts
// as open: WhatsApp says otherwise when it is not, and phei then falls
// back to the template.
func (d *Driver) windowOpen(to string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed[to] {
		return false
	}
	at, ok := d.lastIn[to]
	return !ok || d.now().Sub(at) < window
}

// Refs are "<wa id>|<message id>|<question or run id>"; the message id is
// the template's when the question waits for the window.
func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	to, ok := waID(del.Recipient)
	if !ok {
		return "", fmt.Errorf("whatsapp: %q is not a phone number", del.Recipient)
	}
	item := del.QuestionID + del.RunID
	var q *question
	if del.Event == driver.EventAsk {
		q = &question{d: del, to: to}
		d.mu.Lock()
		d.questions[del.QuestionID] = q
		d.mu.Unlock()
	}
	d.mu.Lock()
	d.recipients[to] = true
	d.mu.Unlock()
	if !d.windowOpen(to) && d.cfg.Template != nil {
		id, err := d.reengage(ctx, to, del, q)
		if err != nil {
			return "", err
		}
		return to + "|" + id + "|" + item, nil
	}
	id, err := d.sendDelivery(ctx, to, del, q)
	if err != nil {
		return "", err
	}
	return to + "|" + id + "|" + item, nil
}

// sendDelivery sends del as a free-form message and keeps it until it is
// delivered, to resend it as a template should the window be closed.
func (d *Driver) sendDelivery(ctx context.Context, to string, del driver.Delivery, q *question) (string, error) {
	var msg map[string]any
	if q != nil {
		msg = questionMessage(to, del)
	} else {
		msg = text(to, runText(del), "")
	}
	id, err := d.api.send(ctx, msg)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Code == errReengage && d.cfg.Template != nil {
			d.markClosed(to)
			return d.reengage(ctx, to, del, q)
		}
		return "", err
	}
	now := d.now()
	d.mu.Lock()
	for mid, s := range d.sent {
		if now.Sub(s.at) > 24*time.Hour {
			delete(d.sent, mid)
		}
	}
	d.sent[id] = sentMsg{to: to, del: del, q: q, at: now}
	if q != nil {
		q.msgID = id
		d.byMsg[id] = q
	}
	d.mu.Unlock()
	return id, nil
}

// reengage sends the template for del; a question then waits until the
// person writes.
func (d *Driver) reengage(ctx context.Context, to string, del driver.Delivery, q *question) (string, error) {
	id, err := d.api.send(ctx, template(to, d.cfg.Template, summary(del)))
	if err != nil {
		return "", err
	}
	if q != nil {
		d.mu.Lock()
		if !q.closed && !contains(d.queue[to], q) {
			d.queue[to] = append(d.queue[to], q)
		}
		d.mu.Unlock()
	}
	return id, nil
}

func contains(qs []*question, q *question) bool {
	for _, x := range qs {
		if x == q {
			return true
		}
	}
	return false
}

func (d *Driver) markClosed(to string) {
	d.mu.Lock()
	d.closed[to] = true
	d.mu.Unlock()
}

// Close settles a question. Its buttons stay, so phei says how it ended,
// unless it was answered here, which the ✅ on the answer already shows.
func (d *Driver) Close(ctx context.Context, ref string, c driver.Close) error {
	p := strings.Split(ref, "|")
	if len(p) != 3 || !strings.HasPrefix(p[2], "q_") {
		return nil
	}
	d.mu.Lock()
	q, ok := d.questions[p[2]]
	if ok {
		q.closed = true
	}
	d.mu.Unlock()
	if !ok || q.msgID == "" || c.Outcome == driver.OutcomeAnswered && c.AnsweredVia == "whatsapp" || !d.windowOpen(q.to) {
		return nil
	}
	_, err := d.api.send(ctx, text(q.to, settledText(&q.d, c), q.msgID))
	return err
}

// HandleInbound takes Meta's webhook: the one-time verification of the
// URL, and signed notifications of messages and their delivery.
func (d *Driver) HandleInbound(ctx context.Context, req driver.InboundRequest) (driver.InboundResponse, error) {
	u, err := url.Parse(req.Path)
	if err != nil {
		return driver.InboundResponse{Status: http.StatusBadRequest}, nil
	}
	switch req.Method {
	case http.MethodGet:
		q := u.Query()
		if q.Get("hub.mode") != "subscribe" || !hmac.Equal([]byte(q.Get("hub.verify_token")), []byte(d.cfg.VerifyToken)) {
			return driver.InboundResponse{Status: http.StatusForbidden}, nil
		}
		return driver.InboundResponse{Status: http.StatusOK, Header: map[string]string{"Content-Type": "text/plain"}, Body: []byte(q.Get("hub.challenge"))}, nil
	case http.MethodPost:
	default:
		return driver.InboundResponse{Status: http.StatusMethodNotAllowed}, nil
	}
	if !d.signed(req) {
		logf("refusing a webhook call with a bad signature")
		return driver.InboundResponse{Status: http.StatusUnauthorized}, nil
	}
	var n notification
	if err := json.Unmarshal(req.Body, &n); err != nil {
		return driver.InboundResponse{Status: http.StatusBadRequest}, nil
	}
	var answers []driver.Answer
	var fb []feedback
	wrote := map[string]bool{}
	for _, e := range n.Entry {
		for _, ch := range e.Changes {
			if ch.Field != "messages" || ch.Value.Metadata.PhoneNumberID != "" && ch.Value.Metadata.PhoneNumberID != d.cfg.PhoneNumberID {
				continue
			}
			for _, s := range ch.Value.Statuses {
				d.onStatus(s)
			}
			for _, m := range ch.Value.Messages {
				if !d.firstSeen(m.ID) {
					continue
				}
				wrote[m.From] = true
				if a, ok := d.answerOf(ctx, m); ok {
					answers = append(answers, a)
					fb = append(fb, feedback{to: m.From, msgID: m.ID})
				}
			}
		}
	}
	for to := range wrote {
		d.opened(to)
	}
	resp := driver.InboundResponse{Status: http.StatusOK, Answers: answers}
	if len(answers) > 0 {
		resp.DeferToken = newToken()
		d.mu.Lock()
		d.pending[resp.DeferToken] = fb
		d.mu.Unlock()
	}
	return resp, nil
}

func (d *Driver) signed(req driver.InboundRequest) bool {
	sig, ok := strings.CutPrefix(req.Header["X-Hub-Signature-256"], "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, []byte(d.cfg.AppSecret))
	m.Write(req.Body)
	return hmac.Equal(got, m.Sum(nil))
}

func (d *Driver) firstSeen(id string) bool {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.seen[id]; dup {
		return false // Meta retries
	}
	d.seen[id] = now
	for k, at := range d.seen {
		if now.Sub(at) > 24*time.Hour {
			delete(d.seen, k)
		}
	}
	return true
}

// opened notes that to wrote, which opens the window, and sends the
// questions that waited for it.
func (d *Driver) opened(to string) {
	d.mu.Lock()
	d.lastIn[to] = d.now()
	delete(d.closed, to)
	waiting := d.queue[to]
	delete(d.queue, to)
	d.mu.Unlock()
	if len(waiting) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, q := range waiting {
			d.mu.Lock()
			closed := q.closed
			d.mu.Unlock()
			if closed {
				continue
			}
			if _, err := d.sendDelivery(ctx, to, q.d, q); err != nil {
				logf("could not send %s to %s: %v", q.d.QuestionID, to, err)
			}
		}
	}()
}

// onStatus follows a message's delivery: one refused for the closed
// window goes again as a template.
func (d *Driver) onStatus(s status) {
	d.mu.Lock()
	m, ok := d.sent[s.ID]
	if ok && (s.Status == "delivered" || s.Status == "read" || s.Status == "failed") {
		delete(d.sent, s.ID)
	}
	d.mu.Unlock()
	if s.Status != "failed" {
		return
	}
	reengage := false
	for _, e := range s.Errors {
		logf("message %s to %s failed: %s (%d)", s.ID, s.RecipientID, e.Title, e.Code)
		reengage = reengage || e.Code == errReengage
	}
	if !reengage || !ok {
		return
	}
	d.markClosed(m.to)
	if d.cfg.Template == nil {
		logf("no template configured: %s cannot reach %s until they write", m.del.QuestionID+m.del.RunID, m.to)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if m.q != nil {
			d.mu.Lock()
			closed := m.q.closed
			m.q.msgID = ""
			d.mu.Unlock()
			if closed {
				return
			}
		}
		if _, err := d.reengage(ctx, m.to, m.del, m.q); err != nil {
			logf("could not send the template to %s: %v", m.to, err)
		}
	}()
}

// answerOf turns a message into an answer, if it is one.
func (d *Driver) answerOf(ctx context.Context, m message) (driver.Answer, bool) {
	a := driver.Answer{Identity: m.From}
	switch m.Type {
	case "interactive":
		id := m.Interactive.ButtonReply.ID
		if m.Interactive.Type == "list_reply" {
			id = m.Interactive.ListReply.ID
		}
		qid, v, ok := parseButtonID(id)
		if !ok {
			return a, false
		}
		a.QuestionID, a.Value = qid, v
		return a, true
	case "reaction":
		d.mu.Lock()
		q, ok := d.byMsg[m.Reaction.MessageID]
		d.mu.Unlock()
		if !ok || m.Reaction.Emoji == "" || q.d.Kind != driver.KindConfirm {
			return a, false
		}
		a.QuestionID, a.Text = q.d.QuestionID, m.Reaction.Emoji
		return a, true
	case "text":
		qid := d.questionFor(ctx, m)
		if qid == "" {
			return a, false
		}
		a.QuestionID, a.Text = qid, m.Text.Body
		return a, true
	}
	// A template's quick reply button, media, …: only opens the window.
	return a, false
}

// questionFor finds the question a text answers: the one it replies to,
// or the sender's only open one. It returns "" when the text answers
// nothing, after telling the person why if phei wrote to them before.
func (d *Driver) questionFor(ctx context.Context, m message) string {
	d.mu.Lock()
	if m.Context.ID != "" {
		if q, ok := d.byMsg[m.Context.ID]; ok {
			d.mu.Unlock()
			return q.d.QuestionID
		}
	}
	var open []*question
	for _, q := range d.questions {
		if !q.closed && q.to == m.From && q.msgID != "" {
			open = append(open, q)
		}
	}
	known := d.recipients[m.From]
	d.mu.Unlock()
	switch {
	case len(open) == 1:
		return open[0].d.QuestionID
	case len(open) > 1:
		d.say(ctx, m.From, "Several questions are open; please reply to the one you are answering (swipe it to reply).", m.ID)
	case known:
		d.say(ctx, m.From, "No question is open right now. I only pass on answers to your agents' questions.", m.ID)
	}
	return ""
}

func (d *Driver) say(ctx context.Context, to, body, replyTo string) {
	if _, err := d.api.send(ctx, text(to, body, replyTo)); err != nil {
		logf("could not reply to %s: %v", to, err)
	}
}

// CompleteInbound answers Meta at once and tells people how phei took
// their answers: a ✅ on each, or why not.
func (d *Driver) CompleteInbound(_ context.Context, token string, results []driver.AnswerResult) (driver.InboundResponse, error) {
	d.mu.Lock()
	fb := d.pending[token]
	delete(d.pending, token)
	d.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for i, res := range results {
			if i >= len(fb) {
				break
			}
			d.tell(ctx, fb[i], res)
		}
	}()
	return driver.InboundResponse{Status: http.StatusOK}, nil
}

func (d *Driver) tell(ctx context.Context, f feedback, res driver.AnswerResult) {
	d.mu.Lock()
	var del *driver.Delivery
	if q, ok := d.questions[res.QuestionID]; ok {
		del = &q.d
	}
	d.mu.Unlock()
	switch {
	case strings.HasPrefix(res.Error, "forbidden"):
		// Not one of phei's users: they learn nothing from phei.
	case res.Accepted:
		if _, err := d.api.send(ctx, reaction(f.to, f.msgID, "✅")); err != nil {
			logf("could not react: %v", err)
		}
	case res.Status == "answered":
		d.say(ctx, f.to, fmt.Sprintf("This was already answered by %s via %s: %s", res.AnsweredBy, res.AnsweredVia, display(del, res.Value)), f.msgID)
	case res.Status == "expired" || res.Status == "cancelled":
		d.say(ctx, f.to, "This question is closed.", f.msgID)
	default:
		s := "phei did not take that: " + strings.TrimPrefix(res.Error, "invalid answer: ")
		if del != nil && del.Kind != driver.KindChoice {
			s += "\n" + howToReply(*del)
		}
		d.say(ctx, f.to, s, f.msgID)
	}
}

func (d *Driver) Update(context.Context, string, driver.Delivery) error { return nil }

func (d *Driver) Answers(context.Context) (<-chan driver.Answer, error) { return nil, nil }

// logf writes to stderr, which phei logs as the plugin's output.
func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "whatsapp: "+format+"\n", args...) }

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// The webhook's payload, as much of it as phei reads.
type notification struct {
	Entry []struct {
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Metadata struct {
					PhoneNumberID string `json:"phone_number_id"`
				} `json:"metadata"`
				Messages []message `json:"messages"`
				Statuses []status  `json:"statuses"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type message struct {
	From      string `json:"from"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Text      struct {
		Body string `json:"body"`
	} `json:"text"`
	Context struct {
		ID string `json:"id"`
	} `json:"context"`
	Interactive struct {
		Type        string `json:"type"`
		ButtonReply struct {
			ID string `json:"id"`
		} `json:"button_reply"`
		ListReply struct {
			ID string `json:"id"`
		} `json:"list_reply"`
	} `json:"interactive"`
	Reaction struct {
		MessageID string `json:"message_id"`
		Emoji     string `json:"emoji"`
	} `json:"reaction"`
}

type status struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	RecipientID string `json:"recipient_id"`
	Errors      []struct {
		Code  int    `json:"code"`
		Title string `json:"title"`
	} `json:"errors"`
}
