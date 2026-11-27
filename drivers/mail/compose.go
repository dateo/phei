package mail

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	netmail "net/mail"
	"net/url"
	"strings"
	"time"

	gomail "github.com/emersion/go-message/mail"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// outgoing is a composed mail.
type outgoing struct {
	id  string // Message-ID, without brackets
	raw []byte
}

// tag names question qid for recipient addr: "<qid>.<signature>".
func (d *Driver) tag(qid, addr string) string {
	m := hmac.New(sha256.New, d.secret)
	m.Write([]byte("q\x00" + qid + "\x00" + strings.ToLower(addr)))
	return qid + "." + hex.EncodeToString(m.Sum(nil)[:10])
}

func splitAddr(a string) (local, domain string) {
	i := strings.LastIndexByte(a, '@')
	if i < 0 {
		return a, "localhost"
	}
	return a[:i], a[i+1:]
}

// tagged is the reply address carrying tag.
func (d *Driver) tagged(tag string) *netmail.Address {
	if !d.plus() {
		return d.replyTo
	}
	local, domain := splitAddr(d.replyTo.Address)
	if i := strings.IndexByte(local, '+'); i >= 0 {
		local = local[:i]
	}
	return &netmail.Address{Name: d.replyTo.Name, Address: local + "+" + tag + "@" + domain}
}

func (d *Driver) msgID(local string) string {
	_, domain := splitAddr(d.from.Address)
	return "phei." + local + "@" + domain
}

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return s.Agent
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > n {
		s = string(r[:n-1]) + "…"
	}
	return s
}

func runSubject(del driver.Delivery) string {
	return fmt.Sprintf("[phei] %s: %s", agent(del.Session), firstLine(del.Title, 100))
}

// compose writes the mail for del to to.
func (d *Driver) compose(del driver.Delivery, to *netmail.Address, now time.Time) (outgoing, error) {
	var h gomail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*gomail.Address{d.from})
	h.SetAddressList("To", []*gomail.Address{to})
	// Keeps out-of-office replies away (RFC 3834).
	h.Set("Auto-Submitted", "auto-generated")
	var id, text, htm string
	if del.Event == driver.EventAsk {
		h.Set("X-Phei-Question", del.QuestionID)
		var reply *netmail.Address
		if d.replyable(del) {
			tag := d.tag(del.QuestionID, to.Address)
			id, reply = d.msgID(tag), d.tagged(tag)
			h.SetAddressList("Reply-To", []*gomail.Address{reply})
		} else {
			id = d.msgID(del.QuestionID + "." + newToken())
		}
		subject := fmt.Sprintf("[phei] %s asks: %s", agent(del.Session), firstLine(del.Text, 80))
		if del.Sensitive {
			subject = fmt.Sprintf("[phei] %s needs your answer", agent(del.Session))
		}
		h.SetSubject(subject)
		text, htm = d.questionBody(del, reply, subject)
	} else {
		h.Set("X-Phei-Run", del.RunID)
		start := d.msgID("run." + del.RunID)
		subject := runSubject(del)
		if del.Event == driver.EventStart {
			id = start
		} else {
			id = d.msgID("run." + del.RunID + "." + newToken())
			subject = "Re: " + subject
			h.SetMsgIDList("In-Reply-To", []string{start})
			h.SetMsgIDList("References", []string{start})
		}
		h.SetSubject(subject)
		text, htm = runBody(del)
	}
	h.SetMessageID(id)
	raw, err := write(h, text, htm)
	return outgoing{id: id, raw: raw}, err
}

// composeReply answers a mail someone sent phei.
func (d *Driver) composeReply(in incoming, text string, now time.Time) (outgoing, error) {
	var h gomail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*gomail.Address{d.from})
	h.SetAddressList("To", []*gomail.Address{{Address: in.from}})
	h.Set("Auto-Submitted", "auto-replied")
	subject := in.subject
	if !strings.HasPrefix(strings.ToLower(subject), "re:") {
		subject = "Re: " + subject
	}
	h.SetSubject(subject)
	id := d.msgID("re." + newToken())
	h.SetMessageID(id)
	if in.messageID != "" {
		h.SetMsgIDList("In-Reply-To", []string{in.messageID})
		h.SetMsgIDList("References", append(append([]string(nil), in.refs...), in.messageID))
	}
	raw, err := write(h, text+"\n", "<p>"+htmlText(text)+"</p>")
	return outgoing{id: id, raw: raw}, err
}

