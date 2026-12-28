// Package broker is phei's core: it keeps the sessions of every connected
// agent, their runs and questions, routes them to each user's channels and
// takes the first valid answer back.
package broker

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/pkg/driver"
)

// Drivers resolves a driver by name. The plugin host implements it; a
// reloaded plugin is simply returned by the next call.
type Drivers interface {
	Get(name string) (driver.Driver, driver.Info, bool)
}

// LinkFunc returns a signed URL a user can answer question id on.
type LinkFunc func(questionID, principal string, expires time.Time) string

// Broker brokers between many agent sessions and many users.
type Broker struct {
	cfg     *config.Config
	drivers Drivers
	link    LinkFunc
	log     *slog.Logger
	now     func() time.Time

	mu        sync.Mutex
	onClose   []func(id string)
	inTeam    func(sessionID string) bool
	sessions  map[string]*Session
	creds     map[string]string // session → the credential bound to it (credential.go)
	runs      map[string]*run
	questions map[string]*question
	subs      map[string]map[chan Event]struct{}
	messages  []*Message // the back-channel, see messages.go

	// Persistence (persist.go): saves feeds the writer while a store is
	// attached; nil means state lives in memory only.
	store     Store
	saves     chan saveOp
	saved     chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
	inflight  atomic.Int64
}

type run struct {
	RunView
	deliveries []delivery
	out        serial
	lastSent   time.Time
	flush      *time.Timer
}

type question struct {
	QuestionView
	deliveries []delivery
	out        serial
	timers     []*time.Timer
	done       chan struct{}
	onTimeout  string
}

// New returns a broker. link may be nil, then no answer links are sent.
func New(cfg *config.Config, drivers Drivers, link LinkFunc, log *slog.Logger) *Broker {
	if log == nil {
		log = slog.Default()
	}
	b := &Broker{
		cfg: cfg, drivers: drivers, link: link, log: log, now: time.Now,
		sessions:  map[string]*Session{},
		runs:      map[string]*run{},
		questions: map[string]*question{},
		subs:      map[string]map[chan Event]struct{}{},
		stop:      make(chan struct{}),
	}
	go b.pruneLoop()
	return b
}

