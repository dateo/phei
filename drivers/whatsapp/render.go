package whatsapp

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// WhatsApp's limits on interactive messages, in characters.
const (
	bodyMax        = 1024
	footerMax      = 60
	buttonTitleMax = 20
	rowTitleMax    = 24
	rowDescMax     = 72
	maxButtons     = 3
	maxRows        = 10
)

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return s.Agent
}

// marker names a question in its message, so a reply can be matched even
// when nothing else is known about it.
func marker(qid string) string { return "phei " + qid }

// Button and list row ids carry the question and the answer, so a tap
// answers even after the plugin restarted: "phei|<qid>|y", "phei|<qid>|n"
// or "phei|<qid>|c|<option id>".
func buttonID(qid, kind, option string) string {
	id := "phei|" + qid + "|" + kind
	if kind == "c" {
		id += "|" + option
	}
	return id
}

// parseButtonID returns the question and the answer value of a tap.
func parseButtonID(id string) (qid string, value json.RawMessage, ok bool) {
	p := strings.SplitN(id, "|", 4)
	if len(p) < 3 || p[0] != "phei" {
		return "", nil, false
	}
	switch {
	case p[2] == "y" && len(p) == 3:
		return p[1], json.RawMessage("true"), true
	case p[2] == "n" && len(p) == 3:
		return p[1], json.RawMessage("false"), true
	case p[2] == "c" && len(p) == 4:
		v, _ := json.Marshal(p[3])
		return p[1], v, true
	}
	return "", nil, false
}

// questionMessage is the message asking del of to.
func questionMessage(to string, del driver.Delivery) map[string]any {
	head := fmt.Sprintf("❓ %s asks:\n", agent(del.Session))
	var tail []string
	if len(del.Surface) > 0 {
		tail = append(tail, "This question has a richer view in phei.")
	}
	if len(del.Default) > 0 {
		tail = append(tail, "If nobody answers in time: "+display(&del, del.Default))
	}
	if del.AnswerURL != "" {
		tail = append(tail, "Answer in phei: "+del.AnswerURL)
	}
	prompt := strings.TrimSpace(del.Text)

	var action map[string]any
	kind := "button"
	switch {
	case del.Kind == driver.KindConfirm:
		action = buttons([2]string{buttonID(del.QuestionID, "y", ""), "Yes"}, [2]string{buttonID(del.QuestionID, "n", ""), "No"})
	case del.Kind == driver.KindChoice && fitButtons(del.Options):
		var bs [][2]string
		for _, o := range del.Options {
			bs = append(bs, [2]string{buttonID(del.QuestionID, "c", o.ID), o.Label})
		}
		action = buttons(bs...)
	case del.Kind == driver.KindChoice && fitRows(del.QuestionID, del.Options):
		kind = "list"
		var rows []any
		for _, o := range del.Options {
			row := map[string]any{"id": buttonID(del.QuestionID, "c", o.ID), "title": clip(o.Label, rowTitleMax)}
			if utf8.RuneCountInString(o.Label) > rowTitleMax {
				row["description"] = clip(o.Label, rowDescMax)
			}
			rows = append(rows, row)
		}
		action = map[string]any{"button": "Choose", "sections": []any{map[string]any{"rows": rows}}}
	default:
		// Typed answers: a plain text message, which may be longer.
		body := head + prompt + "\n\n" + howToReply(del)
		if len(tail) > 0 {
			body += "\n" + strings.Join(tail, "\n")
		}
		return text(to, clip(body, 4096-len(marker(del.QuestionID))-1)+"\n"+marker(del.QuestionID), "")
	}
	rest := ""
	if len(tail) > 0 {
		rest = "\n\n" + strings.Join(tail, "\n")
	}
	body := head + clip(prompt, bodyMax-utf8.RuneCountInString(head+rest)) + rest
	return map[string]any{"recipient_type": "individual", "to": to, "type": "interactive",
		"interactive": map[string]any{
			"type":   kind,
			"body":   map[string]any{"text": clip(body, bodyMax)},
			"footer": map[string]any{"text": clip(marker(del.QuestionID), footerMax)},
			"action": action,
		}}
}

