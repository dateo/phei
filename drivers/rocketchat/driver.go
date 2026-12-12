package rocketchat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dateo/phei/pkg/driver"
)

// Config is the drivers.rocketchat section of phei's config.
type Config struct {
	// ServerURL is the Rocket.Chat server, e.g. https://chat.example.com.
	ServerURL string `json:"server_url"`
	// UserID and Token are the bot user's id and a personal access token
	// of it; TokenEnv names an environment variable holding the token.
	UserID   string `json:"user_id"`
	Token    string `json:"token"`
	TokenEnv string `json:"token_env"`
}

// Driver serves the rocketchat channel.
type Driver struct {
	// HTTP is the client for Rocket.Chat; nil means a default.
	HTTP *http.Client
	// Backoff is the first wait before reconnecting; it doubles up to a
	// minute. Zero means a second.
	Backoff time.Duration

	cfg  Config
	rest *rest
	rt   *realtime

	mu        sync.Mutex
	rooms     map[string]string     // address → DM room
	byUserID  map[string]bool       // users whose address is their user id
	dms       map[string]bool       // rooms that are our DMs
	questions map[string]*question  // question message id → question
	byID      map[string]*question  // question id → question
	pending   map[string]pendingAns // token → the reply awaiting phei
	seen      map[string]time.Time  // message ids handled
	answers   chan driver.Answer
}

type question struct {
	d      driver.Delivery
	rid    string
	msgID  string
	closed bool
}

type pendingAns struct {
	rid, msgID, thread string
	at                 time.Time
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:    "rocketchat",
		Version: "0.1.0",
		// Self-hosted chat: questions marked sensitive may go here.
		Capabilities: driver.Capabilities{FreeText: true, Forms: true, Threads: true, EditInPlace: true, Secure: true},
	}, nil
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("rocketchat: %w", err)
	}
	if c.TokenEnv != "" {
		c.Token = os.Getenv(c.TokenEnv)
	}
	c.ServerURL = strings.TrimSuffix(c.ServerURL, "/")
	if c.ServerURL == "" || c.UserID == "" || c.Token == "" {
		return errors.New("rocketchat: server_url, user_id and token (or token_env) are required")
	}
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = c
	d.rest = &rest{http: hc, base: c.ServerURL, userID: c.UserID, token: c.Token}
	d.rt = &realtime{url: wsURL(c.ServerURL), token: c.Token, idle: 90 * time.Second}
	if d.rooms == nil {
		d.rooms, d.dms, d.byUserID = map[string]string{}, map[string]bool{}, map[string]bool{}
		d.questions, d.byID = map[string]*question{}, map[string]*question{}
		d.pending, d.seen = map[string]pendingAns{}, map[string]time.Time{}
	}
	return nil
}

// Refs are "<room>|<message>|<question or run id>".
func ref(rid, msgID, item string) string { return rid + "|" + msgID + "|" + item }

func parseRef(s string) (rid, msgID, item string, err error) {
	p := strings.Split(s, "|")
	if len(p) != 3 {
		return "", "", "", fmt.Errorf("not a rocketchat ref: %q", s)
	}
	return p[0], p[1], p[2], nil
}

// An address is a username, or "id:" and a user id. A username can be
// changed by its user, and someone else can then take it; a user id cannot.
const idPrefix = "id:"

// room is the DM with the person at addr. For a user id it looks up their
// username, since dm.create takes only usernames, and marks their replies
// to be named by the id (see identity).
func (d *Driver) room(ctx context.Context, addr string) (string, error) {
	d.mu.Lock()
	rid := d.rooms[addr]
	d.mu.Unlock()
	if rid != "" {
		return rid, nil
	}
	username := addr
	userID, byID := strings.CutPrefix(addr, idPrefix)
	if byID {
		var err error
		if username, err = d.rest.username(ctx, userID); err != nil {
			return "", fmt.Errorf("rocketchat: look up user %s: %w", userID, err)
		}
	}
	rid, err := d.rest.dm(ctx, username)
	if err != nil {
		return "", fmt.Errorf("rocketchat: open a DM with %s: %w", username, err)
	}
	d.mu.Lock()
	d.rooms[addr], d.dms[rid] = rid, true
	if byID {
		d.byUserID[userID] = true
	}
	d.mu.Unlock()
	return rid, nil
}

