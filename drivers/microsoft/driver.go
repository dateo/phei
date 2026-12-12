package microsoft

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dateo/phei/pkg/driver"
)

// Channel names, as routes use them.
const (
	ChannelTeams   = "teams"
	ChannelOutlook = "outlook"
)

// identityKey is the address key answers are matched on: a user's Entra
// object id, configured as their teams address, whichever client they
// clicked in.
const identityKey = ChannelTeams

// Driver serves the teams and outlook channels.
type Driver struct {
	// HTTP is the client for Microsoft's endpoints; nil means a default
	// with a timeout.
	HTTP *http.Client

	cfg    Config
	verify *verifier
	bot    *connector
	mail   *graph

	mu         sync.Mutex
	serviceURL string
	convs      map[string]string      // Entra object id → 1:1 conversation id
	questions  map[string]remembered  // question id → its ask delivery
	settled    map[string]settlement  // question id → how it ended
	pending    map[string]pendingTurn // defer token → the click awaiting phei
	swept      time.Time
}

type remembered struct {
	d  driver.Delivery
	at time.Time
}

type settlement struct {
	c  driver.Close
	at time.Time
}

type pendingTurn struct {
	question string
	channel  string
	at       time.Time
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:    "microsoft",
		Version: "0.1.0",
		Channels: []driver.Channel{
			{Name: ChannelTeams, Capabilities: driver.Capabilities{
				Buttons: true, FreeText: true, Forms: true, EditInPlace: true, Inbound: true, Secure: true,
			}},
			{Name: ChannelOutlook, Capabilities: driver.Capabilities{
				Buttons: true, FreeText: true, Forms: true, Inbound: true,
			}},
		},
	}, nil
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := c.parse(raw); err != nil {
		return fmt.Errorf("microsoft: %w", err)
	}
	base := d.HTTP
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = c
	d.serviceURL = c.ServiceURL
	d.verify = &verifier{openIDURL: c.OpenIDURL, issuer: c.TokenIssuer, audience: c.AppID, http: base}
	d.bot = &connector{http: newHTTP(&c, c.ConnectorScope, base), appID: c.AppID, name: c.BotName}
	d.mail = nil
	if c.outlook() {
		d.mail = &graph{http: newHTTP(&c, strings.TrimSuffix(c.GraphURL, "/v1.0")+"/.default", base), base: c.GraphURL}
	}
	if d.convs == nil {
		d.convs, d.questions, d.settled, d.pending = map[string]string{}, map[string]remembered{}, map[string]settlement{}, map[string]pendingTurn{}
	}
	return nil
}

func (d *Driver) Answers(context.Context) (<-chan driver.Answer, error) { return nil, nil }

// Refs are "<channel>|<item>" for mail and
// "teams|<serviceURL>|<conversation>|<activity>|<item>" for Teams, where
// item is the question or run id.
type msgRef struct {
	channel, serviceURL, conversation, activity, item string
}

func (r msgRef) String() string {
	if r.channel == ChannelTeams {
		return strings.Join([]string{r.channel, r.serviceURL, r.conversation, r.activity, r.item}, "|")
	}
	return r.channel + "|" + r.item
}

func parseRef(s string) (msgRef, error) {
	p := strings.Split(s, "|")
	switch {
	case len(p) == 5 && p[0] == ChannelTeams:
		return msgRef{p[0], p[1], p[2], p[3], p[4]}, nil
	case len(p) == 2 && p[0] == ChannelOutlook:
		return msgRef{channel: p[0], item: p[1]}, nil
	}
	return msgRef{}, fmt.Errorf("not a microsoft ref: %q", s)
}

func isQuestion(item string) bool { return strings.HasPrefix(item, "q_") }

func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	if del.Recipient == "" {
		return "", fmt.Errorf("%s: the user has no %s address", del.Channel, del.Channel)
	}
	if del.Event == driver.EventAsk {
		d.remember(del)
	}
	switch del.Channel {
	case ChannelTeams:
		return d.deliverTeams(ctx, del)
	case ChannelOutlook:
		return d.deliverMail(ctx, del)
	}
	return "", fmt.Errorf("microsoft serves no channel %q", del.Channel)
}

