package microsoft

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dateo/phei/pkg/driver"
)

// Adaptive Cards 1.4 is what Universal Actions need and what both Teams and
// Outlook render.
const cardVersion = "1.4"

// Input ids and verbs the cards use.
const (
	verbAnswer  = "answer"
	verbRefresh = "refresh"
	inChoice    = "phei_choice"
	inText      = "phei_text"
	inJSON      = "phei_json"
	inField     = "f_"
)

// maxButtons is the most options shown as buttons; more use a choice set.
const maxButtons = 4

type card = map[string]any

// ref is what a card's actions carry back: which question, and enough to
// answer a refresh when the plugin has forgotten the question.
type ref struct {
	Question string `json:"q"`
	Kind     string `json:"k"`
	URL      string `json:"u,omitempty"`
	// Types are a form's field types, so inputs (which come back as text)
	// can be converted even when the plugin has restarted since.
	Types map[string]string `json:"t,omitempty"`
}

// refFor is the ref the cards of d carry.
func refFor(d driver.Delivery) ref {
	r := ref{Question: d.QuestionID, Kind: d.Kind}
	if d.Kind == driver.KindForm {
		for _, f := range driver.SchemaFields(d.Schema) {
			if r.Types == nil {
				r.Types = map[string]string{}
			}
			r.Types[f.Name] = f.Type
		}
	}
	return r
}

func newCard(body []any, actions []any) card {
	c := card{
		"type":    "AdaptiveCard",
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"version": cardVersion,
		"body":    body,
	}
	if len(actions) > 0 {
		c["actions"] = actions
	}
	return c
}

func text(s string, opts ...string) card {
	t := card{"type": "TextBlock", "text": noLinks(s), "wrap": true}
	for i := 0; i+1 < len(opts); i += 2 {
		t[opts[i]] = opts[i+1]
	}
	return t
}

// noLinks keeps text from agents from making a link with a text of its
// choosing: a TextBlock renders [text](url), and a zero-width space
// between ] and ( breaks it.
func noLinks(s string) string { return strings.ReplaceAll(s, "](", "]\u200b(") }

func subtle(s string) card {
	t := text(s, "size", "Small")
	t["isSubtle"] = true
	return t
}

func execute(title string, r ref, value any) card {
	data := card{"phei": r}
	if value != nil {
		data["v"] = value
	}
	return card{"type": "Action.Execute", "title": title, "verb": verbAnswer, "data": data}
}

func agent(s driver.Session) string {
	if s.Agent == "" {
		return "An agent"
	}
	return s.Agent
}

// questionCard is the card an ask delivery shows.
func questionCard(d driver.Delivery) card {
	r := refFor(d)
	body := []any{subtle(agent(d.Session) + " asks"), text(d.Text, "size", "Medium")}
	var actions []any
	switch d.Kind {
	case driver.KindConfirm:
		actions = append(actions, execute("Yes", r, true), execute("No", r, false))
	case driver.KindChoice:
		if len(d.Options) <= maxButtons {
			for _, o := range d.Options {
				actions = append(actions, execute(o.Label, r, o.ID))
			}
			break
		}
		var choices []any
		for _, o := range d.Options {
			choices = append(choices, card{"title": o.Label, "value": o.ID})
		}
		body = append(body, card{"type": "Input.ChoiceSet", "id": inChoice, "choices": choices, "style": "compact",
			"isRequired": true, "errorMessage": "Pick one", "label": "Your answer"})
		actions = append(actions, execute("Send", r, nil))
	case driver.KindForm:
		body = append(body, formInputs(d.Schema)...)
		actions = append(actions, execute("Send", r, nil))
	default:
		body = append(body, card{"type": "Input.Text", "id": inText, "isMultiline": true,
			"isRequired": true, "errorMessage": "Type an answer", "label": "Your answer"})
		actions = append(actions, execute("Send", r, nil))
	}
	if len(d.Surface) > 0 {
		body = append(body, subtle("This question has a richer view in phei."))
	}
	if len(d.Default) > 0 {
		body = append(body, subtle("If nobody answers in time: "+display(&d, d.Default)))
	}
	if d.AnswerURL != "" {
		actions = append(actions, card{"type": "Action.OpenUrl", "title": "Open in phei", "url": d.AnswerURL})
	}
	return newCard(body, actions)
}

func formInputs(schema json.RawMessage) []any {
	fields := driver.SchemaFields(schema)
	if len(fields) == 0 {
		return []any{card{"type": "Input.Text", "id": inJSON, "isMultiline": true, "value": "{}",
			"isRequired": true, "label": "Answer (JSON object)"}}
	}
	var out []any
	for _, f := range fields {
		in := card{"id": inField + f.Name, "label": f.Title}
		if f.Required {
			in["isRequired"] = true
			in["errorMessage"] = f.Title + " is required"
		}
		switch {
		case len(f.Enum) > 0:
			var choices []any
			for _, e := range f.Enum {
				choices = append(choices, card{"title": e, "value": e})
			}
			in["type"], in["choices"], in["style"] = "Input.ChoiceSet", choices, "compact"
		case f.Type == "boolean":
			in["type"], in["title"], in["value"], in["valueOn"], in["valueOff"] = "Input.Toggle", f.Title, "false", "true", "false"
		case f.Type == "number" || f.Type == "integer":
			in["type"] = "Input.Number"
		default:
			in["type"] = "Input.Text"
		}
		out = append(out, in)
	}
	return out
}

// runCard shows a run: what, by whom, how far.
func runCard(d driver.Delivery) card {
	body := []any{subtle(agent(d.Session)), text(d.Title, "size", "Medium", "weight", "Bolder")}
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
		state = "⚠️ " + strings.ToUpper(d.Status[:1]) + d.Status[1:]
	}
	body = append(body, text(state))
	if d.Text != "" {
		body = append(body, text(d.Text))
	}
	return newCard(body, nil)
}

func bar(percent float64) string {
	const width = 10
	n := max(0, min(width, int(percent/100*width+0.5)))
	return strings.Repeat("▓", n) + strings.Repeat("░", width-n) + fmt.Sprintf(" %.0f%%", percent)
}

// settledCard replaces a question card once it is settled. d may be nil
// when the plugin no longer knows the question (it restarted).
func settledCard(d *driver.Delivery, c driver.Close, value json.RawMessage) card {
	var body []any
	if d != nil {
		body = append(body, subtle(agent(d.Session)+" asked"), text(d.Text))
	}
	var state string
	switch c.Outcome {
	case driver.OutcomeAnswered:
		state = "✅ Answered by " + c.AnsweredBy + " via " + c.AnsweredVia
		if len(value) > 0 {
			state += ": " + display(d, value)
		}
	case driver.OutcomeExpired:
		state = "⌛ Nobody answered in time"
		if len(value) > 0 {
			state += "; the default was used: " + display(d, value)
		}
	case driver.OutcomeCancelled:
		state = "The agent withdrew the question."
	default:
		state = "This question is closed."
	}
	return newCard(append(body, text(state, "weight", "Bolder")), nil)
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

// outlookCard makes a card an Actionable Message: it names the registered
// provider and refreshes when opened, so a mail read hours later shows
// whether the question is still open.
func outlookCard(c card, originator string, r ref) card {
	c["originator"] = originator
	c["hideOriginalBody"] = true
	c["refresh"] = card{"action": card{"type": "Action.Execute", "verb": verbRefresh, "data": card{"phei": r}}}
	return c
}
