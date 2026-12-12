package mail

import (
	"crypto/hmac"
	"errors"
	"html"
	"io"
	"mime"
	"regexp"
	"strings"

	_ "github.com/emersion/go-message/charset" // mail in other charsets than UTF-8
	gomail "github.com/emersion/go-message/mail"
)

// incoming is what phei needs of a mail it received.
type incoming struct {
	from      string // the sender's address, lower case
	subject   string
	messageID string
	refs      []string // In-Reply-To and References
	// recipients are the addresses it was sent to, where a tag may be.
	recipients  []string
	text        string // the reply, without the quoted mail
	auto        bool   // an auto-reply or a bounce
	authResults []string
}

// parseIncoming reads a mail.
func parseIncoming(r io.Reader) (incoming, error) {
	mr, err := gomail.CreateReader(r)
	if mr == nil {
		return incoming{}, err
	}
	// An unknown charset is an error with a usable reader; read on.
	defer mr.Close()
	h := mr.Header
	var in incoming
	from, _ := h.AddressList("From")
	if len(from) == 0 {
		return incoming{}, errors.New("no From")
	}
	in.from = strings.ToLower(from[0].Address)
	in.subject, _ = h.Subject()
	in.messageID, _ = h.MessageID()
	irt, _ := h.MsgIDList("In-Reply-To")
	refs, _ := h.MsgIDList("References")
	in.refs = append(refs, irt...)
	for _, k := range []string{"To", "Cc"} {
		list, _ := h.AddressList(k)
		for _, a := range list {
			in.recipients = append(in.recipients, a.Address)
		}
	}
	for _, k := range []string{"Delivered-To", "X-Original-To", "Envelope-To"} {
		for _, v := range h.Values(k) {
			in.recipients = append(in.recipients, strings.Trim(strings.TrimSpace(v), "<>"))
		}
	}
	in.authResults = h.Values("Authentication-Results")
	in.auto = isAuto(h, in.from)

	var plain, htm string
	for plain == "" {
		p, err := mr.NextPart()
		if err != nil {
			break // io.EOF, or a part phei cannot read
		}
		ih, ok := p.Header.(*gomail.InlineHeader)
		if !ok {
			continue
		}
		t, _, _ := ih.ContentType()
		b, _ := io.ReadAll(io.LimitReader(p.Body, 1<<20))
		switch t {
		case "text/plain", "":
			plain = string(b)
		case "text/html":
			if htm == "" {
				htm = string(b)
			}
		}
	}
	if plain == "" && htm != "" {
		plain = htmlToText(htm)
	}
	in.text = replyText(plain)
	return in, nil
}

func isAuto(h gomail.Header, from string) bool {
	if v := strings.ToLower(strings.TrimSpace(h.Get("Auto-Submitted"))); v != "" && v != "no" {
		return true
	}
	if h.Get("X-Autoreply") != "" || h.Get("X-Autorespond") != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("Precedence"))) {
	case "bulk", "junk", "list", "auto_reply":
		return true
	}
	if t, _, _ := mime.ParseMediaType(h.Get("Content-Type")); t == "multipart/report" {
		return true
	}
	local, _ := splitAddr(from)
	return local == "mailer-daemon" || local == "postmaster"
}

var tagPattern = regexp.MustCompile(`(q_[0-9A-Za-z]+)\.([0-9a-f]{20})`)

// questionOf finds the question a mail answers from the tag in an address
// it went to or a mail it replies to. The tag must be signed for the
// sender.
func (d *Driver) questionOf(in incoming) (string, bool) {
	var candidates []string
	for _, a := range in.recipients {
		local, _ := splitAddr(a)
		if _, t, ok := strings.Cut(local, "+"); ok {
			candidates = append(candidates, t)
		}
	}
	for _, id := range in.refs {
		if t, ok := strings.CutPrefix(id, "phei."); ok {
			t, _, _ = strings.Cut(t, "@")
			candidates = append(candidates, t)
		}
	}
	var stranger string
	for _, c := range candidates {
		m := tagPattern.FindStringSubmatch(c)
		if m == nil || m[0] != c {
			continue
		}
		if hmac.Equal([]byte(d.tag(m[1], in.from)), []byte(c)) {
			return m[1], true
		}
		stranger = m[1]
	}
	if stranger != "" {
		// Forwarded, or forged: either way not from whom it was asked.
		logf("ignoring a reply about %s from %s, who was not asked", stranger, in.from)
	}
	return "", false
}

