package slack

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

// Config is the drivers.slack section of phei's config.
type Config struct {
	// BotToken (xoxb-…) posts and edits messages; AppToken (xapp-…, with
	// connections:write) opens the Socket Mode connection. The *_env
	// variants name environment variables holding them.
	BotToken    string `json:"bot_token"`
	BotTokenEnv string `json:"bot_token_env"`
	AppToken    string `json:"app_token"`
	AppTokenEnv string `json:"app_token_env"`
	// APIURL is the Web API base, for tests.
	APIURL string `json:"api_url"`
}

// Driver serves the slack channel.
type Driver struct {
	// HTTP is the client for Slack; nil means a default.
	HTTP *http.Client
	// Backoff is the first wait before reconnecting; zero means a second.
	Backoff time.Duration
	// ModalWait is how long a form submission waits for phei before the
	// form closes and any problem is posted instead; zero means 2.5s
	// (Slack allows three).
	ModalWait time.Duration

	api *api

	mu        sync.Mutex
	questions map[string]*question // question id →
	byTS      map[string]*question // channel/ts → (the question's message)
	dms       map[string]bool      // the app's DM channels
	pending   map[string]*pending  // token → what awaits phei's result
	seen      map[string]time.Time
	answers   chan driver.Answer
}

type question struct {
	d           driver.Delivery
	channel, ts string
	closed      bool
}

// pending is an answer awaiting phei's result, and how to tell the person.
type pending struct {
	kind            string // click, modal, reply
	channel, user   string
	threadTS, msgTS string
	ack             ackFunc // modal: the submission's ack
	block           string  // modal: where to show an error
	mu              sync.Mutex
	acked           bool
	at              time.Time
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:    "slack",
		Version: "0.1.0",
		Capabilities: driver.Capabilities{
			Buttons: true, FreeText: true, Forms: true, Threads: true, EditInPlace: true, Secure: true,
		},
	}, nil
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("slack: %w", err)
	}
	if c.BotTokenEnv != "" {
		c.BotToken = os.Getenv(c.BotTokenEnv)
	}
	if c.AppTokenEnv != "" {
		c.AppToken = os.Getenv(c.AppTokenEnv)
	}
	if c.BotToken == "" || c.AppToken == "" {
		return errors.New("slack: bot_token and app_token (or their _env) are required")
	}
	if c.APIURL == "" {
		c.APIURL = "https://slack.com/api"
	}
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.api = &api{http: hc, base: strings.TrimSuffix(c.APIURL, "/"), bot: c.BotToken, app: c.AppToken}
	if d.questions == nil {
		d.questions, d.byTS, d.dms = map[string]*question{}, map[string]*question{}, map[string]bool{}
		d.pending, d.seen = map[string]*pending{}, map[string]time.Time{}
	}
	return nil
}

func (d *Driver) HandleInbound(context.Context, driver.InboundRequest) (driver.InboundResponse, error) {
	return driver.InboundResponse{Status: http.StatusNotFound}, nil
}

// Refs are "<channel>|<ts>|<question or run id>".
func parseRef(s string) (channel, ts, item string, err error) {
	p := strings.Split(s, "|")
	if len(p) != 3 {
		return "", "", "", fmt.Errorf("not a slack ref: %q", s)
	}
	return p[0], p[1], p[2], nil
}

func blocksFor(del driver.Delivery) (string, []any) {
	if del.Event == driver.EventAsk {
		return questionBlocks(del)
	}
	return runBlocks(del)
}

func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	if del.Recipient == "" {
		return "", errors.New("slack: the user has no slack address (member id)")
	}
	text, blocks := blocksFor(del)
	channel, ts, err := d.api.post(ctx, del.Recipient, text, blocks, "")
	if err != nil {
		return "", fmt.Errorf("slack: %w", err)
	}
	d.mu.Lock()
	d.dms[channel] = true
	if del.Event == driver.EventAsk {
		q := &question{d: del, channel: channel, ts: ts}
		d.questions[del.QuestionID], d.byTS[channel+"/"+ts] = q, q
	}
	d.mu.Unlock()
	return channel + "|" + ts + "|" + del.QuestionID + del.RunID, nil
}

