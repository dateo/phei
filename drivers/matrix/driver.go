// Package matrix is the phei driver for Matrix. A bot account sends each
// person a direct message: questions and run reports, edited in place as
// they change. People answer by reacting (👍/👎, or an option's number) or
// by replying in the question's thread, or with just one question open,
// right in the DM; phei reads the reply against the question.
//
// Events arrive over /sync, a connection the plugin opens, so phei needs no
// public URL for Matrix. End-to-end encryption is optional: with an
// encryption section in the config the bot keeps an Olm/Megolm store,
// creates encrypted DMs and reads encrypted replies (build with -tags
// goolm); without one it creates unencrypted DMs and explains itself when
// it meets an encrypted one.
package matrix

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

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/dateo/phei/pkg/driver"
)

// Config is the drivers.matrix section of phei's config.
type Config struct {
	// Homeserver is the client-server API base, e.g. https://matrix.example.org.
	Homeserver string `json:"homeserver"`
	// UserID is the bot's Matrix ID, e.g. @phei:example.org.
	UserID string `json:"user_id"`
	// AccessToken (or the environment variable AccessTokenEnv names) is a
	// token of the bot. Alternatively Password (PasswordEnv) logs in.
	AccessToken    string `json:"access_token"`
	AccessTokenEnv string `json:"access_token_env"`
	Password       string `json:"password"`
	PasswordEnv    string `json:"password_env"`
	// DeviceID is the device a password login uses without encryption,
	// so restarts reuse one device. Default PHEI.
	DeviceID string `json:"device_id"`
	// DeviceName is the display name of a device the plugin logs in. Default phei.
	DeviceName string `json:"device_name"`
	// Encryption turns end-to-end encryption on.
	Encryption *Encryption `json:"encryption"`
}

// Encryption configures end-to-end encryption.
type Encryption struct {
	// Store is the SQLite file with the bot's Olm account, sessions and sync
	// position. Losing it means a new device and undecryptable history.
	Store string `json:"store"`
	// PickleKey encrypts the secrets in Store.
	PickleKey    string `json:"pickle_key"`
	PickleKeyEnv string `json:"pickle_key_env"`
	// RecoveryKey lets the bot fetch its cross-signing keys from secret
	// storage and verify its own device. Without one, and with a password,
	// the bot sets up cross-signing on first start and writes the new
	// recovery key next to Store.
	RecoveryKey    string `json:"recovery_key"`
	RecoveryKeyEnv string `json:"recovery_key_env"`
	// ShareKeysWith says which of a person's devices get the keys to read
	// the bot's messages: "all" (default) or "cross-signed", only devices
	// the person verified themselves.
	ShareKeysWith string `json:"share_keys_with"`
}

// Driver serves the matrix channel.
type Driver struct {
	// HTTP is the client for the homeserver; nil means a default.
	HTTP *http.Client
	// Backoff is the first wait before reconnecting; it doubles up to a
	// minute. Zero means a second.
	Backoff time.Duration

	cfg Config

	startMu sync.Mutex   // held while connecting
	closeFn func() error // closes the crypto store

	roomMu sync.Mutex // serializes finding or creating DMs

	mu        sync.Mutex
	cli       *mautrix.Client         // connected client; see cur
	rooms     map[id.UserID]id.RoomID // person → DM
	dms       map[id.RoomID]bool      // rooms that are our DMs
	warned    map[id.RoomID]bool      // encrypted rooms we explained ourselves in
	questions map[id.EventID]*question
	byID      map[string]*question
	runs      map[id.EventID]*runMsg
	runByID   map[string]*runMsg
	pending   map[string]pendingAns // token → the answer awaiting phei
	seen      map[id.EventID]time.Time
	answers   chan driver.Answer
	initial   bool // the sync being handled is the first: old events
}

type question struct {
	d         driver.Delivery
	room      id.RoomID
	event     id.EventID
	reactions []id.EventID // the bot's offered reactions
	closed    bool
}