// identity names the author of a reply to phei as their address does: by
// user id for someone phei reaches by id, else by username. phei learns
// who that is when it sends them something, so until then (after a
// restart) a reply of theirs is named by username and does not count.
func (d *Driver) identity(u rcUser) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.byUserID[u.ID]:
		return idPrefix + u.ID
	case strings.HasPrefix(u.Username, idPrefix): // a username posing as an id
		return ""
	}
	return u.Username
}

func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	if del.Recipient == "" {
		return "", errors.New("rocketchat: the user has no rocketchat address (username or id:<user id>)")
	}
	rid, err := d.room(ctx, del.Recipient)
	if err != nil {
		return "", err
	}
	id, err := d.rest.send(ctx, rid, "", render(del))
	if err != nil {
		return "", fmt.Errorf("rocketchat: %w", err)
	}
	if del.Event == driver.EventAsk {
		d.remember(del, rid, id)
	}
	return ref(rid, id, del.QuestionID+del.RunID), nil
}

func (d *Driver) remember(del driver.Delivery, rid, msgID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	q := &question{d: del, rid: rid, msgID: msgID}
	d.questions[msgID], d.byID[del.QuestionID] = q, q
}

func (d *Driver) Update(ctx context.Context, r string, del driver.Delivery) error {
	rid, msgID, _, err := parseRef(r)
	if err != nil {
		return err
	}
	return d.rest.update(ctx, rid, msgID, render(del))
}

func (d *Driver) Close(ctx context.Context, r string, c driver.Close) error {
	rid, msgID, item, err := parseRef(r)
	if err != nil || !strings.HasPrefix(item, "q_") {
		return err // a run's last Update already shows how it ended
	}
	d.mu.Lock()
	var del *driver.Delivery
	if q, ok := d.byID[item]; ok {
		q.closed = true
		del = &q.d
	}
	d.mu.Unlock()
	return d.rest.update(ctx, rid, msgID, renderSettled(del, item, c))
}

func (d *Driver) HandleInbound(context.Context, driver.InboundRequest) (driver.InboundResponse, error) {
	return driver.InboundResponse{Status: http.StatusNotFound}, nil
}

// Answers follows the bot's messages until ctx ends, reconnecting as
// needed, and turns replies to questions into answers.
func (d *Driver) Answers(ctx context.Context) (<-chan driver.Answer, error) {
	ch := make(chan driver.Answer)
	d.mu.Lock()
	d.answers = ch
	rt := d.rt
	d.mu.Unlock()
	go func() {
		defer close(ch)
		wait := d.Backoff
		if wait == 0 {
			wait = time.Second
		}
		first := wait
		for ctx.Err() == nil {
			err := rt.run(ctx, func() { wait = first }, func(m rcMessage) { d.onMessage(ctx, m) })
			if ctx.Err() != nil {
				return
			}
			logf("realtime connection lost: %v (retrying in %s)", err, wait)
			if errors.Is(err, errLogin) {
				wait = time.Minute
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			wait = min(wait*2, time.Minute)
		}
	}()
	return ch, nil
}

// logf writes to stderr, which phei logs as the plugin's output.
func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "rocketchat: "+format+"\n", args...) }

var questionMarker = regexp.MustCompile("`phei (q_[0-9a-f]+)`")

// lastMarker is the question id of the last marker in s: phei puts its own
// at the end, after any text from the agent.
func lastMarker(s string) string {
	all := questionMarker.FindAllStringSubmatch(s, -1)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1][1]
}