func (d *Driver) remember(del driver.Delivery) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.questions[del.QuestionID] = remembered{d: del, at: time.Now()}
	// Forget what is older than any question lives, once an hour.
	if time.Since(d.swept) > time.Hour {
		cutoff := time.Now().Add(-14 * 24 * time.Hour)
		for id, q := range d.questions {
			if q.at.Before(cutoff) {
				delete(d.questions, id)
			}
		}
		for id, s := range d.settled {
			if s.at.Before(cutoff) {
				delete(d.settled, id)
			}
		}
		d.swept = time.Now()
	}
}

func (d *Driver) question(id string) *driver.Delivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	if q, ok := d.questions[id]; ok {
		return &q.d
	}
	return nil
}

func cardFor(del driver.Delivery) card {
	if del.Event == driver.EventAsk {
		return questionCard(del)
	}
	return runCard(del)
}

func summary(del driver.Delivery) string {
	if del.Event == driver.EventAsk {
		return agent(del.Session) + " asks: " + firstLine(del.Text, 120)
	}
	return del.Title
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func cardActivity(c card, summary string) activity {
	return activity{Type: "message", Summary: summary, Attachments: []attachment{{ContentType: cardContentType, Content: c}}}
}

func (d *Driver) deliverTeams(ctx context.Context, del driver.Delivery) (string, error) {
	svc, conv, err := d.conversation(ctx, del.Recipient)
	if err != nil {
		return "", fmt.Errorf("teams: %w", err)
	}
	act := cardActivity(cardFor(del), summary(del))
	id, err := d.bot.sendActivity(ctx, svc, conv, act)
	if err != nil {
		// A cached conversation may be gone (app reinstalled): retry once
		// with a fresh one.
		d.mu.Lock()
		delete(d.convs, del.Recipient)
		d.mu.Unlock()
		if svc, conv, err = d.conversation(ctx, del.Recipient); err == nil {
			id, err = d.bot.sendActivity(ctx, svc, conv, act)
		}
		if err != nil {
			return "", fmt.Errorf("teams: %w", err)
		}
	}
	item := del.QuestionID + del.RunID
	return msgRef{ChannelTeams, svc, conv, id, item}.String(), nil
}

// conversation returns the bot's 1:1 chat with user, creating it if needed.
func (d *Driver) conversation(ctx context.Context, user string) (serviceURL, id string, err error) {
	d.mu.Lock()
	svc, id, tenant := d.serviceURL, d.convs[user], d.cfg.TenantID
	d.mu.Unlock()
	if id != "" {
		return svc, id, nil
	}
	id, err = d.bot.createConversation(ctx, svc, tenant, user)
	if err != nil {
		return "", "", fmt.Errorf("open a chat with %s (is the phei app installed for them?): %w", user, err)
	}
	d.mu.Lock()
	d.convs[user] = id
	d.mu.Unlock()
	return svc, id, nil
}

func (d *Driver) deliverMail(ctx context.Context, del driver.Delivery) (string, error) {
	if d.mail == nil {
		return "", errors.New("outlook: no outlook.sender configured")
	}
	var subject, body string
	var c card
	if del.Event == driver.EventAsk {
		subject = "[phei] " + summary(del)
		body = mailQuestion(del)
		if d.cfg.Outlook.OriginatorID != "" {
			r := refFor(del)
			r.URL = del.AnswerURL
			c = outlookCard(questionCard(del), d.cfg.Outlook.OriginatorID, r)
		}
	} else {
		subject = "[phei] " + del.Title + ": " + runState(del.Status)
		body = mailRun(del)
	}
	if err := d.mail.sendMail(ctx, d.cfg.Outlook.Sender, del.Recipient, subject, mailHTML(c, body)); err != nil {
		return "", fmt.Errorf("outlook: %w", err)
	}
	return msgRef{channel: ChannelOutlook, item: del.QuestionID + del.RunID}.String(), nil
}

func runState(status string) string {
	switch status {
	case "", "active":
		return "started"
	case "success":
		return "done"
	case "failure":
		return "failed"
	}
	return status
}

// mailHTML is an Actionable Message: the card in the head for Outlook, the
// body for every other mail client.
func mailHTML(c card, body string) string {
	var sb strings.Builder
	sb.WriteString(`<html><head><meta http-equiv="Content-Type" content="text/html; charset=utf-8">`)
	if c != nil {
		// json.Marshal escapes <, > and &, so the card cannot end the script.
		b, _ := json.Marshal(c)
		sb.WriteString(`<script type="application/adaptivecard+json">`)
		sb.Write(b)
		sb.WriteString(`</script>`)
	}
	sb.WriteString(`</head><body style="font-family:Segoe UI,Helvetica,Arial,sans-serif">`)
	sb.WriteString(body)
	sb.WriteString(`</body></html>`)
	return sb.String()
}

func para(s string) string {
	return "<p>" + strings.ReplaceAll(html.EscapeString(s), "\n", "<br>") + "</p>"
}

func mailQuestion(del driver.Delivery) string {
	var sb strings.Builder
	sb.WriteString(`<p style="color:#666">` + html.EscapeString(agent(del.Session)) + ` asks:</p>`)
	sb.WriteString(para(del.Text))
	if len(del.Options) > 0 {
		sb.WriteString("<ul>")
		for _, o := range del.Options {
			sb.WriteString("<li>" + html.EscapeString(o.Label) + "</li>")
		}
		sb.WriteString("</ul>")
	}
	if del.AnswerURL != "" {
		sb.WriteString(`<p><a href="` + html.EscapeString(del.AnswerURL) + `" style="display:inline-block;padding:8px 16px;background:#1f5fd1;color:#ffffff;border-radius:6px;text-decoration:none">Answer in phei</a></p>`)
	}
	return sb.String()
}

func mailRun(del driver.Delivery) string {
	return `<p style="color:#666">` + html.EscapeString(agent(del.Session)) + `</p>` +
		"<p><strong>" + html.EscapeString(del.Title) + "</strong>: " + html.EscapeString(runState(del.Status)) + "</p>" + para(del.Text)
}

func (d *Driver) Update(ctx context.Context, ref string, del driver.Delivery) error {
	r, err := parseRef(ref)
	if err != nil || r.channel != ChannelTeams {
		return err // mail cannot be edited; phei does not ask
	}
	if del.Event == driver.EventAsk {
		d.remember(del)
	}
	return d.bot.updateActivity(ctx, r.serviceURL, r.conversation, r.activity, cardActivity(cardFor(del), summary(del)))
}

func (d *Driver) Close(ctx context.Context, ref string, c driver.Close) error {
	r, err := parseRef(ref)
	if err != nil {
		return err
	}
	if !isQuestion(r.item) {
		return nil // a run's last Update already shows how it ended
	}
	d.mu.Lock()
	d.settled[r.item] = settlement{c: c, at: time.Now()}
	d.mu.Unlock()
	if r.channel != ChannelTeams {
		return nil // Outlook shows it on the next refresh
	}
	card := settledCard(d.question(r.item), c, c.Value)
	return d.bot.updateActivity(ctx, r.serviceURL, r.conversation, r.activity, cardActivity(card, "Answered"))
}

// HandleInbound takes what the Bot Connector sends to the messaging
// endpoint, /inbound/teams/messages.
func (d *Driver) HandleInbound(ctx context.Context, req driver.InboundRequest) (driver.InboundResponse, error) {
	if req.Method != http.MethodPost || req.Path != "/messages" {
		return driver.InboundResponse{Status: http.StatusNotFound}, nil
	}
	var a activity
	if err := json.Unmarshal(req.Body, &a); err != nil {
		return driver.InboundResponse{Status: http.StatusBadRequest}, nil
	}
	if err := d.verify.verify(ctx, header(req.Header, "Authorization"), a.ChannelID, a.ServiceURL); err != nil {
		return driver.InboundResponse{Status: http.StatusUnauthorized, Body: []byte(err.Error())}, nil
	}
	if err := d.ours(a); err != nil {
		return driver.InboundResponse{Status: http.StatusForbidden, Body: []byte(err.Error())}, nil
	}
	d.learn(a)
	switch {
	case a.Type == "invoke" && a.Name == "adaptiveCard/action":
		return d.invoke(a)
	case a.Type == "invoke":
		return invokeStatus(http.StatusOK), nil
	case a.Type == "message" && a.ChannelID == "msteams":
		go d.reply(a, "I bring you questions and updates from your agents. Answer a question with the buttons on its card.")
	}
	return driver.InboundResponse{Status: http.StatusOK}, nil
}

// ours checks that a comes from Teams or Outlook in the bot's tenant: the
// Bot Connector signs activities of every channel and tenant the bot is in.
// Teams always names the tenant; Outlook may not.
func (d *Driver) ours(a activity) error {
	if a.ChannelID != "msteams" && a.ChannelID != "outlook" {
		return fmt.Errorf("channel %q is not Teams or Outlook", a.ChannelID)
	}
	tenant := ""
	if a.Conversation != nil {
		tenant = a.Conversation.TenantID
	}
	if tenant == "" && len(a.ChannelData) > 0 {
		var cd struct {
			Tenant struct {
				ID string `json:"id"`
			} `json:"tenant"`
		}
		_ = json.Unmarshal(a.ChannelData, &cd)
		tenant = cd.Tenant.ID
	}
	if (tenant != "" || a.ChannelID == "msteams") && !strings.EqualFold(tenant, d.cfg.TenantID) {
		return fmt.Errorf("tenant %q is not the bot's", tenant)
	}
	return nil
}

func header(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// learn keeps the Teams service URL and the user's 1:1 chat an activity
// reveals, so proactive messages use them.
func (d *Driver) learn(a activity) {
	if a.ChannelID != "msteams" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if a.ServiceURL != "" {
		d.serviceURL = strings.TrimSuffix(a.ServiceURL, "/") + "/"
	}
	if a.Conversation != nil && a.Conversation.ConversationType == "personal" && a.From != nil && a.From.AADObjectID != "" {
		d.convs[a.From.AADObjectID] = a.Conversation.ID
	}
}

func (d *Driver) reply(a activity, text string) {
	if a.Conversation == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = d.bot.sendActivity(ctx, a.ServiceURL, a.Conversation.ID, activity{Type: "message", Text: text, ReplyToID: a.ID})
}

// invoke handles a card button: an answer, or Outlook asking for the
// card's current state.
func (d *Driver) invoke(a activity) (driver.InboundResponse, error) {
	var v struct {
		Action struct {
			Verb string                     `json:"verb"`
			Data map[string]json.RawMessage `json:"data"`
		} `json:"action"`
	}
	if err := json.Unmarshal(a.Value, &v); err != nil {
		return invokeMessage("phei could not read this card action."), nil
	}
	var r ref
	if err := json.Unmarshal(v.Action.Data["phei"], &r); err != nil || r.Question == "" {
		return invokeMessage("This card is not from phei."), nil
	}
	channel := ChannelTeams
	if a.ChannelID == "outlook" {
		channel = ChannelOutlook
	}
	if v.Action.Verb == verbRefresh {
		return invokeCard(d.current(r, channel)), nil
	}
	if v.Action.Verb != verbAnswer {
		return invokeMessage("Unknown action."), nil
	}
	value, err := answerValue(r, v.Action.Data)
	if err != nil {
		return invokeMessage(err.Error()), nil
	}
	identity := ""
	if a.From != nil {
		identity = a.From.AADObjectID
	}
	if identity == "" {
		return invokeMessage("phei could not tell who you are."), nil
	}
	token := newToken()
	d.mu.Lock()
	for t, p := range d.pending {
		if time.Since(p.at) > time.Minute {
			delete(d.pending, t)
		}
	}
	d.pending[token] = pendingTurn{question: r.Question, channel: channel, at: time.Now()}
	d.mu.Unlock()
	return driver.InboundResponse{
		Answers: []driver.Answer{{
			QuestionID: r.Question, Identity: identity, Value: value, Channel: channel, IdentityKey: identityKey,
		}},
		DeferToken: token,
	}, nil
}

// answerValue turns the card's action data into the answer.
func answerValue(r ref, data map[string]json.RawMessage) (json.RawMessage, error) {
	str := func(key string) string {
		var s string
		if json.Unmarshal(data[key], &s) == nil {
			return s
		}
		// Input.Number may come as a number.
		return strings.Trim(string(data[key]), `"`)
	}
	switch r.Kind {
	case driver.KindConfirm:
		var b bool
		if err := json.Unmarshal(data["v"], &b); err != nil {
			return nil, errors.New("Answer with Yes or No.")
		}
		return data["v"], nil
	case driver.KindChoice:
		if v, ok := data["v"]; ok {
			return v, nil
		}
		if s := str(inChoice); s != "" {
			return json.Marshal(s)
		}
		return nil, errors.New("Pick one of the options.")
	case driver.KindForm:
		if raw, ok := data[inJSON]; ok {
			var s string
			_ = json.Unmarshal(raw, &s)
			var obj map[string]any
			if json.Unmarshal([]byte(s), &obj) != nil {
				return nil, errors.New("The answer must be a JSON object.")
			}
			return json.Marshal(obj)
		}
		out := map[string]any{}
		for name, typ := range r.Types {
			if _, ok := data[inField+name]; !ok {
				continue
			}
			v, ok, err := driver.Field{Name: name, Title: name, Type: typ}.Parse(str(inField + name))
			if err != nil {
				return nil, err
			}
			if ok {
				out[name] = v
			}
		}
		return json.Marshal(out)
	}
	s := strings.TrimSpace(str(inText))
	if s == "" {
		return nil, errors.New("Type an answer first.")
	}
	return json.Marshal(s)
}

// current is a question's card as it should look now.
func (d *Driver) current(r ref, channel string) card {
	d.mu.Lock()
	s, settled := d.settled[r.Question]
	q, known := d.questions[r.Question]
	originator := d.cfg.Outlook.OriginatorID
	d.mu.Unlock()
	var c card
	switch {
	case settled:
		var del *driver.Delivery
		if known {
			del = &q.d
		}
		c = settledCard(del, s.c, s.c.Value)
	case known:
		c = questionCard(q.d)
		if channel == ChannelOutlook {
			return outlookCard(c, originator, r)
		}
		return c
	default:
		var actions []any
		if r.URL != "" {
			actions = append(actions, card{"type": "Action.OpenUrl", "title": "Open in phei", "url": r.URL})
		}
		c = newCard([]any{text("phei no longer has this question here; it may be answered already.")}, actions)
	}
	if channel == ChannelOutlook {
		c["originator"] = originator
	}
	return c
}

// CompleteInbound answers a card click once phei has taken (or refused)
// the answer.
func (d *Driver) CompleteInbound(_ context.Context, token string, results []driver.AnswerResult) (driver.InboundResponse, error) {
	d.mu.Lock()
	p, ok := d.pending[token]
	delete(d.pending, token)
	originator := d.cfg.Outlook.OriginatorID
	d.mu.Unlock()
	if !ok || len(results) == 0 {
		return invokeMessage("phei lost track of this click; please try again."), nil
	}
	res := results[0]
	var c driver.Close
	switch {
	case res.Accepted || res.Status == "answered":
		c = driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: res.AnsweredBy, AnsweredVia: res.AnsweredVia, Value: res.Value}
	case res.Status == "expired":
		c = driver.Close{Outcome: driver.OutcomeExpired}
	case res.Status == "cancelled":
		c = driver.Close{Outcome: driver.OutcomeCancelled}
	default:
		return invokeMessage("phei did not take that answer: " + res.Error), nil
	}
	d.mu.Lock()
	d.settled[p.question] = settlement{c: c, at: time.Now()}
	d.mu.Unlock()
	card := settledCard(d.question(p.question), c, c.Value)
	if p.channel == ChannelOutlook {
		card["originator"] = originator
	}
	return invokeCard(card), nil
}

// invoke responses as the Universal Action Model wants them.
func invokeCard(c card) driver.InboundResponse {
	return invokeBody(map[string]any{"statusCode": 200, "type": cardContentType, "value": c})
}

func invokeMessage(s string) driver.InboundResponse {
	return invokeBody(map[string]any{"statusCode": 200, "type": "application/vnd.microsoft.activity.message", "value": s})
}

func invokeStatus(code int) driver.InboundResponse {
	return invokeBody(map[string]any{"statusCode": code})
}

func invokeBody(v any) driver.InboundResponse {
	b, _ := json.Marshal(v)
	return driver.InboundResponse{Status: http.StatusOK, Header: map[string]string{"Content-Type": "application/json"}, Body: b}
}

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
