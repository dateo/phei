// Package signal is the phei driver for Signal, through the JSON-RPC
// daemon of signal-cli (https://github.com/AsamK/signal-cli) in HTTP mode,
// registered with a number of phei's own.
//
// Questions and runs are messages from that number, edited in place while
// Signal allows. People answer by replying: quoting the question, or just
// writing when only one question is open; a yes/no question also takes a
// 👍 or 👎 reaction.
package signal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// Config is the drivers.signal section of phei's config.
type Config struct {
	// URL is signal-cli's HTTP daemon (daemon --http); default
	// http://127.0.0.1:8080.
	URL string `json:"url"`
	// Account is phei's number, e.g. +4915112345678. It is required when
	// the daemon serves several accounts, and lets phei quote its own
	// messages.
	Account string `json:"account"`
}

// Signal lets a message be edited a limited number of times within a
// limited time. Progress edits are spaced out, a minute after the first
// edit, then two, four, … so a long run still shows progress hours in, and
// stop a little before the limit, so the end and the answer still fit;
// after it, those come as new messages quoting the original.
const (
	maxEdits      = 10
	progressEdits = 7
	editWindow    = 24 * time.Hour
)

// Driver serves the signal channel.
type Driver struct {
	// HTTP is the client for signal-cli; nil means a default.
	HTTP *http.Client
	// Backoff is the first wait before reconnecting; it doubles up to a
	// minute. Zero means a second.
	Backoff time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	cfg Config
	c   *client

	mu         sync.Mutex
	questions  map[string]*question  // question id → question
	byTS       map[int64]*question   // question message timestamp → question
	edits      map[string]edits      // "<recipient>|<timestamp>" → edits made
	recipients map[string]bool       // everyone phei wrote to
	pending    map[string]pendingAns // token → the reply awaiting phei
	seen       map[string]time.Time  // messages handled
	answers    chan driver.Answer
}

type question struct {
	d         driver.Delivery
	recipient string
	ts        int64
	closed    bool
}

type edits struct {
	n    int
	last time.Time
}

type pendingAns struct {
	to string // who to tell how it went
	ts int64  // their message, 0 for a reaction
	at time.Time
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:    "signal",
		Version: "0.1.0",
		// End-to-end encrypted: questions marked sensitive may go here.
		Capabilities: driver.Capabilities{FreeText: true, Forms: true, EditInPlace: true, Secure: true},
	}, nil
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("signal: %w", err)
	}
	if c.URL == "" {
		c.URL = "http://127.0.0.1:8080"
	}
	if u, err := url.Parse(c.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("signal: url %q is not an http(s) URL", c.URL)
	}
	c.URL = strings.TrimSuffix(c.URL, "/")
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	stream := *hc
	stream.Timeout = 0
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = c
	d.c = &client{http: hc, stream: &stream, base: c.URL, account: c.Account}
	if d.questions == nil {
		d.questions, d.byTS, d.edits = map[string]*question{}, map[int64]*question{}, map[string]edits{}
		d.recipients, d.pending, d.seen = map[string]bool{}, map[string]pendingAns{}, map[string]time.Time{}
	}
	return nil
}

func (d *Driver) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Refs are "<recipient>|<message timestamp>|<question or run id>".
func ref(to string, ts int64, item string) string {
	return to + "|" + strconv.FormatInt(ts, 10) + "|" + item
}

func parseRef(s string) (to string, ts int64, item string, err error) {
	p := strings.Split(s, "|")
	if len(p) == 3 {
		if ts, err = strconv.ParseInt(p[1], 10, 64); err == nil {
			return p[0], ts, p[2], nil
		}
	}
	return "", 0, "", fmt.Errorf("not a signal ref: %q", s)
}

func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	to := strings.TrimSpace(del.Recipient)
	if to == "" {
		return "", errors.New("signal: the user has no signal address (number)")
	}
	ts, err := d.c.send(ctx, to, render(del), 0, 0, "")
	if err != nil {
		return "", fmt.Errorf("signal: %w", err)
	}
	d.mu.Lock()
	d.recipients[strings.ToLower(to)] = true
	if del.Event == driver.EventAsk {
		q := &question{d: del, recipient: to, ts: ts}
		d.questions[del.QuestionID], d.byTS[ts] = q, q
	}
	d.mu.Unlock()
	return ref(to, ts, del.QuestionID+del.RunID), nil
}

func (d *Driver) Update(ctx context.Context, r string, del driver.Delivery) error {
	to, ts, _, err := parseRef(r)
	if err != nil {
		return err
	}
	return d.edit(ctx, to, ts, render(del), del.Event == driver.EventEnd)
}

