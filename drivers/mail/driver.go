// Package mail is the phei driver for plain e-mail: SMTP out, IMAP in.
//
// Every question carries the signed answer link. With an IMAP mailbox
// configured, people can also answer by replying. A reply is matched to its
// question by a tag that only the mail phei sent carries: it is in the
// plus-address of Reply-To and in the Message-ID, and it is signed for the
// recipient, so it only counts coming from that address.
package mail

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	netmail "net/mail"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dateo/phei/pkg/driver"
)

// Endpoint is a mail server phei talks to.
type Endpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Security is tls (implicit TLS), starttls or none. Empty means tls on
	// ports 465 and 993, else starttls.
	Security    string `json:"security"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	PasswordEnv string `json:"password_env"`
}

// IMAP is the mailbox replies arrive in.
type IMAP struct {
	Endpoint
	// Mailbox is the folder to watch; empty means INBOX.
	Mailbox string `json:"mailbox"`
	// PollInterval is how often to look for mail when the server has no
	// IDLE; empty means a minute.
	PollInterval string `json:"poll_interval"`
}

// Config is the drivers.mail section of phei's config.
type Config struct {
	// From is the sender, e.g. "phei <phei@example.com>".
	From string `json:"from"`
	// ReplyTo is the address replies go to, when it is not From. Its
	// mailbox is the one IMAP watches.
	ReplyTo string   `json:"reply_to"`
	SMTP    Endpoint `json:"smtp"`
	// IMAP, when set, has phei read replies.
	IMAP *IMAP `json:"imap"`
	// PlusAddressing puts the reply tag into Reply-To as
	// local+tag@domain, so even a fresh mail to that address (a mailto
	// link) answers. Default true; turn it off when the mail server does
	// not deliver plus-addresses to the mailbox.
	PlusAddressing *bool `json:"plus_addressing"`
	// Confirm has phei tell people by mail that it took their reply.
	// Default true. Replies it cannot take are always explained.
	Confirm *bool `json:"confirm"`
	// Secret signs the reply tags; SecretEnv names an environment variable
	// holding it. Without one, replies to mails sent before a restart of
	// the plugin are not taken.
	Secret    string `json:"secret"`
	SecretEnv string `json:"secret_env"`
	// TrustedAuthServID, when set, takes replies only when the topmost
	// Authentication-Results header is of this server and says dmarc=pass
	// for the From domain. Without it, a reply is taken on its From
	// address and tag alone.
	TrustedAuthServID string `json:"trusted_authserv_id"`
}

// Driver serves the mail channel.
type Driver struct {
	driver.Base
	// Backoff is the first wait before reconnecting to IMAP; it doubles up
	// to a minute. Zero means a second.
	Backoff time.Duration

	cfg     Config
	from    *netmail.Address
	replyTo *netmail.Address
	secret  []byte
	poll    time.Duration

	mu        sync.Mutex
	questions map[string]*asked       // question id → what was asked
	pending   map[string]pendingReply // token → the reply awaiting phei
	sentTo    map[string][]time.Time  // address → when phei last answered it
	answers   chan driver.Answer
}

// MaxRepliesPerHour caps the mails phei sends back to one address, so a
// misbehaving autoresponder cannot keep a conversation with it going.
const MaxRepliesPerHour = 20

// asked is a question sent, kept a while after it closed to word replies
// about it.
type asked struct {
	d      driver.Delivery
	closed time.Time
}

// pendingReply is a reply handed to phei, to answer once phei took it.
type pendingReply struct {
	in incoming
	at time.Time
}

var _ driver.Driver = (*Driver)(nil)

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:    "mail",
		Version: "0.1.0",
		// Mail is not end to end: sensitive questions only get the link.
		Capabilities: driver.Capabilities{FreeText: true, Forms: true, Threads: true},
	}, nil
}

func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	from, err := netmail.ParseAddress(c.From)
	if err != nil {
		return fmt.Errorf("mail: from: %w", err)
	}
	replyTo := from
	if c.ReplyTo != "" {
		if replyTo, err = netmail.ParseAddress(c.ReplyTo); err != nil {
			return fmt.Errorf("mail: reply_to: %w", err)
		}
	}
	if err := c.SMTP.resolve("smtp", 587); err != nil {
		return err
	}
	poll := time.Minute
	if c.IMAP != nil {
		if err := c.IMAP.resolve("imap", 993); err != nil {
			return err
		}
		if c.IMAP.Mailbox == "" {
			c.IMAP.Mailbox = "INBOX"
		}
		if c.IMAP.PollInterval != "" {
			if poll, err = time.ParseDuration(c.IMAP.PollInterval); err != nil || poll < time.Second {
				return fmt.Errorf("mail: imap.poll_interval: %q is not a duration of a second or more", c.IMAP.PollInterval)
			}
		}
	}
	if c.SecretEnv != "" {
		c.Secret = os.Getenv(c.SecretEnv)
	}
	secret := []byte(c.Secret)
	if len(secret) == 0 {
		secret = make([]byte, 32)
		_, _ = rand.Read(secret)
		if c.IMAP != nil {
			logf("no secret set: replies to mails sent before a restart will not be taken")
		}
	}
	if c.IMAP != nil && c.TrustedAuthServID == "" {
		logf("trusted_authserv_id is not set: replies are taken on their From address, which is easy to forge; " +
			"set it to your mail server's authserv-id to require dmarc=pass")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg, d.from, d.replyTo, d.secret, d.poll = c, from, replyTo, secret, poll
	if d.questions == nil {
		d.questions, d.pending, d.sentTo = map[string]*asked{}, map[string]pendingReply{}, map[string][]time.Time{}
	}
	return nil
}

func (e *Endpoint) resolve(name string, port int) error {
	if e.Host == "" {
		return fmt.Errorf("mail: %s.host is required", name)
	}
	if e.Port == 0 {
		e.Port = port
	}
	switch e.Security {
	case "":
		e.Security = "starttls"
		if e.Port == 465 || e.Port == 993 {
			e.Security = "tls"
		}
	case "tls", "starttls", "none":
	default:
		return fmt.Errorf("mail: %s.security must be tls, starttls or none", name)
	}
	if e.PasswordEnv != "" {
		e.Password = os.Getenv(e.PasswordEnv)
	}
	if e.Username != "" && e.Password == "" {
		return fmt.Errorf("mail: %s.password (or password_env) is required with a username", name)
	}
	return nil
}

func (d *Driver) plus() bool    { return d.cfg.PlusAddressing == nil || *d.cfg.PlusAddressing }
func (d *Driver) confirm() bool { return d.cfg.Confirm == nil || *d.cfg.Confirm }

// replyable says whether a reply to del can answer it.
func (d *Driver) replyable(del driver.Delivery) bool {
	return d.cfg.IMAP != nil && del.Event == driver.EventAsk && !del.Sensitive
}

// Deliver sends one mail. Refs are "<message id>|<question or run id>";
// a mail cannot be changed once sent, so Update and Close do nothing.
func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	if del.Recipient == "" {
		return "", errors.New("mail: the user has no mail address")
	}
	to, err := netmail.ParseAddress(del.Recipient)
	if err != nil {
		return "", fmt.Errorf("mail: recipient: %w", err)
	}
	m, err := d.compose(del, to, time.Now())
	if err != nil {
		return "", fmt.Errorf("mail: %w", err)
	}
	if err := d.send(ctx, to.Address, m.raw); err != nil {
		return "", fmt.Errorf("mail: %w", err)
	}
	if del.Event == driver.EventAsk {
		now := time.Now()
		d.mu.Lock()
		for id, q := range d.questions {
			if !q.closed.IsZero() && now.Sub(q.closed) > time.Hour {
				delete(d.questions, id)
			}
		}
		d.questions[del.QuestionID] = &asked{d: del}
		d.mu.Unlock()
	}
	return m.id + "|" + del.QuestionID + del.RunID, nil
}

func (d *Driver) Close(_ context.Context, ref string, _ driver.Close) error {
	_, item, _ := strings.Cut(ref, "|")
	d.mu.Lock()
	if q, ok := d.questions[item]; ok && q.closed.IsZero() {
		q.closed = time.Now()
	}
	d.mu.Unlock()
	return nil
}

// Answers watches the IMAP mailbox until ctx ends, reconnecting as needed,
// and turns replies to questions into answers. Without IMAP there are none.
func (d *Driver) Answers(ctx context.Context) (<-chan driver.Answer, error) {
	d.mu.Lock()
	if d.cfg.IMAP == nil {
		d.mu.Unlock()
		return nil, nil
	}
	ch := make(chan driver.Answer)
	d.answers = ch
	d.mu.Unlock()
	go func() {
		defer close(ch)
		wait := d.Backoff
		if wait == 0 {
			wait = time.Second
		}
		first := wait
		for ctx.Err() == nil {
			err := d.watch(ctx, func() { wait = first })
			if ctx.Err() != nil {
				return
			}
			logf("imap: %v (retrying in %s)", err, wait)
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

// handle takes one mail from the mailbox. It returns whether the mail was
// for phei, which then marks it read; other mail is left alone.
func (d *Driver) handle(ctx context.Context, in incoming) bool {
	qid, ok := d.questionOf(in)
	if !ok {
		return false
	}
	switch {
	case in.auto:
		logf("ignoring an automatic mail from %s about %s", in.from, qid)
		return true
	case d.cfg.TrustedAuthServID != "" && !authenticated(in.authResults, d.cfg.TrustedAuthServID, in.from):
		logf("ignoring a reply from %s about %s: %s does not vouch for the sender (dmarc=pass)", in.from, qid, d.cfg.TrustedAuthServID)
		return true
	}
	tok := newToken()
	now := time.Now()
	d.mu.Lock()
	for t, p := range d.pending {
		if now.Sub(p.at) > 10*time.Minute {
			delete(d.pending, t)
		}
	}
	d.pending[tok] = pendingReply{in: in, at: now}
	ch := d.answers
	d.mu.Unlock()
	select {
	case ch <- driver.Answer{QuestionID: qid, Identity: in.from, Text: in.text, Token: tok}:
	case <-ctx.Done():
	}
	return true
}

// CompleteInbound tells the person by mail how phei took their reply.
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
	var text string
	switch {
	case res.Accepted:
		if !d.confirm() {
			return driver.InboundResponse{}, nil
		}
		text = "Thanks, phei passed your answer on: " + display(del, res.Value)
	case res.Status == "answered":
		text = fmt.Sprintf("This was already answered by %s via %s: %s", res.AnsweredBy, res.AnsweredVia, display(del, res.Value))
	case res.Status == "expired" || res.Status == "cancelled":
		text = "This question is closed."
	default:
		text = "phei did not take that: " + strings.TrimPrefix(res.Error, "invalid answer: ")
		if del != nil {
			text += "\n\n" + howToReply(*del)
		}
	}
	if !d.mayAnswer(p.in.from, time.Now()) {
		logf("not answering %s: %d mails in the last hour already", p.in.from, MaxRepliesPerHour)
		return driver.InboundResponse{}, nil
	}
	m, err := d.composeReply(p.in, text, time.Now())
	if err == nil {
		err = d.send(ctx, p.in.from, m.raw)
	}
	if err != nil {
		logf("could not answer %s: %v", p.in.from, err)
	}
	return driver.InboundResponse{}, nil
}

// mayAnswer counts a mail to addr, unless there were too many lately.
func (d *Driver) mayAnswer(addr string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	var recent []time.Time
	for _, at := range d.sentTo[addr] {
		if now.Sub(at) < time.Hour {
			recent = append(recent, at)
		}
	}
	if len(recent) >= MaxRepliesPerHour {
		d.sentTo[addr] = recent
		return false
	}
	d.sentTo[addr] = append(recent, now)
	return true
}

// logf writes to stderr, which phei logs as the plugin's output.
func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "mail: "+format+"\n", args...) }

func newToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