func write(h gomail.Header, text, htm string) ([]byte, error) {
	var buf bytes.Buffer
	mw, err := gomail.CreateWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	iw, err := mw.CreateInline()
	if err != nil {
		return nil, err
	}
	for _, part := range []struct{ typ, body string }{{"text/plain", text}, {"text/html", htm}} {
		var ph gomail.InlineHeader
		ph.SetContentType(part.typ, map[string]string{"charset": "utf-8"})
		ph.Set("Content-Transfer-Encoding", "quoted-printable")
		w, err := iw.CreatePart(ph)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(w, part.body); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
	}
	if err := iw.Close(); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// howToReply says how to answer del by mail.
func howToReply(del driver.Delivery) string {
	switch del.Kind {
	case driver.KindConfirm:
		return "Reply with yes or no."
	case driver.KindChoice:
		var sb strings.Builder
		sb.WriteString("Reply with the number of your choice:")
		for i, o := range del.Options {
			fmt.Fprintf(&sb, "\n  %d. %s", i+1, o.Label)
		}
		return sb.String()
	case driver.KindForm:
		fields := driver.SchemaFields(del.Schema)
		if len(fields) == 0 {
			return "Reply with a JSON object."
		}
		var sb strings.Builder
		sb.WriteString("Reply with one \"field: value\" line per field:")
		for _, f := range fields {
			line := "\n  " + f.Name + ":"
			var notes []string
			if f.Title != f.Name {
				notes = append(notes, f.Title)
			}
			if len(f.Enum) > 0 {
				notes = append(notes, "one of "+strings.Join(f.Enum, ", "))
			} else if f.Type != "" && f.Type != "string" {
				notes = append(notes, f.Type)
			}
			if f.Required {
				notes = append(notes, "required")
			}
			if len(notes) > 0 {
				line += " (" + strings.Join(notes, "; ") + ")"
			}
			sb.WriteString(line)
		}
		return sb.String()
	}
	return "Reply with your answer."
}

// quickAnswers are one-click answers as mailto links: label → body.
func quickAnswers(del driver.Delivery) [][2]string {
	switch del.Kind {
	case driver.KindConfirm:
		return [][2]string{{"Yes", "yes"}, {"No", "no"}}
	case driver.KindChoice:
		var out [][2]string
		for i, o := range del.Options {
			out = append(out, [2]string{o.Label, fmt.Sprint(i + 1)})
		}
		return out
	}
	return nil
}

func mailto(to *netmail.Address, subject, body string) string {
	q := url.Values{"subject": {"Re: " + subject}, "body": {body}}
	return "mailto:" + to.Address + "?" + strings.ReplaceAll(q.Encode(), "+", "%20")
}

// questionBody is the text and HTML of a question; reply is where replies
// go, nil when they are not read.
func (d *Driver) questionBody(del driver.Delivery, reply *netmail.Address, subject string) (text, htm string) {
	var t, h strings.Builder
	fmt.Fprintf(&t, "%s asks:\n\n%s\n\n", agent(del.Session), strings.TrimSpace(del.Text))
	fmt.Fprintf(&h, "<p><b>%s asks:</b></p>\n<blockquote style=\"margin:0 0 1em;padding-left:1em;border-left:3px solid #ccc\">%s</blockquote>\n",
		html.EscapeString(agent(del.Session)), htmlText(strings.TrimSpace(del.Text)))
	if reply != nil {
		how := howToReply(del)
		t.WriteString(how + "\n")
		h.WriteString("<p>" + htmlText(how) + "</p>\n")
		if quick := quickAnswers(del); len(quick) > 0 && d.plus() {
			h.WriteString("<p>")
			for _, q := range quick {
				fmt.Fprintf(&h, "<a href=\"%s\" style=\"display:inline-block;margin:0 .5em .5em 0;padding:.4em 1em;border:1px solid #888;border-radius:4px;text-decoration:none\">%s</a>",
					html.EscapeString(mailto(reply, subject, q[1])), html.EscapeString(q[0]))
			}
			h.WriteString("</p>\n")
		}
	}
	if len(del.Surface) > 0 {
		t.WriteString("This question has a richer view in phei.\n")
		h.WriteString("<p><i>This question has a richer view in phei.</i></p>\n")
	}
	if len(del.Default) > 0 {
		s := "If nobody answers in time: " + display(&del, del.Default)
		t.WriteString(s + "\n")
		h.WriteString("<p><i>" + htmlText(s) + "</i></p>\n")
	}
	if del.AnswerURL != "" {
		fmt.Fprintf(&t, "\nAnswer in phei: %s\n", del.AnswerURL)
		fmt.Fprintf(&h, "<p><a href=\"%s\">Answer in phei</a></p>\n", html.EscapeString(del.AnswerURL))
	}
	if reply == nil && d.cfg.IMAP != nil {
		t.WriteString("Replies to this mail are not read.\n")
	}
	fmt.Fprintf(&t, "\n-- \nphei · %s\n", del.QuestionID)
	fmt.Fprintf(&h, "<p style=\"color:#888;font-size:smaller\">phei · %s</p>\n", del.QuestionID)
	return t.String(), h.String()
}

func runState(del driver.Delivery) string {
	switch del.Status {
	case "", "active":
		return fmt.Sprintf("Running, %.0f%%", del.Percent)
	case "success":
		return "Done"
	case "failure":
		return "Failed"
	case "cancelled":
		return "Cancelled"
	}
	return del.Status
}

func runBody(del driver.Delivery) (text, htm string) {
	state := runState(del)
	text = fmt.Sprintf("%s · %s\n%s\n", agent(del.Session), del.Title, state)
	htm = fmt.Sprintf("<p><b>%s</b> · <b>%s</b><br>%s</p>\n", html.EscapeString(agent(del.Session)), html.EscapeString(del.Title), html.EscapeString(state))
	if del.Text != "" {
		text += "\n" + del.Text + "\n"
		htm += "<p>" + htmlText(del.Text) + "</p>\n"
	}
	return text, htm
}

func htmlText(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>\n")
}

// display renders an answer value for people.
func display(d *driver.Delivery, raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	switch x := v.(type) {
	case bool:
		if x {
			return "Yes"
		}
		return "No"
	case string:
		if d != nil {
			for _, o := range d.Options {
				if o.ID == x {
					return o.Label
				}
			}
		}
		return x
	}
	s := string(raw)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
