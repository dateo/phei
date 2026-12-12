package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	gomail "github.com/emersion/go-message/mail"

	"github.com/dateo/phei/pkg/driver"
)

func question(id, kind string) driver.Delivery {
	return driver.Delivery{
		Event: driver.EventAsk, QuestionID: id, Channel: "mail", Recipient: "Alice <Alice@Example.com>",
		Session: driver.Session{ID: "s1", Agent: "claude-code", Principal: "alice"},
		Text:    "Which environment?\nThe deploy is ready.", Kind: kind, AnswerURL: "https://phei.example.com/q/" + id,
		Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}},
	}
}

func configured(t *testing.T, raw string) *Driver {
	t.Helper()
	d := &Driver{}
	if err := d.Configure(context.Background(), json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
	return d
}

const testConfig = `{"from": "phei <phei@example.com>", "secret": "s3cret",
	"smtp": {"host": "smtp.example.com"}, "imap": {"host": "imap.example.com"}}`

func parsed(t *testing.T, raw []byte) (gomail.Header, string, string) {
	t.Helper()
	mr, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var text, htm string
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p.Body)
		switch t, _, _ := p.Header.(*gomail.InlineHeader).ContentType(); t {
		case "text/plain":
			text = string(b)
		case "text/html":
			htm = string(b)
		}
	}
	return mr.Header, text, htm
}

func TestConfigure(t *testing.T) {
	d := configured(t, testConfig)
	if d.cfg.SMTP.Port != 587 || d.cfg.SMTP.Security != "starttls" || d.cfg.IMAP.Port != 993 || d.cfg.IMAP.Security != "tls" || d.cfg.IMAP.Mailbox != "INBOX" {
		t.Fatalf("defaults: %+v %+v", d.cfg.SMTP, d.cfg.IMAP)
	}
	for _, bad := range []string{
		`{"smtp": {"host": "x"}}`,
		`{"from": "phei@example.com"}`,
		`{"from": "phei@example.com", "smtp": {"host": "x", "security": "ssl"}}`,
		`{"from": "phei@example.com", "smtp": {"host": "x", "username": "u"}}`,
		`{"from": "phei@example.com", "smtp": {"host": "x"}, "imap": {"host": "y", "poll_interval": "5ms"}}`,
	} {
		if err := (&Driver{}).Configure(context.Background(), json.RawMessage(bad)); err == nil {
			t.Errorf("took %s", bad)
		}
	}
}