// runMsg is the message that shows a run; people reply in its thread to
// prompt the agent, or react to stop it or ask for its status.
type runMsg struct {
	runID     string
	room      id.RoomID
	event     id.EventID
	reactions []id.EventID // the bot's offered ⏹ and 🔄
	ended     bool
}

type pendingAns struct {
	room          id.RoomID
	event, thread id.EventID
	reaction      bool
	command       string // for a back-channel message: what was sent
	at            time.Time
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	d.mu.Lock()
	secure := d.cfg.Encryption != nil
	d.mu.Unlock()
	return driver.Info{
		Name:    "matrix",
		Version: "0.1.0",
		// Only end-to-end encrypted DMs count as secure: a homeserver keeps
		// plain messages, and federation copies them to other servers.
		Capabilities: driver.Capabilities{FreeText: true, Forms: true, Threads: true, EditInPlace: true, Secure: secure},
	}, nil
}

func env(value, name string) string {
	if name != "" {
		return os.Getenv(name)
	}
	return value
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("matrix: %w", err)
	}
	c.AccessToken = env(c.AccessToken, c.AccessTokenEnv)
	c.Password = env(c.Password, c.PasswordEnv)
	c.Homeserver = strings.TrimSuffix(c.Homeserver, "/")
	if c.DeviceID == "" {
		c.DeviceID = "PHEI"
	}
	if c.DeviceName == "" {
		c.DeviceName = "phei"
	}
	switch {
	case c.Homeserver == "" || c.UserID == "":
		return errors.New("matrix: homeserver and user_id are required")
	case c.AccessToken == "" && c.Password == "":
		return errors.New("matrix: access_token (or access_token_env) or password (or password_env) is required")
	}
	if _, _, err := id.UserID(c.UserID).Parse(); err != nil {
		return fmt.Errorf("matrix: user_id: %w", err)
	}
	if e := c.Encryption; e != nil {
		e.PickleKey = env(e.PickleKey, e.PickleKeyEnv)
		e.RecoveryKey = env(e.RecoveryKey, e.RecoveryKeyEnv)
		switch {
		case e.Store == "" || e.PickleKey == "":
			return errors.New("matrix: encryption needs store and pickle_key (or pickle_key_env)")
		case e.ShareKeysWith != "" && e.ShareKeysWith != "all" && e.ShareKeysWith != "cross-signed":
			return fmt.Errorf("matrix: encryption.share_keys_with is all or cross-signed, not %q", e.ShareKeysWith)
		}
		if !cryptoAvailable {
			return errors.New("matrix: this build has no end-to-end encryption; build the plugin with -tags goolm (and cgo)")
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = c
	if d.rooms == nil {
		d.rooms, d.dms, d.warned = map[id.UserID]id.RoomID{}, map[id.RoomID]bool{}, map[id.RoomID]bool{}
		d.questions, d.byID = map[id.EventID]*question{}, map[string]*question{}
		d.runs, d.runByID = map[id.EventID]*runMsg{}, map[string]*runMsg{}
		d.pending, d.seen = map[string]pendingAns{}, map[id.EventID]time.Time{}
	}
	return nil
}

// logf writes to stderr, which phei logs as the plugin's output.
func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "matrix: "+format+"\n", args...) }