func (d *Driver) Update(ctx context.Context, ref string, del driver.Delivery) error {
	channel, ts, _, err := parseRef(ref)
	if err != nil {
		return err
	}
	text, blocks := blocksFor(del)
	return d.api.update(ctx, channel, ts, text, blocks)
}

func (d *Driver) Close(ctx context.Context, ref string, c driver.Close) error {
	channel, ts, item, err := parseRef(ref)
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
	text, blocks := settledBlocks(del, item, c)
	return d.api.update(ctx, channel, ts, text, blocks)
}

// Answers follows Socket Mode until ctx ends, reconnecting as needed.
func (d *Driver) Answers(ctx context.Context) (<-chan driver.Answer, error) {
	ch := make(chan driver.Answer)
	d.mu.Lock()
	d.answers = ch
	a := d.api
	d.mu.Unlock()
	go func() {
		defer close(ch)
		first := d.Backoff
		if first == 0 {
			first = time.Second
		}
		wait := first
		for ctx.Err() == nil {
			err := socketRun(ctx, a, 30*time.Second, func() { wait = first }, func(env envelope, ack ackFunc) { d.handle(ctx, env, ack) })
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errSocketAuth) {
				wait = time.Minute
			}
			logf("socket mode connection lost: %v (retrying in %s)", err, wait)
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
func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "slack: "+format+"\n", args...) }

// interaction is a block_actions or view_submission payload.
type interaction struct {
	Type      string `json:"type"`
	TriggerID string `json:"trigger_id"`
	User      struct {
		ID string `json:"id"`
	} `json:"user"`
	Container struct {
		ChannelID string `json:"channel_id"`
		MessageTS string `json:"message_ts"`
	} `json:"container"`
	Actions []struct {
		ActionID       string `json:"action_id"`
		BlockID        string `json:"block_id"`
		Value          string `json:"value"`
		SelectedOption *struct {
			Value string `json:"value"`
		} `json:"selected_option"`
	} `json:"actions"`
	View struct {
		CallbackID      string `json:"callback_id"`
		PrivateMetadata string `json:"private_metadata"`
		State           struct {
			Values map[string]map[string]stateValue `json:"values"`
		} `json:"state"`
	} `json:"view"`
}

type stateValue struct {
	Value          *string `json:"value"`
	SelectedOption *struct {
		Value string `json:"value"`
	} `json:"selected_option"`
	SelectedOptions []struct {
		Value string `json:"value"`
	} `json:"selected_options"`
}

func (d *Driver) handle(ctx context.Context, env envelope, ack ackFunc) {
	switch env.Type {
	case "events_api":
		_ = ack(nil)
		var p struct {
			EventID string       `json:"event_id"`
			Event   slackMessage `json:"event"`
		}
		if json.Unmarshal(env.Payload, &p) == nil && p.Event.Type == "message" {
			d.onMessage(ctx, p.EventID, p.Event)
		}
	case "interactive":
		var in interaction
		if json.Unmarshal(env.Payload, &in) != nil {
			_ = ack(nil)
			return
		}
		switch in.Type {
		case "block_actions":
			_ = ack(nil)
			d.onAction(ctx, in)
		case "view_submission":
			d.onSubmit(ctx, in, ack) // acks once phei has answered
		default:
			_ = ack(nil)
		}
	default:
		_ = ack(nil)
	}
}

// emit hands an answer to phei and keeps p for its result.
func (d *Driver) emit(ctx context.Context, a driver.Answer, p *pending) {
	a.Token = newToken()
	p.at = time.Now()
	d.mu.Lock()
	for t, old := range d.pending {
		if time.Since(old.at) > 10*time.Minute {
			delete(d.pending, t)
		}
	}
	d.pending[a.Token] = p
	ch := d.answers
	d.mu.Unlock()
	// Never block the socket's read loop on phei.
	go func() {
		select {
		case ch <- a:
		case <-ctx.Done():
		}
	}()
}

