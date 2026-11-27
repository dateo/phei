package matrix

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// msg is a message in both of Matrix's forms: body is plain text (what
// notifications and old clients show), formatted is HTML.
type msg struct{ body, formatted string }

func (m *msg) line(plain, formatted string) {
	m.body += plain + "\n"
	m.formatted += formatted + "<br>"
}

func (m msg) trimmed() msg {
	return msg{strings.TrimSuffix(m.body, "\n"), strings.TrimSuffix(m.formatted, "<br>")}
}

// safe keeps text from agents from mentioning a whole room: @room in a
// body is what the legacy room-mention push rule looks for. Every message
// also carries empty m.mentions, so no one is mentioned on purpose either.
func safe(s string) string { return strings.ReplaceAll(s, "@room", "@​room") }

// esc is agent text as HTML: escaped, so it cannot carry links or pills.
func esc(s string) string {
	return strings.ReplaceAll(html.EscapeString(safe(s)), "\n", "<br>")
}

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return s.Agent
}

func (m *msg) quote(s string) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	var plain []string
	for _, l := range lines {
		plain = append(plain, "> "+safe(l))
	}
	m.body += strings.Join(plain, "\n") + "\n"
	m.formatted += "<blockquote>" + esc(strings.TrimRight(s, "\n")) + "</blockquote>"
}

// marker names the question a message is about; the plugin finds it again
// in a thread's root after a restart.
func marker(qid string) (plain, formatted string) {
	return "phei " + qid, "<code>phei " + html.EscapeString(qid) + "</code>"
}

func render(d driver.Delivery) msg {
	if d.Event == driver.EventAsk {
		return renderQuestion(d)
	}
	return renderRun(d)
}

// numberEmoji are the reactions offered for the options of a choice.
var numberEmoji = []string{"1️⃣", "2️⃣", "3️⃣", "4️⃣", "5️⃣", "6️⃣", "7️⃣", "8️⃣", "9️⃣", "🔟"}

// offered are the reactions the bot puts under a question for people to
// click: 👍/👎 for yes/no, a number per option for up to ten options.
func offered(d driver.Delivery) []string {
	switch d.Kind {
	case driver.KindConfirm:
		return []string{"👍", "👎"}
	case driver.KindChoice:
		if len(d.Options) <= len(numberEmoji) {
			return numberEmoji[:len(d.Options)]
		}
	}
	return nil
}

func renderQuestion(d driver.Delivery) msg {
	var m msg
	a := agent(d.Session)
	m.line(safe(a)+" asks:", "<strong>"+esc(a)+" asks:</strong>")
	m.quote(d.Text)
	var how string
	switch d.Kind {
	case driver.KindConfirm:
		how = "React with 👍 or 👎, or reply yes or no"
	case driver.KindChoice:
		var plain []string
		formatted := "<ol>"
		for _, o := range d.Options {
			plain = append(plain, safe(o.Label))
			formatted += "<li>" + esc(o.Label) + "</li>"
		}
		for i, p := range plain {
			m.body += fmt.Sprintf("%d. %s\n", i+1, p)
		}
		m.formatted += formatted + "</ol>"
		how = "Reply with a number"
		if len(offered(d)) > 0 {
			how = "React with its number, or reply with it"
		}
	case driver.KindForm:
		fields := driver.SchemaFields(d.Schema)
		if len(fields) > 0 {
			m.formatted += "<ul>"
			for _, f := range fields {
				plain, formatted := "• "+f.Name, "<li><code>"+esc(f.Name)+"</code>"
				if f.Title != f.Name {
					plain += " " + safe(f.Title)
					formatted += " " + esc(f.Title)
				}
				var note string
				if len(f.Enum) > 0 {
					note = " (one of " + strings.Join(f.Enum, ", ") + ")"
				} else if f.Type != "" && f.Type != "string" {
					note = " (" + f.Type + ")"
				}
				plain += safe(note)
				formatted += esc(note)
				if f.Required {
					plain += " required"
					formatted += " <em>required</em>"
				}
				m.body += plain + "\n"
				m.formatted += formatted + "</li>"
			}
			m.formatted += "</ul>"
			how = "Reply with one field: value line per field"
		} else {
			how = "Reply with a JSON object"
		}
	default:
		how = "Reply with your answer"
	}
	if len(d.Surface) > 0 {
		m.line("(This question has a richer view in phei.)", "<em>This question has a richer view in phei.</em>")
	}
	if len(d.Default) > 0 {
		v := display(&d, d.Default)
		m.line("If nobody answers in time: "+safe(v), "<em>If nobody answers in time: "+esc(v)+"</em>")
	}
	how += " in this question's thread"
	plainHow, formattedHow := how, esc(how)
	if d.AnswerURL != "" {
		plainHow += " · Answer in phei: " + d.AnswerURL
		formattedHow += ` · <a href="` + html.EscapeString(d.AnswerURL) + `">Answer in phei</a>`
	}
	m.line(plainHow, formattedHow)
	p, f := marker(d.QuestionID)
	m.line(p, f)
	return m.trimmed()
}