func (d *Driver) Close(ctx context.Context, r string, c driver.Close) error {
	to, ts, item, err := parseRef(r)
	if err != nil || !strings.HasPrefix(item, "q_") {
		return err // a run's last Update already shows how it ended
	}
	d.mu.Lock()
	var del *driver.Delivery
	if q, ok := d.questions[item]; ok {
		q.closed = true
		del = &q.d
	}
	d.mu.Unlock()
	return d.edit(ctx, to, ts, renderSettled(del, item, c), true)
}

// edit replaces the message sent to to at ts while Signal allows. Past
// that, an important text comes as a new message quoting the original,
// and progress is dropped.
func (d *Driver) edit(ctx context.Context, to string, ts int64, text string, important bool) error {
	key := to + "|" + strconv.FormatInt(ts, 10)
	now := d.now()
	d.mu.Lock()
	e := d.edits[key]
	for k := range d.edits {
		if _, t, _, err := parseRef(k + "|x"); err == nil && now.Sub(time.UnixMilli(t)) > editWindow {
			delete(d.edits, k)
		}
	}
	d.mu.Unlock()
	ok := e.n < maxEdits
	if !important {
		ok = e.n < progressEdits && (e.n == 0 || now.Sub(e.last) >= time.Minute<<(e.n-1))
	}
	if ok && now.Sub(time.UnixMilli(ts)) < editWindow {
		_, err := d.c.send(ctx, to, text, ts, 0, "")
		if err == nil {
			d.mu.Lock()
			d.edits[key] = edits{n: e.n + 1, last: now}
			d.mu.Unlock()
			return nil
		}
		if !important {
			return fmt.Errorf("signal: %w", err)
		}
		logf("could not edit a message to %s (%v); sending a new one", to, err)
	} else if !important {
		return nil
	}
	if _, err := d.c.send(ctx, to, text, 0, ts, d.cfg.Account); err != nil {
		return fmt.Errorf("signal: %w", err)
	}
	return nil
}