func buttons(bs ...[2]string) map[string]any {
	var out []any
	for _, b := range bs {
		out = append(out, map[string]any{"type": "reply", "reply": map[string]any{"id": b[0], "title": b[1]}})
	}
	return map[string]any{"buttons": out}
}

func fitButtons(opts []driver.Option) bool {
	if len(opts) == 0 || len(opts) > maxButtons {
		return false
	}
	for _, o := range opts {
		if utf8.RuneCountInString(o.Label) > buttonTitleMax || len(o.ID) > 200 {
			return false
		}
	}
	return true
}

func fitRows(qid string, opts []driver.Option) bool {
	if len(opts) == 0 || len(opts) > maxRows {
		return false
	}
	for _, o := range opts {
		if len(buttonID(qid, "c", o.ID)) > 200 {
			return false
		}
	}
	return true
}

func howToReply(d driver.Delivery) string {
	switch d.Kind {
	case driver.KindConfirm:
		return "Reply yes or no."
	case driver.KindChoice:
		var sb strings.Builder
		for i, o := range d.Options {
			fmt.Fprintf(&sb, "%d. %s\n", i+1, o.Label)
		}
		return sb.String() + "Reply with a number."
	case driver.KindForm:
		fields := driver.SchemaFields(d.Schema)
		if len(fields) == 0 {
			return "Reply with a JSON object."
		}
		var sb strings.Builder
		for _, f := range fields {
			line := "• " + f.Name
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
			sb.WriteString(line + "\n")
		}
		return sb.String() + "Reply with one \"field: value\" line per field."
	}
	return "Reply with your answer."
}

func runState(d driver.Delivery) string {
	switch d.Status {
	case "", "active":
		if d.Event == driver.EventStart {
			return "⏳ Started"
		}
		return fmt.Sprintf("⏳ Running, %.0f%%", d.Percent)
	case "success":
		return "✅ Done"
	case "failure":
		return "❌ Failed"
	case "cancelled":
		return "⏹ Cancelled"
	}
	return "⚠️ " + d.Status
}

func runText(d driver.Delivery) string {
	s := fmt.Sprintf("%s · %s\n%s", agent(d.Session), d.Title, runState(d))
	if d.Text != "" {
		s += "\n" + d.Text
	}
	return s
}

// summary is a delivery in one line, for a template outside the 24-hour
// window. Template parameters may not hold line breaks or runs of spaces.
func summary(d driver.Delivery) string {
	var s string
	if d.Event == driver.EventAsk {
		s = agent(d.Session) + " asks: " + d.Text
		if d.Sensitive {
			s = agent(d.Session) + " needs your answer to a sensitive question"
		}
	} else {
		s = agent(d.Session) + " · " + d.Title + ": " + strings.TrimLeft(runState(d), "⏳✅❌⏹⚠️ ")
		if d.Text != "" {
			s += " · " + d.Text
		}
	}
	s = clip(strings.Join(strings.Fields(s), " "), 900)
	if d.Event == driver.EventAsk && d.AnswerURL != "" && !strings.ContainsAny(d.AnswerURL, " \t\n") {
		// The question follows when the person writes back; the link
		// works even if it cannot (the plugin restarted meanwhile).
		s = clip(s, 1000-len(d.AnswerURL)) + " · answer in phei: " + d.AnswerURL
	}
	return s
}

// settledText says how a question ended; d is nil when the plugin no
// longer knows the question.
func settledText(d *driver.Delivery, c driver.Close) string {
	switch c.Outcome {
	case driver.OutcomeAnswered:
		s := fmt.Sprintf("✅ Answered by %s via %s", c.AnsweredBy, c.AnsweredVia)
		if len(c.Value) > 0 {
			s += ": " + display(d, c.Value)
		}
		return s
	case driver.OutcomeExpired:
		s := "⌛ Nobody answered in time"
		if len(c.Value) > 0 {
			s += "; the default was used: " + display(d, c.Value)
		}
		return s
	case driver.OutcomeCancelled:
		return "The agent withdrew the question."
	}
	return "This question is closed."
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
