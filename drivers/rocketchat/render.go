package rocketchat

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dateo/phei/pkg/driver"
)

// render is a delivery as Rocket.Chat markdown.
func render(d driver.Delivery) string {
	if d.Event == driver.EventAsk {
		return renderQuestion(d)
	}
	return renderRun(d)
}

// safe keeps text from agents from mentioning anyone (@all, @here, @bob)
// or making a link with a text of its choosing ([text](url), <url|text>):
// a zero-width space breaks each.
func safe(s string) string { return unsafeText.Replace(s) }

var unsafeText = strings.NewReplacer("@", "@\u200b", "](", "]\u200b(", "<", "<\u200b")

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return safe(s.Agent)
}

func quote(s string) string {
	lines := strings.Split(strings.TrimRight(safe(s), "\n"), "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

func renderQuestion(d driver.Delivery) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%s asks:*\n%s\n", agent(d.Session), quote(d.Text))
	var how string
	switch d.Kind {
	case driver.KindConfirm:
		how = "Reply *yes* or *no*"
	case driver.KindChoice:
		for i, o := range d.Options {
			fmt.Fprintf(&sb, "%d. %s\n", i+1, safe(o.Label))
		}
		how = "Reply with a number"
	case driver.KindForm:
		fields := driver.SchemaFields(d.Schema)
		for _, f := range fields {
			line := "• `" + f.Name + "`"
			if f.Title != f.Name {
				line += " " + safe(f.Title)
			}
			if len(f.Enum) > 0 {
				line += " (one of " + safe(strings.Join(f.Enum, ", ")) + ")"
			} else if f.Type != "" && f.Type != "string" {
				line += " (" + f.Type + ")"
			}
			if f.Required {
				line += " *required*"
			}
			sb.WriteString(line + "\n")
		}
		how = "Reply with one `field: value` line per field"
		if len(fields) == 0 {
			how = "Reply with a JSON object"
		}
	default:
		how = "Reply with your answer"
	}
	if len(d.Surface) > 0 {
		sb.WriteString("_This question has a richer view in phei._\n")
	}
	if len(d.Default) > 0 {
		fmt.Fprintf(&sb, "_If nobody answers in time: %s_\n", display(&d, d.Default))
	}
	how += " in this thread"
	if d.AnswerURL != "" {
		how += " · [Answer in phei](" + d.AnswerURL + ")"
	}
	fmt.Fprintf(&sb, "%s\n`phei %s`", how, d.QuestionID)
	return sb.String()
}

func renderRun(d driver.Delivery) string {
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
	s := fmt.Sprintf("*%s* · *%s*\n%s", agent(d.Session), safe(d.Title), state)
	if d.Text != "" {
		s += "\n" + safe(d.Text)
	}
	return s
}

func bar(percent float64) string {
	const width = 10
	n := max(0, min(width, int(percent/100*width+0.5)))
	return strings.Repeat("▓", n) + strings.Repeat("░", width-n) + fmt.Sprintf(" %.0f%%", percent)
}

// renderSettled replaces a question once it is settled; d is nil when the
// plugin no longer knows the question.
func renderSettled(d *driver.Delivery, qid string, c driver.Close) string {
	var sb strings.Builder
	if d != nil {
		fmt.Fprintf(&sb, "*%s asked:*\n%s\n", agent(d.Session), quote(d.Text))
	}
	switch c.Outcome {
	case driver.OutcomeAnswered:
		fmt.Fprintf(&sb, "✅ Answered by %s via %s", safe(c.AnsweredBy), c.AnsweredVia)
		if len(c.Value) > 0 {
			sb.WriteString(": *" + display(d, c.Value) + "*")
		}
	case driver.OutcomeExpired:
		sb.WriteString("⌛ Nobody answered in time")
		if len(c.Value) > 0 {
			sb.WriteString("; the default was used: *" + display(d, c.Value) + "*")
		}
	case driver.OutcomeCancelled:
		sb.WriteString("The agent withdrew the question.")
	default:
		sb.WriteString("This question is closed.")
	}
	fmt.Fprintf(&sb, "\n`phei %s`", qid)
	return sb.String()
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
					return safe(o.Label)
				}
			}
		}
		return safe(x)
	}
	s := string(raw)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return safe(s)
}