// client connects on first use: logs in if needed and loads the crypto
// store. A failure is returned and retried on the next use.
func (d *Driver) client(ctx context.Context) (*mautrix.Client, error) {
	d.startMu.Lock()
	defer d.startMu.Unlock()
	if cli := d.cur(); cli != nil {
		return cli, nil
	}
	d.mu.Lock()
	c := d.cfg
	d.mu.Unlock()
	cli, err := mautrix.NewClient(c.Homeserver, id.UserID(c.UserID), c.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("matrix: %w", err)
	}
	if d.HTTP != nil {
		cli.Client = d.HTTP
	}
	cli.Log = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, NoColor: true}).Level(zerolog.WarnLevel).With().Timestamp().Logger()
	cli.DefaultHTTPRetries = 2
	cli.StateStore = nil // the crypto helper brings a persistent one
	syncer := mautrix.NewDefaultSyncer()
	cli.Syncer = syncer

	if c.Encryption != nil {
		closeFn, err := setupCrypto(ctx, cli, c, d.onUndecryptable)
		if err != nil {
			return nil, fmt.Errorf("matrix: encryption: %w", err)
		}
		d.closeFn = closeFn
	} else {
		cli.StateStore = mautrix.NewMemoryStateStore()
		if c.AccessToken == "" {
			if _, err := cli.Login(ctx, &mautrix.ReqLogin{
				Type:                     mautrix.AuthTypePassword,
				Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: c.UserID},
				Password:                 c.Password,
				DeviceID:                 id.DeviceID(c.DeviceID),
				InitialDeviceDisplayName: c.DeviceName,
				StoreCredentials:         true,
			}); err != nil {
				return nil, fmt.Errorf("matrix: log in: %w", err)
			}
		}
		syncer.OnEvent(cli.StateStoreSyncHandler)
	}
	who, err := cli.Whoami(ctx)
	if err != nil {
		if d.closeFn != nil {
			_ = d.closeFn()
			d.closeFn = nil
		}
		return nil, fmt.Errorf("matrix: whoami: %w", err)
	}
	if who.UserID != id.UserID(c.UserID) {
		return nil, fmt.Errorf("matrix: the token belongs to %s, not %s", who.UserID, c.UserID)
	}
	if cli.DeviceID == "" {
		cli.DeviceID = who.DeviceID
	}

	syncer.OnSync(func(_ context.Context, _ *mautrix.RespSync, since string) bool {
		d.mu.Lock()
		d.initial = since == ""
		d.mu.Unlock()
		return true
	})
	syncer.OnEventType(event.EventMessage, d.onMessage)
	syncer.OnEventType(event.EventReaction, d.onReaction)
	syncer.OnEventType(event.EventEncrypted, d.onEncrypted)
	syncer.OnEventType(event.StateMember, d.onMember)
	d.mu.Lock()
	d.cli = cli
	d.mu.Unlock()
	return cli, nil
}

// Refs are "<room>|<event>|<question or run id>".
func ref(room id.RoomID, ev id.EventID, item string) string {
	return string(room) + "|" + string(ev) + "|" + item
}

func parseRef(s string) (id.RoomID, id.EventID, string, error) {
	p := strings.Split(s, "|")
	if len(p) != 3 {
		return "", "", "", fmt.Errorf("not a matrix ref: %q", s)
	}
	return id.RoomID(p[0]), id.EventID(p[1]), p[2], nil
}

func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	user := id.UserID(del.Recipient)
	if _, _, err := user.Parse(); err != nil {
		return "", fmt.Errorf("matrix: the user has no matrix address (a Matrix ID like @alice:example.org): %q", del.Recipient)
	}
	cli, err := d.client(ctx)
	if err != nil {
		return "", err
	}
	room, err := d.room(ctx, cli, user)
	if err != nil {
		return "", err
	}
	ev, err := send(ctx, cli, room, render(del), nil)
	if err != nil {
		return "", fmt.Errorf("matrix: %w", err)
	}
	if del.Event == driver.EventStart && del.RunID != "" {
		d.offerRun(ctx, cli, &runMsg{runID: del.RunID, room: room, event: ev})
	}
	if del.Event == driver.EventAsk {
		q := &question{d: del, room: room, event: ev}
		d.mu.Lock()
		d.questions[ev], d.byID[del.QuestionID] = q, q
		d.mu.Unlock()
		for _, key := range offered(del) {
			resp, err := cli.SendReaction(ctx, room, ev, key)
			if err != nil {
				logf("could not offer %s: %v", key, err)
				break
			}
			d.mu.Lock()
			q.reactions = append(q.reactions, resp.EventID)
			d.mu.Unlock()
		}
	}
	return ref(room, ev, del.QuestionID+del.RunID), nil
}

