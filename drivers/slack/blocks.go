package slack

import (
	"encoding/json"
	"fmt"
	"strings"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// Action ids and the block id prefix that carries the question id.
const (
	blockPrefix = "phei:"
	actYes      = "phei_yes"
	actNo       = "phei_no"
	actOption   = "phei_opt_"
	actSelect   = "phei_select"
	actOpen     = "phei_open"
	actLink     = "phei_link"
	modalID     = "phei_answer"
	inAnswer    = "answer"
	inField     = "f_"
	inValue     = "v"
)

// maxButtons is the most options shown as buttons; more use a select menu.
const maxButtons = 5

type block = map[string]any

// esc makes text safe for mrkdwn: no <!channel>, <@U…> or links smuggled in.
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return esc(s.Agent)
}

func mrkdwn(s string) block { return block{"type": "mrkdwn", "text": s} }
func plain(s string) block  { return block{"type": "plain_text", "text": s, "emoji": true} }

func section(s string) block { return block{"type": "section", "text": mrkdwn(s)} }

func context_(parts ...string) block {
	var els []any
	for _, p := range parts {
		els = append(els, mrkdwn(p))
	}
	return block{"type": "context", "elements": els}
}

func button(text, actionID, value, style string) block {
	b := block{"type": "button", "text": plain(text), "action_id": actionID}
	if value != "" {
		b["value"] = value
	}
	if style != "" {
		b["style"] = style
	}
	return b
}

func marker(qid string) string { return "`phei " + qid + "`" }

// questionBlocks is an ask delivery as a message.
func questionBlocks(d driver.Delivery) (string, []any) {
	blocks := []any{section(fmt.Sprintf("*%s asks:*\n%s", agent(d.Session), esc(d.Text)))}
	var buttons []any
	switch d.Kind {
	case driver.KindConfirm:
		buttons = append(buttons, button("Yes", actYes, "true", "primary"), button("No", actNo, "false", ""))
	case driver.KindChoice:
		if len(d.Options) <= maxButtons {
			for i, o := range d.Options {
				buttons = append(buttons, button(trim(o.Label, 75), fmt.Sprintf("%s%d", actOption, i), o.ID, ""))
			}
			break
		}
		var opts []any
		for _, o := range d.Options {
			opts = append(opts, block{"text": plain(trim(o.Label, 75)), "value": o.ID})
		}
		buttons = append(buttons, block{"type": "static_select", "action_id": actSelect, "placeholder": plain("Pick one"), "options": opts})
	default:
		buttons = append(buttons, button("Answer…", actOpen, d.QuestionID, "primary"))
	}
	if d.AnswerURL != "" {
		b := button("Open in phei", actLink, "", "")
		b["url"] = d.AnswerURL
		buttons = append(buttons, b)
	}
	blocks = append(blocks, block{"type": "actions", "block_id": blockPrefix + d.QuestionID, "elements": buttons})
	var notes []string
	if len(d.Surface) > 0 {
		notes = append(notes, "This question has a richer view in phei.")
	}
	if len(d.Default) > 0 {
		notes = append(notes, "If nobody answers in time: "+display(&d, d.Default))
	}
	notes = append(notes, "You can also reply in this thread · "+marker(d.QuestionID))
	blocks = append(blocks, context_(strings.Join(notes, " · ")))
	return agentPlain(d.Session) + " asks: " + trim(d.Text, 150), blocks
}

func agentPlain(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return s.Agent
}