func (d *Driver) onAction(ctx context.Context, in interaction) {
	if len(in.Actions) == 0 {
		return
	}
	act := in.Actions[0]
	qid, ok := strings.CutPrefix(act.BlockID, blockPrefix)
	if !ok || act.ActionID == actLink {
		return
	}
	p := &pending{kind: "click", channel: in.Container.ChannelID, user: in.User.ID, threadTS: in.Container.MessageTS}
	var value json.RawMessage
	switch {
	case act.ActionID == actYes || act.ActionID == actNo:
		value = json.RawMessage(fmt.Sprint(act.ActionID == actYes))
	case strings.HasPrefix(act.ActionID, actOption):
		value, _ = json.Marshal(act.Value)
	case act.ActionID == actSelect && act.SelectedOption != nil:
		value, _ = json.Marshal(act.SelectedOption.Value)
	case act.ActionID == actOpen:
		d.mu.Lock()
		var del *driver.Delivery
		kind := ""
		if q, known := d.questions[qid]; known {
			del, kind = &q.d, q.d.Kind
		}
		d.mu.Unlock()
		m := meta{Question: qid, Kind: kind, Channel: in.Container.ChannelID, TS: in.Container.MessageTS}
		if err := d.api.openView(ctx, in.TriggerID, modal(del, m)); err != nil {
			logf("could not open the answer form: %v", err)
		}
		return
	default:
		return
	}
	d.emit(ctx, driver.Answer{QuestionID: qid, Identity: in.User.ID, Value: value}, p)
}

func (d *Driver) onSubmit(ctx context.Context, in interaction, ack ackFunc) {
	var m meta
	if in.View.CallbackID != modalID || json.Unmarshal([]byte(in.View.PrivateMetadata), &m) != nil || m.Question == "" {
		_ = ack(nil)
		return
	}
	vals := in.View.State.Values
	str := func(block string) (string, bool) {
		v, ok := vals[block][inValue]
		switch {
		case !ok:
			return "", false
		case v.Value != nil:
			return *v.Value, true
		case v.SelectedOption != nil:
			return v.SelectedOption.Value, true
		case v.SelectedOptions != nil:
			return fmt.Sprint(len(v.SelectedOptions) > 0), true
		}
		return "", true
	}
	a := driver.Answer{QuestionID: m.Question, Identity: in.User.ID}
	first := inAnswer
	if len(m.Types) > 0 {
		out := map[string]any{}
		for name, typ := range m.Types {
			s, ok := str(inField + name)
			if !ok {
				continue
			}
			if typ == "boolean" && s == "" {
				s = "false"
			}
			v, ok, err := driver.Field{Name: name, Title: name, Type: typ}.Parse(s)
			if err != nil {
				_ = ack(map[string]any{"response_action": "errors", "errors": map[string]string{inField + name: err.Error()}})
				return
			}
			if ok {
				out[name] = v
			}
			first = inField + name
		}
		a.Value, _ = json.Marshal(out)
	} else {
		s, _ := str(inAnswer)
		if m.Kind == driver.KindText {
			a.Value, _ = json.Marshal(strings.TrimSpace(s))
		} else {
			a.Text = s // a form as JSON, or a question the plugin forgot
		}
	}
	p := &pending{kind: "modal", channel: m.Channel, user: in.User.ID, threadTS: m.TS, ack: ack, block: first}
	d.emit(ctx, a, p)
	wait := d.ModalWait
	if wait == 0 {
		wait = 2500 * time.Millisecond
	}
	// Slack wants the ack within three seconds; close the form in time even
	// if phei is slow, and report any problem in the chat then.
	time.AfterFunc(wait, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.acked {
			p.acked = true
			_ = ack(nil)
		}
	})
}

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