func (d *Driver) Update(ctx context.Context, r string, del driver.Delivery) error {
	room, ev, item, err := parseRef(r)
	if err != nil {
		return err
	}
	cli, err := d.client(ctx)
	if err != nil {
		return err
	}
	if strings.HasPrefix(item, "r_") {
		if del.Status != "" && del.Status != "active" {
			d.endRun(ctx, cli, item)
		} else {
			d.knowRun(room, ev, item)
		}
	}
	return edit(ctx, cli, room, ev, render(del))
}

// Reactions the bot offers under a run, and what clicking them sends.
const (
	reactStop   = "⏹️"
	reactStatus = "🔄"
)

// offerRun remembers a run's message and puts ⏹ and 🔄 under it.
func (d *Driver) offerRun(ctx context.Context, cli *mautrix.Client, r *runMsg) {
	d.mu.Lock()
	d.runs[r.event], d.runByID[r.runID] = r, r
	d.mu.Unlock()
	for _, key := range []string{reactStop, reactStatus} {
		resp, err := cli.SendReaction(ctx, r.room, r.event, key)
		if err != nil {
			logf("could not offer %s: %v", key, err)
			return
		}
		d.mu.Lock()
		r.reactions = append(r.reactions, resp.EventID)
		d.mu.Unlock()
	}
}

// knowRun remembers an active run the bot showed before it restarted, so
// a message straight into the DM can reach it again.
func (d *Driver) knowRun(room id.RoomID, ev id.EventID, runID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.runByID[runID]; !ok {
		r := &runMsg{runID: runID, room: room, event: ev}
		d.runs[ev], d.runByID[runID] = r, r
	}
}

// activeRuns are the runs in room whose agents still listen.
func (d *Driver) activeRuns(room id.RoomID) []*runMsg {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*runMsg
	for _, r := range d.runByID {
		if r.room == room && !r.ended {
			out = append(out, r)
		}
	}
	return out
}

// endRun withdraws what the bot offered under an ended run.
func (d *Driver) endRun(ctx context.Context, cli *mautrix.Client, runID string) {
	d.mu.Lock()
	r, ok := d.runByID[runID]
	var offered []id.EventID
	if ok {
		r.ended = true
		offered, r.reactions = r.reactions, nil
	}
	d.mu.Unlock()
	for _, re := range offered {
		if _, err := cli.RedactEvent(ctx, r.room, re); err != nil {
			logf("could not withdraw a reaction: %v", err)
		}
	}
}