// OpenSession registers (or touches) an agent session of principal. A closed
// session that is touched again is open again: claude --resume continues a
// session id in a new process, and so does a second process of the same
// session whose first one ended (each sends its own SessionEnd).
func (b *Broker) OpenSession(id, principal, agent string) (*Session, error) {
	if b.cfg.User(principal) == nil {
		return nil, fmt.Errorf("%w: unknown user %q", ErrForbidden, principal)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	s, ok := b.sessions[id]
	if !ok {
		s = &Session{ID: id, Principal: principal, Agent: agent, Started: now}
		b.sessions[id] = s
	}
	if s.Principal != principal {
		return nil, fmt.Errorf("%w: session belongs to another user", ErrForbidden)
	}
	if agent != "" {
		s.Agent = agent
	}
	s.Closed = false
	s.LastSeen = now
	cp := *s
	return &cp, nil
}

// CloseSession ends the session: its active runs become abandoned. Its open
// questions stay open until they expire; the user may still answer and a
// reconnected agent of the same user can await them by id.
func (b *Broker) CloseSession(id string) {
	b.mu.Lock()
	s, ok := b.sessions[id]
	if !ok || s.Closed {
		b.mu.Unlock()
		return
	}
	s.Closed = true
	var active []*run
	for _, r := range b.runs {
		if r.SessionID == id && r.Status == RunActive {
			active = append(active, r)
		}
	}
	onClose := b.onClose
	b.mu.Unlock()
	for _, r := range active {
		_ = b.finishRun(r, RunAbandoned, "the agent session ended")
	}
	for _, f := range onClose {
		f(id)
	}
}

// OnSessionClose has f called with the id of each session that ends.
func (b *Broker) OnSessionClose(f func(id string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onClose = append(b.onClose, f)
}

// SetTeamSessions has the broker ask f whether a session is in a team: its
// runs stay off routes with team_runs: false. Set once, before sessions come.
func (b *Broker) SetTeamSessions(f func(sessionID string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inTeam = f
}

// Sessions lists the sessions of principal, or all with principal "".
func (b *Broker) Sessions(principal string) []Session {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Session
	for _, s := range b.sessions {
		if principal == "" || s.Principal == principal {
			out = append(out, *s)
		}
	}
	slices.SortFunc(out, func(a, c Session) int { return a.Started.Compare(c.Started) })
	return out
}

func (b *Broker) session(id string) (*Session, error) {
	s, ok := b.sessions[id]
	if !ok {
		return nil, fmt.Errorf("%w: session %q", ErrNotFound, id)
	}
	s.LastSeen = b.now()
	return s, nil
}

// StartRun opens a run (a unit of work the agent reports on).
func (b *Broker) StartRun(ctx context.Context, sessionID, title, summary, urgency string) (RunView, error) {
	b.mu.Lock()
	s, err := b.session(sessionID)
	if err != nil {
		b.mu.Unlock()
		return RunView{}, err
	}
	now := b.now()
	r := &run{RunView: RunView{
		ID: newID("r"), SessionID: s.ID, Agent: s.Agent, Principal: s.Principal,
		Title: title, Summary: summary, Status: RunActive, Urgency: normUrgency(urgency),
		Started: now, Updated: now,
	}}
	b.runs[r.ID] = r
	b.saveRun(r)
	view := r.RunView
	b.mu.Unlock()

	b.publish(view.Principal, Event{Type: EvRunStarted, Run: &view})
	b.notify(r, view, driver.EventStart, b.runDelivery(view, driver.EventStart))
	return view, nil
}

// Progress reports on a run. Updates are merged so channels see at most one
// per progress interval, and edited in place where a channel can.
func (b *Broker) Progress(ctx context.Context, sessionID, runID, message, step string, percent float64) (RunView, error) {
	b.mu.Lock()
	r, err := b.ownRun(sessionID, runID)
	if err != nil {
		b.mu.Unlock()
		return RunView{}, err
	}
	if r.Status != RunActive {
		b.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: run %s is %s", ErrSettled, runID, r.Status)
	}
	r.Message, r.Step, r.Updated = message, step, b.now()
	if percent > 0 {
		r.Percent = min(percent, 100)
	}
	b.saveRun(r)
	view := r.RunView
	wait := b.cfg.Defaults.ProgressInterval - b.now().Sub(r.lastSent)
	if wait > 0 {
		// Coalesce: the timer sends whatever the run says by then.
		if r.flush == nil {
			r.flush = time.AfterFunc(wait, func() { b.flushProgress(r) })
		}
		b.mu.Unlock()
		b.publish(view.Principal, Event{Type: EvRunProgress, Run: &view})
		return view, nil
	}
	r.lastSent = b.now()
	b.mu.Unlock()

	b.publish(view.Principal, Event{Type: EvRunProgress, Run: &view})
	b.sendProgress(r, view)
	return view, nil
}

func (b *Broker) flushProgress(r *run) {
	b.mu.Lock()
	r.flush = nil
	if r.Status != RunActive {
		b.mu.Unlock()
		return
	}
	r.lastSent = b.now()
	view := r.RunView
	b.mu.Unlock()
	b.sendProgress(r, view)
}

// sendProgress edits existing messages in place, and posts a new one only
// on routes that explicitly asked for progress events.
func (b *Broker) sendProgress(r *run, view RunView) {
	d := b.runDelivery(view, driver.EventProgress)
	b.async(&r.out, func() {
		b.mu.Lock()
		existing := slices.Clone(r.deliveries)
		b.mu.Unlock()
		edited := map[string]bool{}
		for _, del := range existing {
			drv, info, ok := b.drivers.Get(del.driver)
			if !ok || !info.Capabilities.EditInPlace {
				continue
			}
			edited[del.driver] = true
			if err := drv.Update(context.Background(), del.ref, b.addressed(d, del.driver)); err != nil {
				b.log.Warn("progress update failed", "driver", del.driver, "run", view.ID, "err", err)
			}
		}
		for _, rt := range b.runRoutes(view, driver.EventProgress, "") {
			if edited[rt.Driver] || !slices.Contains(rt.Events, driver.EventProgress) {
				continue
			}
			b.deliverRun(r, rt.Driver, d)
		}
	})
}

// EndRun ends a run with success, failure or cancelled.
func (b *Broker) EndRun(ctx context.Context, sessionID, runID, status, summary string) (RunView, error) {
	switch status {
	case RunSuccess, RunFailure, RunCancelled:
	default:
		return RunView{}, fmt.Errorf("%w: status must be success, failure or cancelled", ErrInvalid)
	}
	if err := b.endRun(ctx, sessionID, runID, status, summary); err != nil {
		return RunView{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runs[runID].RunView, nil
}

func (b *Broker) endRun(_ context.Context, sessionID, runID, status, summary string) error {
	b.mu.Lock()
	r, err := b.ownRun(sessionID, runID)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	return b.finishRun(r, status, summary)
}

// finishRun ends r, whoever asks: its agent, a closed session, or the
// restart grace period.
func (b *Broker) finishRun(r *run, status, summary string) error {
	b.mu.Lock()
	if r.Status != RunActive {
		b.mu.Unlock()
		return fmt.Errorf("%w: run %s is %s", ErrSettled, r.ID, r.Status)
	}
	if r.flush != nil {
		r.flush.Stop()
		r.flush = nil
	}
	now := b.now()
	r.Status, r.Updated, r.Ended = status, now, &now
	if summary != "" {
		r.Summary = summary
	}
	if status == RunSuccess {
		r.Percent = 100
	}
	b.saveRun(r)
	view := r.RunView
	b.mu.Unlock()

	b.publish(view.Principal, Event{Type: EvRunEnded, Run: &view})
	d := b.runDelivery(view, driver.EventEnd)
	b.async(&r.out, func() {
		b.mu.Lock()
		existing := slices.Clone(r.deliveries)
		b.mu.Unlock()
		handled := map[string]bool{}
		for _, del := range existing {
			drv, info, ok := b.drivers.Get(del.driver)
			if !ok || !info.Capabilities.EditInPlace {
				continue
			}
			handled[del.driver] = true
			if err := drv.Update(context.Background(), del.ref, b.addressed(d, del.driver)); err != nil {
				b.log.Warn("end update failed", "driver", del.driver, "run", view.ID, "err", err)
			}
			_ = drv.Close(context.Background(), del.ref, driver.Close{Outcome: driver.OutcomeEnded})
		}
		for _, rt := range b.runRoutes(view, driver.EventEnd, status) {
			if !handled[rt.Driver] {
				b.deliverRun(r, rt.Driver, d)
			}
		}
	})
	return nil
}

func (b *Broker) ownRun(sessionID, runID string) (*run, error) {
	s, err := b.session(sessionID)
	if err != nil {
		return nil, err
	}
	r, ok := b.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: run %q", ErrNotFound, runID)
	}
	if r.Principal != s.Principal {
		return nil, fmt.Errorf("%w: run %q", ErrNotFound, runID)
	}
	return r, nil
}

func (b *Broker) runDelivery(v RunView, event string) driver.Delivery {
	text := v.Message
	if event != driver.EventProgress {
		text = v.Summary
	}
	return driver.Delivery{
		Event: event, RunID: v.ID,
		Session: driver.Session{ID: v.SessionID, Agent: v.Agent, Principal: v.Principal},
		Title:   v.Title, Text: text, Percent: v.Percent, Status: v.Status, Urgency: v.Urgency,
	}
}

// notify sends a run's start to every immediate route of its principal. view
// is r as it started: r itself changes under b.mu meanwhile.
func (b *Broker) notify(r *run, view RunView, event string, d driver.Delivery) {
	b.async(&r.out, func() {
		for _, rt := range b.runRoutes(view, event, "") {
			b.deliverRun(r, rt.Driver, d)
		}
	})
}

func (b *Broker) deliverRun(r *run, name string, d driver.Delivery) {
	ref, ok := b.deliver(name, d)
	if !ok {
		return
	}
	b.mu.Lock()
	r.deliveries = append(r.deliveries, delivery{driver: name, ref: ref})
	b.saveRun(r)
	b.mu.Unlock()
}

// deliver hands d to driver name for the principal's address there.
func (b *Broker) deliver(name string, d driver.Delivery) (string, bool) {
	drv, _, ok := b.drivers.Get(name)
	if !ok {
		b.log.Warn("route to unknown driver", "driver", name)
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ref, err := drv.Deliver(ctx, b.addressed(d, name))
	if err != nil {
		b.log.Warn("delivery failed", "driver", name, "event", d.Event, "err", err)
		return "", false
	}
	return ref, true
}

func (b *Broker) addressed(d driver.Delivery, name string) driver.Delivery {
	d.Channel = name
	if u := b.cfg.User(d.Session.Principal); u != nil {
		d.Recipient = u.Addresses[name]
	}
	return d
}

// routes returns the principal's routes that take event now (After == 0)
// at urgency. status qualifies end events ("end:failure").
func (b *Broker) routes(principal, event, status, urgency string) []config.Route {
	return b.matchRoutes(principal, event, status, urgency, func(r config.Route) bool { return r.After == 0 })
}

// runRoutes are a run's immediate routes; a run of a team session skips
// those that leave team runs out.
func (b *Broker) runRoutes(v RunView, event, status string) []config.Route {
	b.mu.Lock()
	inTeam := b.inTeam
	b.mu.Unlock()
	team := inTeam != nil && inTeam(v.SessionID)
	return b.matchRoutes(v.Principal, event, status, v.Urgency, func(r config.Route) bool {
		return r.After == 0 && !(team && r.LeavesOutTeamRuns())
	})
}

func (b *Broker) matchRoutes(principal, event, status, urgency string, keep func(config.Route) bool) []config.Route {
	u := b.cfg.User(principal)
	if u == nil {
		return nil
	}
	var out []config.Route
	for _, r := range u.Routes {
		if !keep(r) || urgencyRank(urgency) < urgencyRank(r.MinUrgency) {
			continue
		}
		if len(r.Events) == 0 && event != driver.EventProgress ||
			slices.Contains(r.Events, event) ||
			status != "" && slices.Contains(r.Events, event+":"+status) {
			out = append(out, r)
		}
	}
	return out
}

// Ask opens a question and sends it to the principal's immediate routes;
// routes with After escalate if it is still open by then.
func (b *Broker) Ask(ctx context.Context, sessionID string, req AskRequest) (QuestionView, error) {
	if err := checkAsk(&req); err != nil {
		return QuestionView{}, err
	}
	if req.Timeout <= 0 {
		req.Timeout = b.cfg.Defaults.AskTimeout
	}
	b.mu.Lock()
	s, err := b.session(sessionID)
	if err != nil {
		b.mu.Unlock()
		return QuestionView{}, err
	}
	now := b.now()
	q := &question{
		QuestionView: QuestionView{
			ID: newID("q"), SessionID: s.ID, Agent: s.Agent, Principal: s.Principal,
			Prompt: req.Prompt, Kind: req.Kind, Options: req.Options, Schema: req.Schema,
			Surface: req.Surface, Default: req.Default, Urgency: normUrgency(req.Urgency),
			Sensitive: req.Sensitive, HeldBy: req.HoldFor, Hold: newHold(req.HoldFor, now), Source: req.Source, Created: now, Expires: now.Add(req.Timeout), Status: StatusPending,
		},
		done:      make(chan struct{}),
		onTimeout: req.OnTimeout,
	}
	q.timers = append(q.timers, time.AfterFunc(req.Timeout, func() { b.expire(q.ID) }))
	b.questions[q.ID] = q
	b.saveQuestion(q)
	view := q.QuestionView
	b.mu.Unlock()

	b.publish(view.Principal, Event{Type: EvQuestionAsked, Question: &view})
	if view.HeldBy == "" {
		b.dispatch(q, view)
	}
	return view, nil
}

// dispatch sends a question to its user's channels and arms the
// escalations, counted from now.
func (b *Broker) dispatch(q *question, view QuestionView) {
	d := b.askDelivery(view)
	b.async(&q.out, func() {
		for _, rt := range b.routes(view.Principal, driver.EventAsk, "", view.Urgency) {
			b.deliverAsk(q, rt.Driver, d)
		}
	})
	left := view.Expires.Sub(b.now())
	later := b.matchRoutes(view.Principal, driver.EventAsk, "", view.Urgency,
		func(r config.Route) bool { return r.After > 0 && r.After < left })
	b.mu.Lock()
	for _, rt := range later {
		q.timers = append(q.timers, time.AfterFunc(rt.After, func() { b.escalate(q, rt.Driver) }))
	}
	b.mu.Unlock()
}

func newHold(by string, now time.Time) Hold {
	if by == "" {
		return Hold{}
	}
	return Hold{By: by, Since: now}
}

// endHold records how q's hold ended, once.
func (q *question) endHold(how string, now time.Time) {
	if q.Hold.By != "" && q.Hold.Until.IsZero() {
		q.Hold.Until, q.Hold.How = now, how
	}
}

// Release sends a question held for a team leader to the human, with the
// leader's note if any; how says why (HoldForwarded, HoldTimeout, ...). A
// question already out or settled is left alone.
func (b *Broker) Release(id, note, how string) (QuestionView, error) {
	b.mu.Lock()
	q, ok := b.questions[id]
	if !ok {
		b.mu.Unlock()
		return QuestionView{}, fmt.Errorf("%w: question %q", ErrNotFound, id)
	}
	if q.Status != StatusPending || q.HeldBy == "" {
		view := q.QuestionView
		b.mu.Unlock()
		return view, nil
	}
	q.HeldBy = ""
	q.endHold(how, b.now())
	if note = strings.TrimSpace(note); note != "" {
		q.Prompt += "\n\n(The team leader adds: " + note + ")"
	}
	b.saveQuestion(q)
	view := q.QuestionView
	b.mu.Unlock()
	b.publish(view.Principal, Event{Type: EvQuestionAsked, Question: &view})
	b.dispatch(q, view)
	return view, nil
}

// AnswerAsAgent settles a question with an answer an agent gave, such as a
// team leader for its subordinate: by names the agent for whoever reads the
// answer, comment is what it adds for the asker. The agent's session must
// belong to the question's user.
func (b *Broker) AnswerAsAgent(ctx context.Context, id, sessionID, by string, value json.RawMessage, comment string) (QuestionView, error) {
	comment, err := checkComment(comment)
	if err != nil {
		return QuestionView{}, err
	}
	b.mu.Lock()
	s, err := b.session(sessionID)
	q, ok := b.questions[id]
	if err != nil || !ok || q.Principal != s.Principal {
		b.mu.Unlock()
		return QuestionView{}, fmt.Errorf("%w: question %q", ErrNotFound, id)
	}
	kind, options := q.Kind, q.Options
	b.mu.Unlock()
	if err := validate(kind, options, value); err != nil {
		return QuestionView{}, err
	}
	return b.settle(q, StatusAnswered, &Answer{Value: value, Comment: comment, By: by, Via: "team", At: b.now()})
}

// Limits of a question: each is kept in memory and on disk until it
// settles, and sent to every channel.
const (
	maxPrompt  = 32 << 10
	maxSchema  = 64 << 10
	maxSurface = 256 << 10
	maxOptions = 50
	maxOption  = 1 << 10
)

func checkAsk(req *AskRequest) error {
	if strings.TrimSpace(req.Prompt) == "" {
		return fmt.Errorf("%w: prompt is required", ErrInvalid)
	}
	switch {
	case len(req.Prompt) > maxPrompt:
		return fmt.Errorf("%w: the prompt is longer than %d bytes", ErrInvalid, maxPrompt)
	case len(req.Schema) > maxSchema:
		return fmt.Errorf("%w: the schema is larger than %d bytes", ErrInvalid, maxSchema)
	case len(req.Surface) > maxSurface:
		return fmt.Errorf("%w: the surface is larger than %d bytes", ErrInvalid, maxSurface)
	case len(req.Options) > maxOptions:
		return fmt.Errorf("%w: more than %d options", ErrInvalid, maxOptions)
	}
	for _, o := range req.Options {
		if len(o.ID) > maxOption || len(o.Label) > maxOption {
			return fmt.Errorf("%w: an option is longer than %d bytes", ErrInvalid, maxOption)
		}
	}
	switch req.Kind {
	case "":
		switch {
		case len(req.Surface) > 0:
			req.Kind = driver.KindForm
		case len(req.Options) > 0:
			req.Kind = driver.KindChoice
		default:
			req.Kind = driver.KindText
		}
	case driver.KindConfirm, driver.KindText, driver.KindForm:
	case driver.KindChoice:
		if len(req.Options) < 2 {
			return fmt.Errorf("%w: a choice needs at least two options", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: kind must be confirm, choice, text or form", ErrInvalid)
	}
	for i := range req.Options {
		if req.Options[i].ID == "" {
			req.Options[i].ID = req.Options[i].Label
		}
	}
	switch req.OnTimeout {
	case "":
		req.OnTimeout = "fail"
		if len(req.Default) > 0 {
			req.OnTimeout = "default"
		}
	case "fail":
	case "default":
		if len(req.Default) == 0 {
			return fmt.Errorf("%w: on_timeout default needs a default", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: on_timeout must be default or fail", ErrInvalid)
	}
	if len(req.Default) > 0 {
		if err := validate(req.Kind, req.Options, req.Default); err != nil {
			return fmt.Errorf("default: %w", err)
		}
	}
	return nil
}

func (b *Broker) askDelivery(v QuestionView) driver.Delivery {
	d := driver.Delivery{
		Event: driver.EventAsk, QuestionID: v.ID,
		Session: driver.Session{ID: v.SessionID, Agent: v.Agent, Principal: v.Principal},
		Text:    v.Prompt, Kind: v.Kind, Options: v.Options, Default: v.Default,
		Surface: v.Surface, Schema: v.Schema, Urgency: v.Urgency, Sensitive: v.Sensitive,
	}
	if b.link != nil {
		d.AnswerURL = b.link(v.ID, v.Principal, v.Expires)
	}
	return d
}

func (b *Broker) deliverAsk(q *question, name string, d driver.Delivery) {
	if d.Sensitive {
		if _, info, ok := b.drivers.Get(name); ok && !info.Capabilities.Secure {
			// Only the link goes out on an insecure channel.
			d.Text, d.Options, d.Default, d.Surface, d.Schema, d.Kind = "An agent needs your answer to a sensitive question.", nil, nil, nil, nil, driver.KindText
		}
	}
	ref, ok := b.deliver(name, d)
	if !ok {
		return
	}
	b.mu.Lock()
	q.deliveries = append(q.deliveries, delivery{driver: name, ref: ref})
	b.saveQuestion(q)
	b.mu.Unlock()
}

func (b *Broker) escalate(q *question, name string) {
	b.mu.Lock()
	pending := q.Status == StatusPending
	view := q.QuestionView
	b.mu.Unlock()
	if !pending {
		return
	}
	d := b.askDelivery(view)
	b.async(&q.out, func() { b.deliverAsk(q, name, d) })
}

// Await waits up to wait for question id to settle and returns it, settled
// or not. Any session of the question's principal may await it.
func (b *Broker) Await(ctx context.Context, sessionID, id string, wait time.Duration) (QuestionView, error) {
	b.mu.Lock()
	q, err := b.ownQuestion(sessionID, id)
	if err != nil {
		b.mu.Unlock()
		return QuestionView{}, err
	}
	done := q.done
	b.mu.Unlock()
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
		case <-ctx.Done():
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return q.QuestionView, nil
}

// Cancel withdraws an open question.
func (b *Broker) Cancel(ctx context.Context, sessionID, id string) (QuestionView, error) {
	b.mu.Lock()
	q, err := b.ownQuestion(sessionID, id)
	b.mu.Unlock()
	if err != nil {
		return QuestionView{}, err
	}
	return b.settle(q, StatusCancelled, nil)
}

func (b *Broker) ownQuestion(sessionID, id string) (*question, error) {
	s, err := b.session(sessionID)
	if err != nil {
		return nil, err
	}
	q, ok := b.questions[id]
	if !ok || q.Principal != s.Principal {
		return nil, fmt.Errorf("%w: question %q", ErrNotFound, id)
	}
	return q, nil
}

// Question returns a question to its principal (the web inbox, a link).
func (b *Broker) Question(principal, id string) (QuestionView, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q, ok := b.questions[id]
	if !ok || q.Principal != principal {
		return QuestionView{}, fmt.Errorf("%w: question %q", ErrNotFound, id)
	}
	return q.QuestionView, nil
}

// Answer settles a question with value from responder (a user id) via a
// channel. Only the question's own user may answer; the first answer wins.
func (b *Broker) Answer(ctx context.Context, id, responder, via string, value json.RawMessage) (QuestionView, error) {
	return b.AnswerWithComment(ctx, id, responder, via, value, "")
}

// MaxComment is the longest comment an answer takes, in characters.
const MaxComment = 2000

// AnswerWithComment is Answer with a comment from the responder that goes to
// the asking agent along with the value.
func (b *Broker) AnswerWithComment(ctx context.Context, id, responder, via string, value json.RawMessage, comment string) (QuestionView, error) {
	comment, err := checkComment(comment)
	if err != nil {
		return QuestionView{}, err
	}
	b.mu.Lock()
	q, ok := b.questions[id]
	if !ok || q.Principal != responder {
		b.mu.Unlock()
		return QuestionView{}, fmt.Errorf("%w: question %q", ErrNotFound, id)
	}
	kind, options := q.Kind, q.Options
	b.mu.Unlock()
	if err := validate(kind, options, value); err != nil {
		return QuestionView{}, err
	}
	return b.settle(q, StatusAnswered, &Answer{Value: value, Comment: comment, By: responder, Via: via, At: b.now()})
}

// AnswerFromDriver takes an answer a driver received, after mapping the
// responder's identity to a user by their address on the answer's identity
// key. name is the channel (or plugin) it came through, the default for
// both the answer's channel and its identity key.
func (b *Broker) AnswerFromDriver(ctx context.Context, name string, a driver.Answer) (QuestionView, error) {
	via := cmp.Or(a.Channel, name)
	key := cmp.Or(a.IdentityKey, via)
	u := b.cfg.UserByAddress(key, a.Identity)
	if u == nil {
		return QuestionView{}, fmt.Errorf("%w: %s identity %q is no known user", ErrForbidden, key, a.Identity)
	}
	value := a.Value
	if len(value) == 0 && a.Text != "" {
		q, err := b.Question(u.ID, a.QuestionID)
		if err != nil {
			return QuestionView{}, err
		}
		if q.Status != StatusPending {
			return q, fmt.Errorf("%w: question %s is %s", ErrSettled, q.ID, q.Status)
		}
		if value, err = driver.ParseTextAnswer(q.Kind, q.Options, q.Schema, a.Text); err != nil {
			return q, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	return b.Answer(ctx, a.QuestionID, u.ID, via, value)
}

// AnswerResult takes a driver's answer like AnswerFromDriver and reports
// how it went, for the driver to tell the user.
func (b *Broker) AnswerResult(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
	if a.Command != "" {
		return b.commandFromDriver(name, a)
	}
	v, err := b.AnswerFromDriver(ctx, name, a)
	res := driver.AnswerResult{QuestionID: a.QuestionID, Accepted: err == nil, Status: v.Status}
	if err != nil {
		res.Error = err.Error()
	}
	if v.Answer != nil {
		res.AnsweredBy, res.AnsweredVia, res.Value = v.Answer.By, v.Answer.Via, v.Answer.Value
	}
	return res
}

func (b *Broker) expire(id string) {
	b.mu.Lock()
	q, ok := b.questions[id]
	var onTimeout string
	if ok {
		onTimeout = q.onTimeout
	}
	b.mu.Unlock()
	if !ok {
		return
	}
	if onTimeout == "default" && len(q.Default) > 0 {
		_, _ = b.settle(q, StatusAnswered, &Answer{Value: q.Default, By: "phei", Via: "timeout", At: b.now(), Defaulted: true})
		return
	}
	_, _ = b.settle(q, StatusExpired, nil)
}

// settle closes a question once; later answers get ErrSettled.
func (b *Broker) settle(q *question, status string, a *Answer) (QuestionView, error) {
	b.mu.Lock()
	if q.Status != StatusPending {
		view := q.QuestionView
		b.mu.Unlock()
		return view, fmt.Errorf("%w: question %s is %s", ErrSettled, q.ID, view.Status)
	}
	now := b.now()
	q.Status, q.Answer, q.Settled = status, a, &now
	q.endHold(HoldAnswered, now)
	for _, t := range q.timers {
		t.Stop()
	}
	close(q.done)
	b.saveQuestion(q)
	view := q.QuestionView
	b.mu.Unlock()

	b.publish(view.Principal, Event{Type: EvQuestionSettled, Question: &view})
	c := driver.Close{Outcome: status}
	if a != nil {
		c.AnsweredBy, c.AnsweredVia, c.Value = a.By, a.Via, a.Value
		if a.Defaulted {
			c.Outcome = driver.OutcomeExpired
		}
	}
	b.async(&q.out, func() {
		b.mu.Lock()
		dels := slices.Clone(q.deliveries)
		b.mu.Unlock()
		for _, del := range dels {
			if drv, _, ok := b.drivers.Get(del.driver); ok {
				if err := drv.Close(context.Background(), del.ref, c); err != nil {
					b.log.Warn("close failed", "driver", del.driver, "question", view.ID, "err", err)
				}
			}
		}
	})
	return view, nil
}

// Inbox is what a user's inbox shows: open questions and runs that are
// active or ended within the last hour.
func (b *Broker) Inbox(principal string) (questions []QuestionView, runs []RunView) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cutoff := b.now().Add(-time.Hour)
	for _, q := range b.questions {
		if q.Principal == principal && q.Status == StatusPending {
			questions = append(questions, q.QuestionView)
		}
	}
	for _, r := range b.runs {
		if r.Principal == principal && (r.Ended == nil || r.Ended.After(cutoff)) {
			runs = append(runs, r.RunView)
		}
	}
	slices.SortFunc(questions, func(a, c QuestionView) int { return a.Created.Compare(c.Created) })
	slices.SortFunc(runs, func(a, c RunView) int { return c.Updated.Compare(a.Updated) })
	return questions, runs
}

// Subscribe streams principal's events until cancel is called. A slow
// subscriber misses events rather than holding up the broker.
func (b *Broker) Subscribe(principal string) (<-chan Event, func()) {
	ch := make(chan Event, 64)
	b.mu.Lock()
	if b.subs[principal] == nil {
		b.subs[principal] = map[chan Event]struct{}{}
	}
	b.subs[principal][ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[principal][ch]; ok {
			delete(b.subs[principal], ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

func (b *Broker) publish(principal string, ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs[principal] {
		select {
		case ch <- ev:
		default:
		}
	}
}

// validate checks an answer against the question's kind.
// checkComment trims an answer's comment and refuses one over MaxComment.
func checkComment(c string) (string, error) {
	c = strings.TrimSpace(c)
	if utf8.RuneCountInString(c) > MaxComment {
		return "", fmt.Errorf("%w: comment is longer than %d characters", ErrInvalid, MaxComment)
	}
	return c, nil
}

func validate(kind string, options []driver.Option, value json.RawMessage) error {
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return fmt.Errorf("%w: not JSON", ErrInvalid)
	}
	switch kind {
	case driver.KindConfirm:
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%w: a confirm answer is true or false", ErrInvalid)
		}
	case driver.KindChoice:
		s, ok := v.(string)
		if !ok || !slices.ContainsFunc(options, func(o driver.Option) bool { return o.ID == s }) {
			return fmt.Errorf("%w: answer one of the option ids", ErrInvalid)
		}
	case driver.KindText:
		if _, ok := v.(string); !ok {
			return fmt.Errorf("%w: a text answer is a string", ErrInvalid)
		}
	case driver.KindForm:
		if _, ok := v.(map[string]any); !ok {
			return fmt.Errorf("%w: a form answer is an object", ErrInvalid)
		}
	}
	return nil
}

func normUrgency(u string) string {
	switch u {
	case "low", "high":
		return u
	}
	return "normal"
}

func urgencyRank(u string) int {
	switch u {
	case "low":
		return 0
	case "high":
		return 2
	case "", "normal":
		return 1
	}
	return 1
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// async runs f on s and counts it as in flight until it is done, so Close
// can let deliveries finish and record their refs.
func (b *Broker) async(s *serial, f func()) {
	b.inflight.Add(1)
	s.do(func() {
		defer b.inflight.Add(-1)
		f()
	})
}

// serial runs functions one after another in the background, in the order
// given, so a run's start reaches a channel before its progress and end.
type serial struct {
	mu      sync.Mutex
	queue   []func()
	running bool
}

func (s *serial) do(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, f)
	if !s.running {
		s.running = true
		go s.loop()
	}
}

func (s *serial) loop() {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		f := s.queue[0]
		s.queue = s.queue[1:]
		s.mu.Unlock()
		f()
	}
}
