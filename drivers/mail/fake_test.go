package mail

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// fake is a mail server: SMTP takes what phei sends, and IMAP holds the
// mailbox replies arrive in.
type fake struct {
	t        *testing.T
	smtpAddr string
	imapAddr string
	user     *imapmemserver.User

	mu   sync.Mutex
	sent []sentMail
}

type sentMail struct {
	from string
	to   []string
	raw  []byte
	h    gomail.Header
	text string
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t}

	ss := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) { return &smtpSession{f: f}, nil }))
	ss.Domain, ss.AllowInsecureAuth = "localhost", true
	ss.ErrorLog = log.New(io.Discard, "", 0)
	sl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ss.Serve(sl) }()
	t.Cleanup(func() { ss.Close() })
	f.smtpAddr = sl.Addr().String()

	mem := imapmemserver.New()
	f.user = imapmemserver.NewUser("phei@example.com", "imap-secret")
	if err := f.user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(f.user)
	is := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}},
		InsecureAuth: true,
		Logger:       log.New(io.Discard, "", 0),
	})
	il, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = is.Serve(il) }()
	t.Cleanup(func() { is.Close() })
	f.imapAddr = il.Addr().String()
	return f
}

func hostPort(addr string) (string, int) {
	h, p, _ := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(p)
	return h, n
}

// config is the driver config for the fake.
func (f *fake) config(extra map[string]any) json.RawMessage {
	sh, sp := hostPort(f.smtpAddr)
	ih, ip := hostPort(f.imapAddr)
	c := map[string]any{
		"from":   "phei <phei@example.com>",
		"secret": "s3cret",
		"smtp":   map[string]any{"host": sh, "port": sp, "security": "none", "username": "phei", "password": "smtp-secret"},
		"imap":   map[string]any{"host": ih, "port": ip, "security": "none", "username": "phei@example.com", "password": "imap-secret"},
	}
	for k, v := range extra {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return b
}

// receive puts a mail into phei's mailbox.
func (f *fake) receive(raw []byte) {
	if _, err := f.user.Append("INBOX", bytes.NewReader(raw), &imap.AppendOptions{Time: time.Now()}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fake) mails(to string) []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sentMail
	for _, m := range f.sent {
		for _, r := range m.to {
			if r == to {
				out = append(out, m)
			}
		}
	}
	return out
}

type smtpSession struct {
	f      *fake
	authed bool
	from   string
	to     []string
}

func (s *smtpSession) AuthMechanisms() []string { return []string{sasl.Plain} }
func (s *smtpSession) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, user, pass string) error {
		if user != "phei" || pass != "smtp-secret" {
			return errors.New("bad credentials")
		}
		s.authed = true
		return nil
	}), nil
}
func (s *smtpSession) Mail(from string, _ *smtp.MailOptions) error {
	if !s.authed {
		return errors.New("authenticate first")
	}
	s.from = from
	return nil
}
func (s *smtpSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	s.to = append(s.to, to)
	return nil
}
func (s *smtpSession) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m := sentMail{from: s.from, to: s.to, raw: raw}
	mr, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	m.h = mr.Header
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		if t, _, _ := p.Header.(*gomail.InlineHeader).ContentType(); t == "text/plain" {
			b, _ := io.ReadAll(p.Body)
			m.text = string(b)
		}
	}
	s.f.mu.Lock()
	s.f.sent = append(s.f.sent, m)
	s.f.mu.Unlock()
	return nil
}
func (s *smtpSession) Reset()        { s.from, s.to = "", nil }
func (s *smtpSession) Logout() error { return nil }

// reply is a mail from from answering m, as a mail client writes it.
func reply(from string, m sentMail, body string) []byte {
	to := m.h.Get("Reply-To")
	if to == "" {
		to = m.h.Get("From")
	}
	id, _ := m.h.MessageID()
	subject, _ := m.h.Subject()
	var sb strings.Builder
	sb.WriteString("From: " + from + "\r\nTo: " + to + "\r\nSubject: Re: " + subject + "\r\n")
	sb.WriteString("Message-ID: <reply-" + newToken() + "@client.example>\r\n")
	if id != "" {
		sb.WriteString("In-Reply-To: <" + id + ">\r\nReferences: <" + id + ">\r\n")
	}
	sb.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
	sb.WriteString(strings.ReplaceAll(body, "\n", "\r\n"))
	return []byte(sb.String())
}