func (d *Driver) Close(ctx context.Context, r string, c driver.Close) error {
	room, ev, item, err := parseRef(r)
	if err != nil || !strings.HasPrefix(item, "q_") {
		return err // a run's last Update already shows how it ended
	}
	cli, err := d.client(ctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	var del *driver.Delivery
	var offered []id.EventID
	if q, ok := d.byID[item]; ok {
		q.closed = true
		del = &q.d
		offered, q.reactions = q.reactions, nil
	}
	d.mu.Unlock()
	// The offered reactions go: the question cannot be answered any more.
	for _, re := range offered {
		if _, err := cli.RedactEvent(ctx, room, re); err != nil {
			logf("could not withdraw a reaction: %v", err)
		}
	}
	return edit(ctx, cli, room, ev, renderSettled(del, item, c))
}

func (d *Driver) HandleInbound(context.Context, driver.InboundRequest) (driver.InboundResponse, error) {
	return driver.InboundResponse{Status: http.StatusNotFound}, nil
}

// Answers follows the bot's rooms over /sync until ctx ends, reconnecting
// as needed, and turns replies and reactions to questions into answers.
func (d *Driver) Answers(ctx context.Context) (<-chan driver.Answer, error) {
	ch := make(chan driver.Answer)
	d.mu.Lock()
	d.answers = ch
	d.mu.Unlock()
	go func() {
		defer close(ch)
		defer d.shutdown()
		wait := d.Backoff
		if wait == 0 {
			wait = time.Second
		}
		first := wait
		for ctx.Err() == nil {
			cli, err := d.client(ctx)
			if err == nil {
				start := time.Now()
				err = cli.SyncWithContext(ctx)
				if time.Since(start) > time.Minute {
					wait = first // it was up for a while: start over
				}
			}
			if ctx.Err() != nil {
				return
			}
			logf("sync stopped: %v (retrying in %s)", err, wait)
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

func (d *Driver) shutdown() {
	d.startMu.Lock()
	defer d.startMu.Unlock()
	if d.closeFn != nil {
		if err := d.closeFn(); err != nil {
			logf("closing the crypto store: %v", err)
		}
		d.closeFn = nil
	}
	d.mu.Lock()
	d.cli = nil
	d.mu.Unlock()
}

// cur is the connected client, or nil.
func (d *Driver) cur() *mautrix.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cli
}

// itemMarker finds the question or run a message of the bot's shows.
var itemMarker = regexp.MustCompile(`phei ((?:q|r)_[0-9a-f]+)`)

// fresh reports whether ev is one to handle: not the bot's own, not from
// the first sync (history), not seen before.
func (d *Driver) fresh(ev *event.Event) bool {
	if ev.Sender == id.UserID(d.cfg.UserID) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.initial {
		return false
	}
	if _, dup := d.seen[ev.ID]; dup {
		return false
	}
	now := time.Now()
	d.seen[ev.ID] = now
	for k, at := range d.seen {
		if now.Sub(at) > time.Hour {
			delete(d.seen, k)
		}
	}
	return true
}

func (d *Driver) onMessage(ctx context.Context, ev *event.Event) {
	m := ev.Content.AsMessage()
	if m == nil || d.plainInEncrypted(ctx, ev) || !d.fresh(ev) {
		return
	}
	if m.RelatesTo != nil && m.RelatesTo.Type == event.RelReplace {
		return // an edit: the first version counted
	}
	if m.MsgType == event.MsgNotice {
		return // other bots
	}
	m.RemoveReplyFallback()
	text := strings.TrimSpace(m.Body)
	if text == "" {
		return
	}
	if runID, root := d.runThread(ctx, ev, m); runID != "" {
		d.toRun(ctx, ev, runID, root, text)
		return
	}
	if qid, thread := d.questionThread(ctx, ev, m); qid != "" {
		d.answer(ctx, ev, qid, thread, text)
		return
	}
	d.straight(ctx, ev, text)
}

// toRun hands a message about a run to phei for its agent.
func (d *Driver) toRun(ctx context.Context, ev *event.Event, runID string, root id.EventID, text string) {
	cmd, prompt := command(text)
	d.hand(ctx, driver.Answer{Command: cmd, RunID: runID, Identity: string(ev.Sender), Text: prompt},
		pendingAns{room: ev.RoomID, event: ev.ID, thread: root, command: cmd})
}

func (d *Driver) answer(ctx context.Context, ev *event.Event, qid string, thread id.EventID, text string) {
	d.hand(ctx, driver.Answer{QuestionID: qid, Identity: string(ev.Sender), Text: text},
		pendingAns{room: ev.RoomID, event: ev.ID, thread: thread})
}

// straight handles a message outside any question's or run's thread: it
// goes to the only open question, or else to the only active run, so
// people don't have to find a thread when there is just one thing to talk
// to. !stop and !status always mean a run. With several of a kind, the
// bot asks for the thread instead of guessing.
func (d *Driver) straight(ctx context.Context, ev *event.Event, text string) {
	d.mu.Lock()
	var open []*question
	for _, q := range d.questions {
		if q.room == ev.RoomID && !q.closed {
			open = append(open, q)
		}
	}
	dm := d.dms[ev.RoomID]
	d.mu.Unlock()
	runs := d.activeRuns(ev.RoomID)
	tell := func(text string) { d.say(ctx, ev.RoomID, "", ev.ID, text) }
	const several = "Several agents are running here; please reply in the thread of the run you mean " +
		"(or react ⏹ on it to stop it, 🔄 for its status)."

	if cmd, _ := command(text); cmd != driver.CommandPrompt {
		switch {
		case len(runs) == 1:
			d.toRun(ctx, ev, runs[0].runID, runs[0].event, text)
		case len(runs) > 1:
			tell(several)
		case dm || len(open) > 0:
			tell("No agent is running here right now.")
		}
		return
	}
	switch {
	case len(open) == 1:
		d.answer(ctx, ev, open[0].d.QuestionID, open[0].event, text)
	case len(open) > 1:
		tell("Several questions are open; please reply in the thread of the one you are answering.")
	case len(runs) == 1:
		d.toRun(ctx, ev, runs[0].runID, runs[0].event, text)
	case len(runs) > 1:
		tell(several)
	case dm:
		tell("No question is open and no agent is running here right now.")
	}
}

// command reads a message in a run's thread: !stop and !status are those
// commands, anything else is a prompt for the agent.
func command(text string) (cmd, prompt string) {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "!stop", "/stop":
		return driver.CommandStop, ""
	case "!status", "/status":
		return driver.CommandStatus, ""
	}
	return driver.CommandPrompt, text
}

// relTarget is the event a message is about: its thread's root, or the
// message it replies to.
func relTarget(m *event.MessageEventContent) id.EventID {
	switch rel := m.RelatesTo; {
	case rel == nil:
		return ""
	case rel.Type == event.RelThread:
		return rel.EventID
	case rel.InReplyTo != nil:
		return rel.InReplyTo.EventID
	}
	return ""
}

// runThread is the run a message is about: the run whose message is the
// root of its thread, or the one it replies to.
func (d *Driver) runThread(ctx context.Context, ev *event.Event, m *event.MessageEventContent) (runID string, root id.EventID) {
	target := relTarget(m)
	if target == "" {
		return "", ""
	}
	if kind, item := d.itemOf(ctx, ev.RoomID, target); kind == "r" {
		return item, target
	}
	return "", ""
}

// reactionCommand is what a reaction on a run's message sends, if anything.
func reactionCommand(key string) string {
	switch strings.ReplaceAll(key, "\ufe0f", "") {
	case "⏹", "🛑", "✋":
		return driver.CommandStop
	case "🔄", "🔁", "❓", "❔":
		return driver.CommandStatus
	}
	return ""
}

func (d *Driver) onReaction(ctx context.Context, ev *event.Event) {
	r := ev.Content.AsReaction()
	if r == nil || r.RelatesTo.Type != event.RelAnnotation || d.plainInEncrypted(ctx, ev) || !d.fresh(ev) {
		return
	}
	d.mu.Lock()
	q, ok := d.questions[r.RelatesTo.EventID]
	d.mu.Unlock()
	var qid string
	if ok {
		if q.closed {
			return
		}
		qid = q.d.QuestionID
	} else {
		kind, item := d.itemOf(ctx, ev.RoomID, r.RelatesTo.EventID)
		if kind == "r" {
			// Other reactions on a run are just reactions.
			if cmd := reactionCommand(r.RelatesTo.Key); cmd != "" {
				d.hand(ctx, driver.Answer{Command: cmd, RunID: item, Identity: string(ev.Sender)},
					pendingAns{room: ev.RoomID, event: ev.ID, thread: r.RelatesTo.EventID, reaction: true, command: cmd})
			}
			return
		}
		if kind != "q" {
			return
		}
		qid = item
	}
	d.hand(ctx, driver.Answer{QuestionID: qid, Identity: string(ev.Sender), Text: reactionText(r.RelatesTo.Key)},
		pendingAns{room: ev.RoomID, event: ev.ID, thread: r.RelatesTo.EventID, reaction: true})
}

// onUndecryptable tells the person when the bot could not decrypt what
// they sent (with encryption on), so they do not wait for nothing.
func (d *Driver) onUndecryptable(ctx context.Context, ev *event.Event) {
	if !d.fresh(ev) {
		return
	}
	d.say(ctx, ev.RoomID, "", ev.ID, "I could not decrypt this message, so it did not reach phei. "+
		"Please send it again, or answer in phei.")
}

// plainInEncrypted reports whether ev came unencrypted into an encrypted
// room while the bot reads encrypted messages. People's clients encrypt
// there; a plain event is the homeserver's (or someone with its access)
// and must not count as theirs.
func (d *Driver) plainInEncrypted(ctx context.Context, ev *event.Event) bool {
	if ev.Mautrix.WasEncrypted || d.cfg.Encryption == nil {
		return false
	}
	cli := d.cur()
	if cli == nil {
		return false
	}
	if cli.StateStore != nil {
		if enc, err := cli.StateStore.IsEncrypted(ctx, ev.RoomID); err == nil && enc {
			return d.ignorePlain(ev)
		}
	}
	var enc event.EncryptionEventContent
	if cli.StateEvent(ctx, ev.RoomID, event.StateEncryption, "", &enc) == nil && enc.Algorithm != "" {
		return d.ignorePlain(ev)
	}
	return false
}

func (d *Driver) ignorePlain(ev *event.Event) bool {
	logf("ignoring an unencrypted %s from %s in encrypted room %s", ev.Type.Type, ev.Sender, ev.RoomID)
	return true
}

// onEncrypted sees encrypted events without encryption on: the bot cannot
// read them. (With encryption on, the crypto helper decrypts them and
// hands them on as their real type.)
func (d *Driver) onEncrypted(ctx context.Context, ev *event.Event) {
	if d.cfg.Encryption != nil || !d.fresh(ev) {
		return
	}
	d.mu.Lock()
	warned := d.warned[ev.RoomID]
	d.warned[ev.RoomID] = true
	d.mu.Unlock()
	if !warned {
		d.say(ctx, ev.RoomID, "", "", "I can't read encrypted messages here: phei's Matrix bot runs without end-to-end encryption. "+
			"I'll ask you in an unencrypted direct chat; please answer there, or in phei.")
	}
}

// onMember joins direct chats people invite the bot to, so a DM someone
// starts with it works too.
func (d *Driver) onMember(ctx context.Context, ev *event.Event) {
	if ev.StateKey == nil {
		return
	}
	if *ev.StateKey != d.cfg.UserID {
		// Someone left their DM with the bot: find or start another next time.
		if m := ev.Content.AsMember(); m != nil && (m.Membership == event.MembershipLeave || m.Membership == event.MembershipBan) {
			user := id.UserID(*ev.StateKey)
			d.mu.Lock()
			if d.rooms[user] == ev.RoomID {
				delete(d.rooms, user)
			}
			d.mu.Unlock()
		}
		return
	}
	m := ev.Content.AsMember()
	if m == nil || m.Membership != event.MembershipInvite || !m.IsDirect {
		return
	}
	cli := d.cur()
	if cli == nil {
		return
	}
	if _, err := cli.JoinRoomByID(ctx, ev.RoomID); err != nil {
		logf("could not join %s: %v", ev.RoomID, err)
		return
	}
	if err := addDirect(ctx, cli, ev.Sender, ev.RoomID); err != nil {
		logf("could not note the DM with %s: %v", ev.Sender, err)
	}
}

func (d *Driver) hand(ctx context.Context, a driver.Answer, p pendingAns) {
	a.Token = newToken()
	now := time.Now()
	p.at = now
	d.mu.Lock()
	for t, old := range d.pending {
		if now.Sub(old.at) > 10*time.Minute {
			delete(d.pending, t)
		}
	}
	d.pending[a.Token] = p
	ch := d.answers
	d.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- a:
	case <-ctx.Done():
	}
}

// questionThread is the question a message is about: the root of its
// thread, or the message it replies to.
func (d *Driver) questionThread(ctx context.Context, ev *event.Event, m *event.MessageEventContent) (qid string, thread id.EventID) {
	target := relTarget(m)
	if target == "" {
		return "", ""
	}
	if kind, qid := d.itemOf(ctx, ev.RoomID, target); kind == "q" {
		return qid, target
	}
	return "", ""
}

// itemOf says what the bot's message ev shows: a question ("q", its id)
// or a run ("r", its id), or neither (""). It knows the ones it sent, and
// after a restart finds the marker in the message's text.
func (d *Driver) itemOf(ctx context.Context, room id.RoomID, ev id.EventID) (kind, item string) {
	d.mu.Lock()
	q, isQ := d.questions[ev]
	r, isR := d.runs[ev]
	d.mu.Unlock()
	switch {
	case isQ:
		return "q", q.d.QuestionID
	case isR:
		return "r", r.runID
	}
	cli := d.cur()
	if cli == nil {
		return "", ""
	}
	parent, err := fetch(ctx, cli, room, ev)
	if err != nil || parent.Sender != id.UserID(d.cfg.UserID) {
		return "", ""
	}
	pm := parent.Content.AsMessage()
	if pm == nil || (pm.RelatesTo != nil && pm.RelatesTo.Type == event.RelReplace) {
		return "", ""
	}
	// phei's marker is the last line; agent text above may carry a fake.
	if all := itemMarker.FindAllStringSubmatch(pm.Body, -1); len(all) > 0 {
		sub := all[len(all)-1]
		return sub[1][:1], sub[1]
	}
	return "", ""
}

func (d *Driver) say(ctx context.Context, room id.RoomID, thread, replyTo id.EventID, text string) {
	cli := d.cur()
	if cli == nil {
		return
	}
	if _, err := send(ctx, cli, room, msg{body: text, formatted: esc(text)}, &relation{thread: thread, replyTo: replyTo}); err != nil {
		logf("could not reply: %v", err)
	}
}

// CompleteInbound tells the person how phei took their answer: a ✅ on a
// reply, or why not, in the question's thread.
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
	cli := d.cli
	d.mu.Unlock()
	if !ok || len(results) == 0 || cli == nil {
		return driver.InboundResponse{}, nil
	}
	res := results[0]
	if p.command != "" {
		d.completeCommand(ctx, cli, p, res)
		return driver.InboundResponse{}, nil
	}
	var text string
	switch {
	case res.Accepted:
		if !p.reaction {
			if _, err := cli.SendReaction(ctx, p.room, p.event, "✅"); err != nil {
				logf("could not react: %v", err)
			}
		}
		return driver.InboundResponse{}, nil
	case res.Status == "answered":
		text = fmt.Sprintf("This was already answered by %s via %s: %s", res.AnsweredBy, res.AnsweredVia, display(del, res.Value))
	case res.Status == "expired" || res.Status == "cancelled":
		text = "This question is closed."
	default:
		text = "phei did not take that: " + strings.TrimPrefix(res.Error, "invalid answer: ")
	}
	reply := p.event
	if p.reaction {
		reply = "" // a reaction cannot be replied to; the thread says it
	}
	d.say(ctx, p.room, p.thread, reply, text)
	return driver.InboundResponse{}, nil
}

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// completeCommand tells the person how phei took their message for an
// agent: a ✅ on a prompt, a note in the run's thread for a reaction, or
// why not.
func (d *Driver) completeCommand(ctx context.Context, cli *mautrix.Client, p pendingAns, res driver.AnswerResult) {
	if !res.Accepted {
		reply := p.event
		if p.reaction {
			reply = ""
		}
		d.say(ctx, p.room, p.thread, reply, "phei did not pass that on: "+res.Error)
		return
	}
	switch {
	case !p.reaction:
		if _, err := cli.SendReaction(ctx, p.room, p.event, "✅"); err != nil {
			logf("could not react: %v", err)
		}
	case p.command == driver.CommandStop:
		d.say(ctx, p.room, p.thread, "", "⏹ Asked the agent to stop. It sees this with its next phei call.")
	default:
		d.say(ctx, p.room, p.thread, "", "🔄 Asked the agent for its status. It answers by updating this run.")
	}
}