// onMessage takes a person's message in the app's DM as an answer: in a
// question's thread, or the only open question's.
func (d *Driver) onMessage(ctx context.Context, eventID string, m slackMessage) {
	if m.ChannelType != "im" || m.Subtype != "" || m.BotID != "" || m.User == "" || strings.TrimSpace(m.Text) == "" {
		return
	}
	key := cmpOr(eventID, m.Channel+"/"+m.TS)
	d.mu.Lock()
	if _, dup := d.seen[key]; dup {
		d.mu.Unlock()
		return
	}
	now := time.Now()
	d.seen[key] = now
	for k, at := range d.seen {
		if now.Sub(at) > time.Hour {
			delete(d.seen, k)
		}
	}
	d.mu.Unlock()

	qid, thread := d.questionFor(ctx, m)
	if qid == "" {
		return
	}
	d.emit(ctx, driver.Answer{QuestionID: qid, Identity: m.User, Text: m.Text},
		&pending{kind: "reply", channel: m.Channel, user: m.User, threadTS: thread, msgTS: m.TS})
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (d *Driver) questionFor(ctx context.Context, m slackMessage) (qid, thread string) {
	if m.ThreadTS != "" && m.ThreadTS != m.TS {
		d.mu.Lock()
		q, ok := d.byTS[m.Channel+"/"+m.ThreadTS]
		d.mu.Unlock()
		if ok {
			return q.d.QuestionID, m.ThreadTS
		}
		// Not one we remember (the plugin restarted): read the parent.
		parent, err := d.api.message(ctx, m.Channel, m.ThreadTS)
		if err != nil || parent.BotID == "" {
			return "", ""
		}
		// The marker is the last one in the blocks; agent text before it,
		// or in the fallback text, may carry a fake one.
		where := string(parent.Blocks)
		if len(parent.Blocks) == 0 {
			where = parent.Text
		}
		if sub := lastMarker(where); sub != "" {
			return sub, m.ThreadTS
		}
		return "", ""
	}
	d.mu.Lock()
	var open []*question
	for _, q := range d.questions {
		if q.channel == m.Channel && !q.closed {
			open = append(open, q)
		}
	}
	dm := d.dms[m.Channel]
	d.mu.Unlock()
	switch {
	case len(open) == 1:
		return open[0].d.QuestionID, open[0].ts
	case len(open) > 1:
		d.say(ctx, m.Channel, "", "Several questions are open; please reply in the thread of the one you are answering, or use its buttons.")
	case dm:
		d.say(ctx, m.Channel, "", "No question is open here right now. I only pass on answers to your agents' questions.")
	}
	return "", ""
}

func (d *Driver) say(ctx context.Context, channel, thread, text string) {
	if _, _, err := d.api.post(ctx, channel, text, nil, thread); err != nil {
		logf("could not reply: %v", err)
	}
}

// CompleteInbound tells the person how phei took their answer.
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
	var problem string
	switch {
	case res.Accepted:
	case res.Status == "answered":
		problem = fmt.Sprintf("This was already answered by %s via %s: %s", esc(res.AnsweredBy), res.AnsweredVia, display(del, res.Value))
	case res.Status == "expired" || res.Status == "cancelled":
		problem = "This question is closed."
	default:
		problem = "phei did not take that: " + esc(strings.TrimPrefix(res.Error, "invalid answer: "))
	}
	if p.kind == "modal" {
		p.mu.Lock()
		if !p.acked {
			p.acked = true
			var payload any
			if problem != "" {
				payload = map[string]any{"response_action": "errors", "errors": map[string]string{p.block: problem}}
			}
			_ = p.ack(payload)
			p.mu.Unlock()
			return driver.InboundResponse{}, nil
		}
		p.mu.Unlock() // the form closed already: report in the chat
	}
	switch {
	case problem == "" && p.kind == "reply":
		if err := d.api.react(ctx, p.channel, p.msgTS, "white_check_mark"); err != nil {
			logf("could not react: %v", err)
		}
	case problem == "":
	case p.kind == "reply":
		d.say(ctx, p.channel, p.threadTS, problem)
	default:
		if err := d.api.ephemeral(ctx, p.channel, p.user, problem, ""); err != nil {
			logf("could not tell %s: %v", p.user, err)
		}
	}
	return driver.InboundResponse{}, nil
}

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
