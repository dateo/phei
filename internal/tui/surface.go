package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/tmc/a2ui"
	b "github.com/tmc/a2ui/a2uibuild"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// Every question is shown as an A2UI surface: phei builds one for the plain
// kinds, and uses the agent's own surface when it sent one the renderer
// understands. A Spec is that surface plus how its events become an answer.
type Spec struct {
	Messages []a2ui.ServerMessage
	// Note is shown above the surface, e.g. why a rich view fell back.
	Note string
	// answer turns a click (button id, its event action) and the current
	// field values into the answer value; ok is false for clicks that do not
	// answer.
	answer func(button string, action *a2ui.EventAction, values map[string]any) (value any, ok bool, err error)
	// submitField answers when Enter is pressed in this field, if set.
	submitField string
}

// Answer maps a click to an answer value.
func (s Spec) Answer(button string, action *a2ui.EventAction, values map[string]any) (json.RawMessage, bool, error) {
	v, ok, err := s.answer(button, action, values)
	if !ok || err != nil {
		return nil, ok, err
	}
	raw, err := json.Marshal(v)
	return raw, true, err
}

// SubmitField is the text field whose Enter answers, or "".
func (s Spec) SubmitField() string { return s.submitField }

const (
	catalog = "https://a2ui.org/specification/v0_9/basic_catalog.json"
	// IDs of the parts phei generates.
	idRoot   = "root"
	idPrompt = "prompt"
	idSend   = "send"
	idAnswer = "answer"
)

// maxButtons is the most options shown as buttons; more use a picker.
const maxButtons = 6

// SpecFor builds the surface for q.
func SpecFor(q broker.QuestionView, canRender func([]a2ui.ServerMessage) bool) Spec {
	note := ""
	if len(q.Surface) > 0 {
		if msgs, err := agentSurface(q.Surface); err == nil && canRender(msgs) {
			return Spec{Messages: msgs, answer: surfaceAnswer}
		}
		note = "The agent sent a rich view this terminal cannot show; it is in the web inbox. Simple form:"
	}
	s := b.NewSurface("q-"+q.ID, catalog)
	var spec Spec
	switch q.Kind {
	case driver.KindConfirm:
		s, spec = confirm(s)
	case driver.KindChoice:
		s, spec = choice(s, q.Options)
	case driver.KindForm:
		s, spec = form(s, q.Schema)
	default:
		s, spec = text(s)
	}
	s = s.Add(b.Text(idPrompt, a2ui.StringLiteral(q.Prompt)))
	spec.Messages = s.Messages()
	spec.Note = note
	return spec
}

// agentSurface decodes the agent's surface: an array of A2UI messages.
func agentSurface(raw json.RawMessage) ([]a2ui.ServerMessage, error) {
	var msgs []a2ui.ServerMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if m.Version != a2ui.Version {
			return nil, fmt.Errorf("A2UI %s, not %s", m.Version, a2ui.Version)
		}
	}
	return msgs, nil
}

// surfaceAnswer answers a form question asked with the agent's own surface:
// the clicked action's name and every field's value.
func surfaceAnswer(button string, action *a2ui.EventAction, values map[string]any) (any, bool, error) {
	if action == nil {
		return nil, false, nil
	}
	return map[string]any{"action": action.Name, "values": values}, true, nil
}

func eventAction(name string) a2ui.Action {
	return a2ui.Action{Event: &a2ui.EventAction{Name: name}}
}

// button adds a button labelled label whose event is named id.
func button(s b.Surface, id, label string) b.Surface {
	return s.Add(b.Text(id+".label", a2ui.StringLiteral(label))).Add(b.Button(id, eventAction(id), id+".label"))
}

func layout(s b.Surface, rows ...string) b.Surface {
	return s.Add(b.Column(idRoot, b.Children(append([]string{idPrompt}, rows...)...)))
}

func confirm(s b.Surface) (b.Surface, Spec) {
	s = button(s, "yes", "Yes")
	s = button(s, "no", "No")
	s = s.Add(b.Row("buttons", b.Children("yes", "no")))
	s = layout(s, "buttons")
	return s, Spec{answer: func(id string, _ *a2ui.EventAction, _ map[string]any) (any, bool, error) {
		switch id {
		case "yes":
			return true, true, nil
		case "no":
			return false, true, nil
		}
		return nil, false, nil
	}}
}

func choice(s b.Surface, options []driver.Option) (b.Surface, Spec) {
	if len(options) <= maxButtons {
		var ids []string
		byButton := map[string]string{}
		for i, o := range options {
			id := "opt" + strconv.Itoa(i)
			s = button(s, id, o.Label)
			ids = append(ids, id)
			byButton[id] = o.ID
		}
		s = s.Add(b.Row("buttons", b.Children(ids...)))
		s = layout(s, "buttons")
		return s, Spec{answer: func(id string, _ *a2ui.EventAction, _ map[string]any) (any, bool, error) {
			v, ok := byButton[id]
			return v, ok, nil
		}}
	}
	var opts []a2ui.ChoiceOption
	for _, o := range options {
		opts = append(opts, a2ui.ChoiceOption{Label: a2ui.StringLiteral(o.Label), Value: o.ID})
	}
	s = s.Add(b.ChoicePicker(idAnswer, opts, a2ui.StringListLiteral(nil)))
	s = button(s, idSend, "Send")
	s = layout(s, idAnswer, idSend)
	return s, Spec{answer: func(id string, _ *a2ui.EventAction, values map[string]any) (any, bool, error) {
		if id != idSend {
			return nil, false, nil
		}
		picked, _ := values[idAnswer].([]string)
		if len(picked) == 0 {
			return nil, true, fmt.Errorf("pick an option first")
		}
		return picked[0], true, nil
	}}
}