// Answers follows the messages phei's number receives until ctx ends,
// reconnecting as needed, and turns replies to questions into answers.
func (d *Driver) Answers(ctx context.Context) (<-chan driver.Answer, error) {
	ch := make(chan driver.Answer)
	d.mu.Lock()
	d.answers = ch
	c := d.c
	d.mu.Unlock()
	go func() {
		defer close(ch)
		wait := d.Backoff
		if wait == 0 {
			wait = time.Second
		}
		first := wait
		var last string
		for ctx.Err() == nil {
			var err error
			last, err = c.events(ctx, last, func() { wait = first }, func(ev event) { d.onEvent(ctx, ev) })
			if ctx.Err() != nil {
				return
			}
			logf("event stream ended: %v (reconnecting in %s)", err, wait)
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
func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "signal: "+format+"\n", args...) }

var markerPattern = regexp.MustCompile(`phei (q_[0-9A-Za-z]+)\s*$`)

// onEvent handles one message to phei's number.
func (d *Driver) onEvent(ctx context.Context, ev event) {
	env := ev.Envelope
	if env == nil || env.DataMessage == nil || env.DataMessage.GroupInfo != nil {
		return // receipts, typing, sync messages, groups
	}
	dm := env.DataMessage
	number, uuid := env.SourceNumber, env.SourceUUID
	if number == "" && uuid == "" {
		number = env.Source
	}
	from := number
	if from == "" {
		from = uuid
	}
	if from == "" || from == d.cfg.Account {
		return
	}
	ts := dm.Timestamp
	if ts == 0 {
		ts = env.Timestamp
	}
	now := d.now()
	d.mu.Lock()
	key := from + "|" + strconv.FormatInt(ts, 10)
	if _, dup := d.seen[key]; dup {
		d.mu.Unlock()
		return
	}
	d.seen[key] = now
	for k, at := range d.seen {
		if now.Sub(at) > time.Hour {
			delete(d.seen, k)
		}
	}
	d.mu.Unlock()

	var qid, identity, text string
	if r := dm.Reaction; r != nil {
		if r.IsRemove {
			return
		}
		d.mu.Lock()
		q, ok := d.byTS[r.TargetSentTimestamp]
		d.mu.Unlock()
		if !ok || !matches(q.recipient, number, uuid) {
			return
		}
		qid, identity, text, ts = q.d.QuestionID, q.recipient, r.Emoji, 0
	} else {
		if dm.Message == nil || strings.TrimSpace(*dm.Message) == "" {
			return
		}
		text = *dm.Message
		var q *question
		if qid, q = d.questionFor(ctx, from, number, uuid, dm); qid == "" {
			return
		}
		// phei knows the user by the form of address it wrote to, number
		// or uuid; a quote proves nothing, since anyone can make one up.
		identity = from
		if q != nil && matches(q.recipient, number, uuid) {
			identity = q.recipient
		}
	}

	tok := newToken()
	d.mu.Lock()
	for t, p := range d.pending {
		if now.Sub(p.at) > 10*time.Minute {
			delete(d.pending, t)
		}
	}
	d.pending[tok] = pendingAns{to: from, ts: ts, at: now}
	ch := d.answers
	d.mu.Unlock()
	select {
	case ch <- driver.Answer{QuestionID: qid, Identity: identity, Text: text, Token: tok}:
	case <-ctx.Done():
	}
}

// matches says whether a recipient phei wrote to is the sender.
func matches(recipient, number, uuid string) bool {
	return recipient != "" && (recipient == number || strings.EqualFold(recipient, uuid))
}

// questionFor finds the question a message answers: the one it quotes, or
// the sender's only open one. It returns "" when the message answers
// nothing, after telling the person why if they likely meant to.
func (d *Driver) questionFor(ctx context.Context, from, number, uuid string, dm *dataMessage) (string, *question) {
	if qt := dm.Quote; qt != nil {
		d.mu.Lock()
		q, ok := d.byTS[qt.ID]
		d.mu.Unlock()
		if ok {
			return q.d.QuestionID, q
		}
		// Not one we remember (phei restarted): the quoted text names it.
		if m := markerPattern.FindStringSubmatch(qt.Text); m != nil {
			return m[1], nil
		}
	}
	d.mu.Lock()
	var open []*question
	for _, q := range d.questions {
		if !q.closed && matches(q.recipient, number, uuid) {
			open = append(open, q)
		}
	}
	known := d.recipients[strings.ToLower(number)] || d.recipients[strings.ToLower(uuid)]
	d.mu.Unlock()
	switch {
	case len(open) == 1:
		return open[0].d.QuestionID, open[0]
	case len(open) > 1:
		d.say(ctx, from, "Several questions are open; please reply to the one you are answering (swipe it to reply).", dm.Timestamp)
	case known:
		d.say(ctx, from, "No question is open right now. I only pass on answers to your agents' questions.", dm.Timestamp)
	}
	return "", nil
}

// say writes to someone, quoting their message at ts if not 0.
func (d *Driver) say(ctx context.Context, to, text string, ts int64) {
	if _, err := d.c.send(ctx, to, text, 0, ts, to); err != nil {
		logf("could not reply to %s: %v", to, err)
	}
}

// CompleteInbound tells the person how phei took their reply: a ✅ on it,
// or why not, quoting it.
func (d *Driver) CompleteInbound(ctx context.Context, token string, results []driver.AnswerResult) (driver.InboundResponse, error) {
	d.mu.Lock()
	p, ok := d.pending[token]
	delete(d.pending, token)
	var del *driver.Delivery
	if ok && len(results) > 0 {
		if q, known := d.questions[results[0].QuestionID]; known {
			del = &q.d
		}
	}
	d.mu.Unlock()
	if !ok || len(results) == 0 {
		return driver.InboundResponse{}, nil
	}
	res := results[0]
	switch {
	case strings.HasPrefix(res.Error, "forbidden"):
		// Not one of phei's users: anyone can write to the number, and
		// they learn nothing from phei.
	case res.Accepted:
		if p.ts != 0 {
			if err := d.c.react(ctx, p.to, "✅", p.to, p.ts); err != nil {
				logf("could not react: %v", err)
			}
		}
	case res.Status == "answered":
		d.say(ctx, p.to, fmt.Sprintf("This was already answered by %s via %s: %s", res.AnsweredBy, res.AnsweredVia, display(del, res.Value)), p.ts)
	case res.Status == "expired" || res.Status == "cancelled":
		d.say(ctx, p.to, "This question is closed.", p.ts)
	default:
		text := "phei did not take that: " + strings.TrimPrefix(res.Error, "invalid answer: ")
		if del != nil && del.Kind != driver.KindChoice {
			text += "\n" + howToReply(*del)
		}
		d.say(ctx, p.to, text, p.ts)
	}
	return driver.InboundResponse{}, nil
}

func (d *Driver) HandleInbound(context.Context, driver.InboundRequest) (driver.InboundResponse, error) {
	return driver.InboundResponse{Status: http.StatusNotFound}, nil
}

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