var (
	dmarcPass  = regexp.MustCompile(`(?i)^dmarc\s*=\s*pass\b`)
	headerFrom = regexp.MustCompile(`(?i)(^|\s)header\.from\s*=\s*"?([^\s";]+)`)
	comment    = regexp.MustCompile(`\([^()]*\)`)
)

// authenticated says whether the topmost Authentication-Results header,
// the one the receiving server prepended, is of the server servID and
// found the domain of from to pass DMARC. Headers further down may come
// from the sender, who can write anything there.
func authenticated(results []string, servID, from string) bool {
	if len(results) == 0 {
		return false
	}
	id, rest, _ := strings.Cut(results[0], ";")
	if f := strings.Fields(id); len(f) == 0 || !strings.EqualFold(f[0], servID) {
		return false
	}
	_, domain := splitAddr(from)
	for _, r := range strings.Split(comment.ReplaceAllString(rest, " "), ";") {
		r = strings.TrimSpace(r)
		if !dmarcPass.MatchString(r) {
			continue
		}
		if m := headerFrom.FindStringSubmatch(r); m != nil && strings.EqualFold(m[2], domain) {
			return true
		}
	}
	return false
}

var (
	// Lines that start the quoted mail in a reply.
	quoteStart = []*regexp.Regexp{
		regexp.MustCompile(`^On .*wrote:$`),
		regexp.MustCompile(`^Am .*schrieb .*:$`),
		regexp.MustCompile(`^Le .*a écrit ?:$`),
		regexp.MustCompile(`(?i)^-{2,}\s*(original message|ursprüngliche nachricht|original-nachricht|forwarded message)\s*-{2,}$`),
		regexp.MustCompile(`^_{10,}$`),
	}
	// Two-line starts, the first line and the second.
	quoteStart2 = [][2]*regexp.Regexp{
		{regexp.MustCompile(`^(On|Am|Le) `), regexp.MustCompile(`(wrote|schrieb|écrit) ?:$`)},
		{regexp.MustCompile(`(?i)^(from|von|de):\s`), regexp.MustCompile(`(?i)^(sent|gesendet|date|datum|envoyé):\s`)},
	}
)

// replyText is the new text of a reply: what comes before the quoted mail
// or the signature.
func replyText(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	end := len(lines)
scan:
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, ">") || line == "-- " || line == "--" {
			end = i
			break
		}
		for _, re := range quoteStart {
			if re.MatchString(t) {
				end = i
				break scan
			}
		}
		if i+1 < len(lines) {
			next := strings.TrimSpace(lines[i+1])
			for _, re := range quoteStart2 {
				if re[0].MatchString(t) && re[1].MatchString(next) {
					end = i
					break scan
				}
			}
		}
	}
	return strings.TrimSpace(strings.Join(lines[:end], "\n"))
}

var (
	htmlQuote = regexp.MustCompile(`(?is)<blockquote|<div[^>]+(id="divRplyFwdMsg"|id="appendonsend"|class="gmail_quote)`)
	htmlBreak = regexp.MustCompile(`(?i)<br\s*/?>|</p>|</div>|</li>|</tr>`)
	htmlDrop  = regexp.MustCompile(`(?is)<(style|script|head)\b.*?</(style|script|head)>`)
	htmlTag   = regexp.MustCompile(`(?s)<[^>]*>`)
)

// htmlToText is the reply in an HTML-only mail, roughly.
func htmlToText(s string) string {
	if loc := htmlQuote.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	s = htmlDrop.ReplaceAllString(s, "")
	s = htmlBreak.ReplaceAllString(s, "\n")
	s = htmlTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(strings.ReplaceAll(lines[i], " ", " "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