func text(s b.Surface) (b.Surface, Spec) {
	s = s.Add(b.TextField(idAnswer, a2ui.StringLiteral("Answer")))
	s = button(s, idSend, "Send")
	s = layout(s, idAnswer, idSend)
	return s, Spec{submitField: idAnswer, answer: func(id string, _ *a2ui.EventAction, values map[string]any) (any, bool, error) {
		if id != idSend && id != idAnswer {
			return nil, false, nil
		}
		v, _ := values[idAnswer].(string)
		if strings.TrimSpace(v) == "" {
			return nil, true, fmt.Errorf("type an answer first")
		}
		return v, true, nil
	}}
}

// field is one property of a form schema.
type field struct {
	Name     string
	Title    string
	Type     string
	Enum     []string
	Required bool
}

func form(s b.Surface, schema json.RawMessage) (b.Surface, Spec) {
	fields := schemaFields(schema)
	if len(fields) == 0 {
		// No usable schema: take the object as JSON.
		s = s.Add(b.TextField(idAnswer, a2ui.StringLiteral("Answer (JSON object)")))
		s = button(s, idSend, "Send")
		s = layout(s, idAnswer, idSend)
		return s, Spec{answer: func(id string, _ *a2ui.EventAction, values map[string]any) (any, bool, error) {
			if id != idSend {
				return nil, false, nil
			}
			raw, _ := values[idAnswer].(string)
			var obj map[string]any
			if err := json.Unmarshal([]byte(raw), &obj); err != nil {
				return nil, true, fmt.Errorf("not a JSON object: %v", err)
			}
			return obj, true, nil
		}}
	}
	var rows []string
	for _, f := range fields {
		id := "f." + f.Name
		label := f.Title
		if f.Required {
			label += " *"
		}
		switch {
		case len(f.Enum) > 0:
			var opts []a2ui.ChoiceOption
			for _, e := range f.Enum {
				opts = append(opts, a2ui.ChoiceOption{Label: a2ui.StringLiteral(e), Value: e})
			}
			c := b.ChoicePicker(id, opts, a2ui.StringListLiteral(nil))
			l := a2ui.StringLiteral(label)
			c.ChoicePicker.Label = &l
			s = s.Add(c)
		case f.Type == "boolean":
			s = s.Add(b.CheckBox(id, a2ui.StringLiteral(label), a2ui.BoolLiteral(false)))
		default:
			s = s.Add(b.TextField(id, a2ui.StringLiteral(label)))
		}
		rows = append(rows, id)
	}
	s = button(s, idSend, "Send")
	s = layout(s, append(rows, idSend)...)
	return s, Spec{answer: func(id string, _ *a2ui.EventAction, values map[string]any) (any, bool, error) {
		if id != idSend {
			return nil, false, nil
		}
		out, err := formValues(fields, values)
		return out, true, err
	}}
}

// formValues converts the surface's field values to the schema's types.
func formValues(fields []field, values map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for _, f := range fields {
		v := values["f."+f.Name]
		switch x := v.(type) {
		case []string:
			if len(x) > 0 {
				out[f.Name] = x[0]
			}
		case bool:
			out[f.Name] = x
		case string:
			if x == "" {
				break
			}
			switch f.Type {
			case "integer":
				n, err := strconv.ParseInt(x, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("%s: not a whole number", f.Title)
				}
				out[f.Name] = n
			case "number":
				n, err := strconv.ParseFloat(x, 64)
				if err != nil {
					return nil, fmt.Errorf("%s: not a number", f.Title)
				}
				out[f.Name] = n
			default:
				out[f.Name] = x
			}
		}
		if _, ok := out[f.Name]; !ok && f.Required {
			return nil, fmt.Errorf("%s is required", f.Title)
		}
	}
	return out, nil
}

// schemaFields reads the flat properties of a JSON Schema, in the order they
// are written.
func schemaFields(schema json.RawMessage) []field {
	var s struct {
		Properties json.RawMessage `json:"properties"`
		Required   []string        `json:"required"`
	}
	if len(schema) == 0 || json.Unmarshal(schema, &s) != nil || len(s.Properties) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(s.Properties))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out []field
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil
		}
		name, _ := t.(string)
		var p struct {
			Type  string `json:"type"`
			Title string `json:"title"`
			Enum  []any  `json:"enum"`
		}
		if err := dec.Decode(&p); err != nil {
			return nil
		}
		f := field{Name: name, Title: p.Title, Type: p.Type, Required: slices.Contains(s.Required, name)}
		if f.Title == "" {
			f.Title = name
		}
		for _, e := range p.Enum {
			f.Enum = append(f.Enum, fmt.Sprint(e))
		}
		out = append(out, f)
	}
	return out
}