func renderRun(d driver.Delivery) msg {
	var state string
	switch d.Status {
	case "", "active":
		state = "⏳ Running " + bar(d.Percent)
	case "success":
		state = "✅ Done"
	case "failure":
		state = "❌ Failed"
	case "cancelled":
		state = "⏹ Cancelled"
	default:
		state = "⚠️ " + d.Status
	}
	var m msg
	a := agent(d.Session)
	m.line(safe(a)+" · "+safe(d.Title), "<strong>"+esc(a)+"</strong> · <strong>"+esc(d.Title)+"</strong>")
	m.line(state, esc(state))
	if d.Text != "" {
		m.line(safe(d.Text), esc(d.Text))
	}
	if d.RunID != "" {
		p, f := marker(d.RunID)
		m.line(p, f)
	}
	return m.trimmed()
}

func bar(percent float64) string {
	const width = 10
	n := max(0, min(width, int(percent/100*width+0.5)))
	return strings.Repeat("▓", n) + strings.Repeat("░", width-n) + fmt.Sprintf(" %.0f%%", percent)
}

// renderSettled replaces a question once it is settled; d is nil when the
// plugin no longer knows the question.
func renderSettled(d *driver.Delivery, qid string, c driver.Close) msg {
	var m msg
	if d != nil {
		a := agent(d.Session)
		m.line(safe(a)+" asked:", "<strong>"+esc(a)+" asked:</strong>")
		m.quote(d.Text)
	}
	var plain, formatted string
	switch c.Outcome {
	case driver.OutcomeAnswered:
		plain = fmt.Sprintf("✅ Answered by %s via %s", c.AnsweredBy, c.AnsweredVia)
		formatted = esc(plain)
		if len(c.Value) > 0 {
			v := display(d, c.Value)
			plain += ": " + v
			formatted += ": <strong>" + esc(v) + "</strong>"
		}
		plain = safe(plain)
	case driver.OutcomeExpired:
		plain, formatted = "⌛ Nobody answered in time", "⌛ Nobody answered in time"
		if len(c.Value) > 0 {
			v := display(d, c.Value)
			plain += "; the default was used: " + safe(v)
			formatted += "; the default was used: <strong>" + esc(v) + "</strong>"
		}
	case driver.OutcomeCancelled:
		plain, formatted = "The agent withdrew the question.", "The agent withdrew the question."
	default:
		plain, formatted = "This question is closed.", "This question is closed."
	}
	m.line(plain, formatted)
	p, f := marker(qid)
	m.line(p, f)
	return m.trimmed()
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

// reactionText turns a reaction on a question into the text phei reads:
// 👍/👎 into yes/no, a keycap number into the number.
func reactionText(key string) string {
	k := strings.ReplaceAll(key, "️", "")
	switch k {
	case "👍", "✅", "✔":
		return "yes"
	case "👎", "❌", "✖":
		return "no"
	}
	for i, e := range numberEmoji {
		if k == strings.ReplaceAll(e, "️", "") {
			return fmt.Sprint(i + 1)
		}
	}
	return key
}