// onMessage handles one message from any room the bot is in.
func (d *Driver) onMessage(ctx context.Context, m rcMessage) {
	if m.U.ID == d.cfg.UserID || m.T != "" || len(m.EditedAt) > 0 || strings.TrimSpace(m.Msg) == "" {
		return
	}
	d.mu.Lock()
	if _, dup := d.seen[m.ID]; dup {
		d.mu.Unlock()
		return
	}
	now := time.Now()
	d.seen[m.ID] = now
	for id, at := range d.seen {
		if now.Sub(at) > time.Hour {
			delete(d.seen, id)
		}
	}
	d.mu.Unlock()

	qid, thread := d.questionFor(ctx, m)
	if qid == "" {
		return
	}
	tok := newToken()
	d.mu.Lock()
	for t, p := range d.pending {
		if now.Sub(p.at) > 10*time.Minute {
			delete(d.pending, t)
		}
	}
	d.pending[tok] = pendingAns{rid: m.RID, msgID: m.ID, thread: thread, at: now}
	ch := d.answers
	d.mu.Unlock()
	select {
	case ch <- driver.Answer{QuestionID: qid, Identity: d.identity(m.U), Text: m.Msg, Token: tok}:
	case <-ctx.Done():
	}
}

// questionFor finds the question a message answers: the one whose thread
// it is in, or the only open one in a DM. It returns "" when the message
// answers nothing, after telling the person why if they likely meant to.
func (d *Driver) questionFor(ctx context.Context, m rcMessage) (qid, thread string) {
	if m.TMID != "" {
		d.mu.Lock()
		q, ok := d.questions[m.TMID]
		d.mu.Unlock()
		if ok {
			return q.d.QuestionID, m.TMID
		}
		// Not one we remember (phei restarted): ask the parent message.
		parent, err := d.rest.message(ctx, m.TMID)
		if err != nil || parent.U.ID != d.cfg.UserID {
			return "", ""
		}
		if sub := lastMarker(parent.Msg); sub != "" {
			return sub, m.TMID
		}
		return "", ""
	}
	d.mu.Lock()
	var open []*question
	for _, q := range d.questions {
		if q.rid == m.RID && !q.closed {
			open = append(open, q)
		}
	}
	dm := d.dms[m.RID]
	d.mu.Unlock()
	switch {
	case len(open) == 1:
		return open[0].d.QuestionID, open[0].msgID
	case len(open) > 1:
		d.say(ctx, m.RID, "", "Several questions are open; please reply in the thread of the one you are answering.")
	case dm:
		d.say(ctx, m.RID, "", "No question is open here right now. I only pass on answers to your agents' questions.")
	}
	return "", ""
}

func (d *Driver) say(ctx context.Context, rid, tmid, text string) {
	if _, err := d.rest.send(ctx, rid, tmid, text); err != nil {
		logf("could not reply: %v", err)
	}
}

// CompleteInbound tells the person how phei took their reply: a ✅ on it,
// or why not, in the question's thread.
func (d *Driver) CompleteInbound(ctx context.Context, token string, results []driver.AnswerResult) (driver.InboundResponse, error) {
	d.mu.Lock()
	p, ok := d.pending[token]
	delete(d.pending, token)
	var del *driver.Delivery
	if ok && len(results) > 0 {
		if q, known := d.byID[results[0].QuestionID]; known {
			del = &q.d
		}
	}
	d.mu.Unlock()
	if !ok || len(results) == 0 {
		return driver.InboundResponse{}, nil
	}
	res := results[0]
	switch {
	case res.Accepted:
		if err := d.rest.react(ctx, p.msgID, ":white_check_mark:"); err != nil {
			logf("could not react: %v", err)
		}
	case res.Status == "answered":
		d.say(ctx, p.rid, p.thread, fmt.Sprintf("This was already answered by %s via %s: %s", res.AnsweredBy, res.AnsweredVia, display(del, res.Value)))
	case res.Status == "expired" || res.Status == "cancelled":
		d.say(ctx, p.rid, p.thread, "This question is closed.")
	default:
		d.say(ctx, p.rid, p.thread, "phei did not take that: "+strings.TrimPrefix(res.Error, "invalid answer: "))
	}
	return driver.InboundResponse{}, nil
}

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