func trim(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// runBlocks is a run report.
func runBlocks(d driver.Delivery) (string, []any) {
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
	text := fmt.Sprintf("*%s*\n%s", esc(d.Title), state)
	if d.Text != "" {
		text += "\n" + esc(d.Text)
	}
	return d.Title + ": " + state, []any{context_(agent(d.Session)), section(text)}
}

func bar(percent float64) string {
	const width = 10
	n := max(0, min(width, int(percent/100*width+0.5)))
	return strings.Repeat("▓", n) + strings.Repeat("░", width-n) + fmt.Sprintf(" %.0f%%", percent)
}

// settledBlocks replaces a settled question; d is nil when the plugin no
// longer knows it.
func settledBlocks(d *driver.Delivery, qid string, c driver.Close) (string, []any) {
	var blocks []any
	if d != nil {
		blocks = append(blocks, section(fmt.Sprintf("*%s asked:*\n%s", agent(d.Session), esc(d.Text))))
	}
	var state string
	switch c.Outcome {
	case driver.OutcomeAnswered:
		state = fmt.Sprintf("✅ Answered by %s via %s", esc(c.AnsweredBy), c.AnsweredVia)
		if len(c.Value) > 0 {
			state += ": *" + display(d, c.Value) + "*"
		}
	case driver.OutcomeExpired:
		state = "⌛ Nobody answered in time"
		if len(c.Value) > 0 {
			state += "; the default was used: *" + display(d, c.Value) + "*"
		}
	case driver.OutcomeCancelled:
		state = "The agent withdrew the question."
	default:
		state = "This question is closed."
	}
	blocks = append(blocks, section(state), context_(marker(qid)))
	return strings.NewReplacer("*", "").Replace(state), blocks
}

// meta travels in a modal's private_metadata.
type meta struct {
	Question string            `json:"q"`
	Kind     string            `json:"k"`
	Channel  string            `json:"c"`
	TS       string            `json:"ts"`
	Types    map[string]string `json:"t,omitempty"`
}

// modal is the form a text or form question opens; d is nil when the
// plugin no longer knows the question, then one text field takes the
// answer as typed.
func modal(d *driver.Delivery, m meta) block {
	var blocks []any
	input := func(id, label string, el block, optional bool) block {
		return block{"type": "input", "block_id": id, "label": plain(trim(label, 2000)), "element": el, "optional": optional}
	}
	text := block{"type": "plain_text_input", "action_id": inValue, "multiline": true}
	switch {
	case d == nil:
		blocks = append(blocks, section("phei no longer has this question at hand: answer as you would in the thread (yes/no, an option, text, or `field: value` lines)."),
			input(inAnswer, "Your answer", text, false))
	case d.Kind == driver.KindForm && len(driver.SchemaFields(d.Schema)) > 0:
		blocks = append(blocks, section(esc(d.Text)))
		m.Types = map[string]string{}
		for _, f := range driver.SchemaFields(d.Schema) {
			m.Types[f.Name] = f.Type
			var el block
			switch {
			case len(f.Enum) > 0:
				var opts []any
				for _, e := range f.Enum {
					opts = append(opts, block{"text": plain(trim(e, 75)), "value": e})
				}
				el = block{"type": "static_select", "action_id": inValue, "options": opts}
			case f.Type == "boolean":
				el = block{"type": "checkboxes", "action_id": inValue, "options": []any{block{"text": plain("Yes"), "value": "true"}}}
			case f.Type == "number" || f.Type == "integer":
				el = block{"type": "number_input", "action_id": inValue, "is_decimal_allowed": f.Type == "number"}
			default:
				el = block{"type": "plain_text_input", "action_id": inValue}
			}
			// A boolean is answered by ticking or not, so never required.
			blocks = append(blocks, input(inField+f.Name, f.Title, el, !f.Required || f.Type == "boolean"))
		}
	case d.Kind == driver.KindForm:
		blocks = append(blocks, section(esc(d.Text)), input(inAnswer, "Answer (JSON object)", text, false))
	default:
		blocks = append(blocks, section(esc(d.Text)), input(inAnswer, "Your answer", text, false))
	}
	raw, _ := json.Marshal(m)
	return block{
		"type": "modal", "callback_id": modalID, "private_metadata": string(raw),
		"title": plain("phei"), "submit": plain("Send"), "close": plain("Cancel"), "blocks": blocks,
	}
}

// display renders an answer value for people, in mrkdwn.
func display(d *driver.Delivery, raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return esc(string(raw))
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
					return esc(o.Label)
				}
			}
		}
		return esc(x)
	}
	return esc(trim(string(raw), 300))
}