func TestQuestionMail(t *testing.T) {
	d := configured(t, testConfig)
	del := question("q_1a2b", driver.KindChoice)
	to, _ := gomail.ParseAddress(del.Recipient)
	m, err := d.compose(del, to, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	h, text, htm := parsed(t, m.raw)
	tag := d.tag("q_1a2b", "alice@example.com")
	if id, _ := h.MessageID(); id != "phei."+tag+"@example.com" || m.id != id {
		t.Fatalf("message id %q", id)
	}
	if rt, _ := h.AddressList("Reply-To"); len(rt) != 1 || rt[0].Address != "phei+"+tag+"@example.com" {
		t.Fatalf("reply-to %v", rt)
	}
	if s, _ := h.Subject(); s != "[phei] claude-code asks: Which environment?" {
		t.Fatalf("subject %q", s)
	}
	if h.Get("Auto-Submitted") != "auto-generated" || h.Get("X-Phei-Question") != "q_1a2b" {
		t.Fatalf("headers %v", h)
	}
	for _, want := range []string{"claude-code asks:", "The deploy is ready.", "Reply with the number of your choice:", "  2. Production", "Answer in phei: https://phei.example.com/q/q_1a2b"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	// One click answers: a mail to the tagged address saying "2".
	want := "mailto:phei+" + tag + "@example.com?" + strings.ReplaceAll(url.Values{"body": {"2"}, "subject": {"Re: [phei] claude-code asks: Which environment?"}}.Encode(), "+", "%20")
	if !strings.Contains(htm, strings.ReplaceAll(want, "&", "&amp;")) || !strings.Contains(htm, ">Production</a>") {
		t.Fatalf("html lacks the mailto %s:\n%s", want, htm)
	}

	// Sensitive: only the link, and replies are not read.
	del.Sensitive, del.Text, del.Kind, del.Options = true, "An agent needs your answer to a sensitive question.", driver.KindText, nil
	m, _ = d.compose(del, to, time.Now())
	h, text, _ = parsed(t, m.raw)
	if h.Get("Reply-To") != "" || strings.Contains(m.id, tag) || !strings.Contains(text, "Replies to this mail are not read.") {
		t.Fatalf("sensitive: %v\n%s", h, text)
	}
	if s, _ := h.Subject(); s != "[phei] claude-code needs your answer" {
		t.Fatalf("sensitive subject %q", s)
	}
}

func TestRunMailsThread(t *testing.T) {
	d := configured(t, testConfig)
	to, _ := gomail.ParseAddress("alice@example.com")
	run := driver.Delivery{Event: driver.EventStart, RunID: "r_9", Title: "Deploy", Status: "active", Session: driver.Session{Agent: "codex"}}
	start, _ := d.compose(run, to, time.Now())
	run.Event, run.Status, run.Text = driver.EventEnd, "success", "All green."
	end, _ := d.compose(run, to, time.Now())
	h, text, _ := parsed(t, end.raw)
	if start.id != "phei.run.r_9@example.com" || end.id == start.id {
		t.Fatalf("ids %s %s", start.id, end.id)
	}
	if irt, _ := h.MsgIDList("In-Reply-To"); len(irt) != 1 || irt[0] != start.id {
		t.Fatalf("in-reply-to %v", irt)
	}
	if s, _ := h.Subject(); s != "Re: [phei] codex: Deploy" || !strings.Contains(text, "Done") || !strings.Contains(text, "All green.") {
		t.Fatalf("end: %q\n%s", s, text)
	}
}

func TestRepliesMatchOnlyTheirSender(t *testing.T) {
	d := configured(t, testConfig)
	to, _ := gomail.ParseAddress("alice@example.com")
	m, _ := d.compose(question("q_1a2b", driver.KindConfirm), to, time.Now())
	h, _, _ := parsed(t, m.raw)
	sent := sentMail{h: h}
	tag := d.tag("q_1a2b", "alice@example.com")

	for name, c := range map[string]struct {
		raw  []byte
		want bool
	}{
		"reply":                   {reply("Alice <ALICE@example.com>", sent, "yes"), true},
		"someone else":            {reply("mallory@example.com", sent, "yes"), false},
		"mailto, no references":   {[]byte("From: alice@example.com\r\nTo: phei+" + tag + "@example.com\r\nSubject: Re: x\r\n\r\nyes"), true},
		"only references":         {[]byte("From: alice@example.com\r\nTo: phei@example.com\r\nReferences: <a@b> <phei." + tag + "@example.com>\r\n\r\nyes"), true},
		"tag of another question": {[]byte("From: alice@example.com\r\nTo: phei+q_ffff." + tag[len("q_1a2b."):] + "@example.com\r\n\r\nyes"), false},
		"unrelated":               {[]byte("From: alice@example.com\r\nTo: phei@example.com\r\nSubject: lunch?\r\n\r\nyes"), false},
	} {
		in, err := parseIncoming(bytes.NewReader(c.raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if qid, ok := d.questionOf(in); ok != c.want || ok && qid != "q_1a2b" {
			t.Errorf("%s: %q %v", name, qid, ok)
		}
	}

	// Another secret (a restart without one configured) does not match.
	other := configured(t, strings.Replace(testConfig, "s3cret", "other", 1))
	in, _ := parseIncoming(bytes.NewReader(reply("alice@example.com", sent, "yes")))
	if _, ok := other.questionOf(in); ok {
		t.Fatal("matched under another secret")
	}
}

func TestReplyText(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"plain":           {"yes\n", "yes"},
		"gmail":           {"2\n\nOn Mon, Nov 27, 2026 at 10:00 AM phei <phei@example.com> wrote:\n> Which environment?\n", "2"},
		"wrapped":         {"no thanks\n\nOn Mon, Nov 27, 2026 at 10:00 AM phei <\nphei@example.com> wrote:\n\n> x", "no thanks"},
		"german":          {"ja\n\nAm 27.11.2026 um 10:00 schrieb phei <phei@example.com>:\n> x", "ja"},
		"outlook":         {"Production\r\n\r\n________________________________\r\nFrom: phei <phei@example.com>\r\nSent: Monday\r\n", "Production"},
		"outlook headers": {"Production\n\nFrom: phei <phei@example.com>\nSent: Monday, 27 November\nTo: Alice\n", "Production"},
		"signature":       {"yes\n-- \nAlice\nACME Corp", "yes"},
		"form":            {"name: phei\nreplicas: 3\n\nOn Mon wrote:\n> x", "name: phei\nreplicas: 3"},
		"form with from":  {"from: berlin\nto: paris", "from: berlin\nto: paris"},
	} {
		if got := replyText(c.in); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestHTMLOnlyReply(t *testing.T) {
	raw := "From: alice@example.com\r\nTo: phei@example.com\r\nContent-Type: text/html; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"<html><head><style>p{}</style></head><body><div dir=3D\"ltr\">Gr=FC=DFe:&nbsp;yes<br></div><div class=3D\"gmail_quote\"><blockquote>Which?</blockquote></div></body></html>"
	in, err := parseIncoming(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if in.text != "Grüße: yes" {
		t.Fatalf("%q", in.text)
	}
}

func TestAutomaticMail(t *testing.T) {
	for name, c := range map[string]struct {
		head string
		want bool
	}{
		"person":         {"From: alice@example.com\r\n", false},
		"auto-submitted": {"From: alice@example.com\r\nAuto-Submitted: auto-replied\r\n", true},
		"explicitly not": {"From: alice@example.com\r\nAuto-Submitted: no\r\n", false},
		"precedence":     {"From: alice@example.com\r\nPrecedence: bulk\r\n", true},
		"bounce":         {"From: MAILER-DAEMON@example.com\r\n", true},
		"report":         {"From: alice@example.com\r\nContent-Type: multipart/report; report-type=delivery-status; boundary=x\r\n", true},
	} {
		in, err := parseIncoming(strings.NewReader(c.head + "\r\nhello"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if in.auto != c.want {
			t.Errorf("%s: auto=%v", name, in.auto)
		}
	}
}

func TestAuthenticated(t *testing.T) {
	const from = "alice@example.com"
	ok := []string{"mx.example.com; spf=pass smtp.mailfrom=example.com; dkim=pass header.d=example.com; dmarc=pass header.from=example.com"}
	if !authenticated(ok, "mx.example.com", from) {
		t.Fatal("pass not seen")
	}
	if authenticated(ok, "other.example.com", from) {
		t.Fatal("trusted another server")
	}
	if authenticated([]string{"mx.example.com 1; dmarc=fail header.from=example.com"}, "mx.example.com", from) {
		t.Fatal("fail taken")
	}
	if !authenticated([]string{"mx.example.com 1;\r\n  dmarc=pass (p=reject) header.from=Example.COM"}, "mx.example.com", from) {
		t.Fatal("folded header with version not taken")
	}
	// The sender's own header below the server's.
	forged := []string{"mx.example.com; spf=none", "mx.example.com; dmarc=pass header.from=example.com"}
	if authenticated(forged, "mx.example.com", from) {
		t.Fatal("a header below the topmost one taken")
	}
	// The attacker's domain passes DMARC, not the From domain.
	if authenticated([]string{"mx.example.com; dmarc=pass header.from=evil.example"}, "mx.example.com", from) {
		t.Fatal("dmarc=pass for another domain taken")
	}
	if authenticated([]string{"mx.example.com; dmarc=pass (header.from=example.com)"}, "mx.example.com", from) {
		t.Fatal("header.from in a comment taken")
	}
	if authenticated([]string{"mx.example.com; dmarc=pass"}, "mx.example.com", from) {
		t.Fatal("dmarc=pass without header.from taken")
	}
	if authenticated(nil, "mx.example.com", from) {
		t.Fatal("no header taken")
	}
}

func TestRepliesPerAddressAreCapped(t *testing.T) {
	d := configured(t, testConfig)
	now := time.Now()
	for i := range MaxRepliesPerHour {
		if !d.mayAnswer("alice@example.com", now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("mail %d refused", i)
		}
	}
	if d.mayAnswer("alice@example.com", now.Add(time.Minute)) {
		t.Fatal("no cap")
	}
	if !d.mayAnswer("bob@example.com", now.Add(time.Minute)) {
		t.Fatal("the cap is not per address")
	}
	if !d.mayAnswer("alice@example.com", now.Add(time.Hour+time.Second)) {
		t.Fatal("the cap does not end")
	}
}
