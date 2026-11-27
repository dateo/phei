package signal

import (
	"encoding/json"
	"fmt"
	"strings"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// Signal shows plain text, so messages are plain text with a few emoji.

func render(d driver.Delivery) string {
	if d.Event == driver.EventAsk {
		return renderQuestion(d)
	}
	return renderRun(d)
}

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return s.Agent
}

// marker ends every question, so a quote of it names the question even
// after the plugin restarted.
func marker(qid string) string { return "phei " + qid }

func howToReply(d driver.Delivery) string {
	switch d.Kind {
	case driver.KindConfirm:
		return "Reply yes or no, or react 👍 or 👎."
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

func renderQuestion(d driver.Delivery) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "❓ %s asks:\n%s\n\n%s\n", agent(d.Session), strings.TrimSpace(d.Text), howToReply(d))
	if len(d.Surface) > 0 {
		sb.WriteString("This question has a richer view in phei.\n")
	}
	if len(d.Default) > 0 {
		fmt.Fprintf(&sb, "If nobody answers in time: %s\n", display(&d, d.Default))
	}
	if d.AnswerURL != "" {
		fmt.Fprintf(&sb, "Answer in phei: %s\n", d.AnswerURL)
	}
	sb.WriteString(marker(d.QuestionID))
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
	s := fmt.Sprintf("%s · %s\n%s", agent(d.Session), d.Title, state)
	if d.Text != "" {
		s += "\n" + d.Text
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
		fmt.Fprintf(&sb, "%s asked:\n%s\n\n", agent(d.Session), strings.TrimSpace(d.Text))
	}
	switch c.Outcome {
	case driver.OutcomeAnswered:
		fmt.Fprintf(&sb, "✅ Answered by %s via %s", c.AnsweredBy, c.AnsweredVia)
		if len(c.Value) > 0 {
			sb.WriteString(": " + display(d, c.Value))
		}
	case driver.OutcomeExpired:
		sb.WriteString("⌛ Nobody answered in time")
		if len(c.Value) > 0 {
			sb.WriteString("; the default was used: " + display(d, c.Value))
		}
	case driver.OutcomeCancelled:
		sb.WriteString("The agent withdrew the question.")
	default:
		sb.WriteString("This question is closed.")
	}
	sb.WriteString("\n" + marker(qid))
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
