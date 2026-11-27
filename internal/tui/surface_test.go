package tui

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// harness drives a rendered surface with keys, the way the TUI does.
type harness struct {
	t    *testing.T
	spec Spec
	form Form
}

func open(t *testing.T, q broker.QuestionView) *harness {
	t.Helper()
	spec := SpecFor(q, canRender)
	f, err := render(spec.Messages)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	f.SetSize(80, 40)
	f.Focus()
	return &harness{t: t, spec: spec, form: f}
}

// press sends keys and returns the answer the first answering interaction
// produced, or nil.
func (h *harness) press(keys ...tea.KeyPressMsg) (json.RawMessage, error) {
	h.t.Helper()
	for _, k := range keys {
		f, cmd := h.form.Update(k)
		h.form = f.(Form)
		for _, msg := range run(cmd) {
			it, ok := interaction(msg)
			if !ok || (it.Submit && it.ID != h.spec.SubmitField()) {
				continue
			}
			v, answers, err := h.spec.Answer(it.ID, it.Action, h.form.FieldValues())
			if answers {
				return v, err
			}
		}
	}
	return nil, nil
}

// run executes cmd and any batch it returns, collecting the messages.
func run(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			out = append(out, run(c)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

var (
	tab   = tea.KeyPressMsg{Code: tea.KeyTab}
	enter = tea.KeyPressMsg{Code: tea.KeyEnter}
	space = tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	down  = tea.KeyPressMsg{Code: tea.KeyDown}
)

func typed(s string) []tea.KeyPressMsg {
	var out []tea.KeyPressMsg
	for _, r := range s {
		out = append(out, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return out
}

func keys(groups ...any) []tea.KeyPressMsg {
	var out []tea.KeyPressMsg
	for _, g := range groups {
		switch k := g.(type) {
		case tea.KeyPressMsg:
			out = append(out, k)
		case []tea.KeyPressMsg:
			out = append(out, k...)
		}
	}
	return out
}

// answerAfter tries the key sequence after 0..3 leading tabs, since where
// focus starts is the renderer's business, not phei's.
func answerAfter(t *testing.T, q broker.QuestionView, seq ...tea.KeyPressMsg) json.RawMessage {
	t.Helper()
	for lead := 0; lead < 4; lead++ {
		h := open(t, q)
		pre := make([]tea.KeyPressMsg, lead)
		for i := range pre {
			pre[i] = tab
		}
		v, err := h.press(append(pre, seq...)...)
		if err == nil && v != nil {
			return v
		}
	}
	t.Fatalf("no answer for %s", q.Kind)
	return nil
}

func TestConfirm(t *testing.T) {
	q := broker.QuestionView{ID: "q1", Prompt: "Deploy?", Kind: driver.KindConfirm}
	if got := answerAfter(t, q, enter); string(got) != "true" {
		t.Fatalf("first button: got %s, want true", got)
	}
	if got := answerAfter(t, q, tab, enter); string(got) != "false" {
		t.Fatalf("second button: got %s, want false", got)
	}
}

func TestChoiceButtons(t *testing.T) {
	q := broker.QuestionView{ID: "q2", Prompt: "Where?", Kind: driver.KindChoice,
		Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}}
	if got := answerAfter(t, q, tab, enter); string(got) != `"prod"` {
		t.Fatalf("got %s, want the option id", got)
	}
}

func TestChoicePickerForManyOptions(t *testing.T) {
	var opts []driver.Option
	for _, l := range strings.Fields("a b c d e f g h") {
		opts = append(opts, driver.Option{ID: l, Label: strings.ToUpper(l)})
	}
	q := broker.QuestionView{ID: "q3", Prompt: "Pick", Kind: driver.KindChoice, Options: opts}
	if got := answerAfter(t, q, down, down, space, tab, enter); string(got) != `"c"` {
		t.Fatalf("got %s", got)
	}
}

func TestTextSubmitsOnEnter(t *testing.T) {
	q := broker.QuestionView{ID: "q4", Prompt: "Name?", Kind: driver.KindText}
	if got := answerAfter(t, q, keys(typed("blue-green"), enter)...); string(got) != `"blue-green"` {
		t.Fatalf("got %s", got)
	}
}

func TestTextRefusesEmpty(t *testing.T) {
	h := open(t, broker.QuestionView{ID: "q5", Prompt: "Name?", Kind: driver.KindText})
	if _, err := h.press(tab, enter, tab, enter); err == nil {
		t.Fatal("an empty text answer went through")
	}
}

func TestFormFromSchema(t *testing.T) {
	q := broker.QuestionView{ID: "q6", Prompt: "Release", Kind: driver.KindForm, Schema: json.RawMessage(`{
		"type": "object",
		"properties": {
			"version": {"type": "string", "title": "Version"},
			"replicas": {"type": "integer"},
			"canary": {"type": "boolean"}
		},
		"required": ["version"]
	}`)}
	if f := driver.SchemaFields(q.Schema); len(f) != 3 || f[0].Name != "version" || f[2].Name != "canary" || !f[0].Required {
		t.Fatalf("schema fields out of order or wrong: %+v", f)
	}
	got := answerAfter(t, q, keys(typed("1.4.2"), tab, typed("3"), tab, space, tab, enter)...)
	var v map[string]any
	if err := json.Unmarshal(got, &v); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"version": "1.4.2", "replicas": float64(3), "canary": true}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %v, want %v", v, want)
	}
}

func TestFormRequiresRequired(t *testing.T) {
	h := open(t, broker.QuestionView{ID: "q7", Prompt: "x", Kind: driver.KindForm,
		Schema: json.RawMessage(`{"properties":{"a":{"type":"string"}},"required":["a"]}`)})
	for i := 0; i < 4; i++ {
		if _, err := h.press(tab, enter); err != nil {
			return
		}
	}
	t.Fatal("a form without its required field went through")
}

const agentSurfaceV09 = `[
 {"version":"v0.9","createSurface":{"surfaceId":"deploy","catalogId":"https://a2ui.org/specification/v0_9/basic_catalog.json"}},
 {"version":"v0.9","updateComponents":{"surfaceId":"deploy","components":[
   {"id":"root","component":"Column","children":["title","note","approve"]},
   {"id":"title","component":"Text","text":"Roll out 1.4.2 to prod?"},
   {"id":"note","component":"TextField","label":"Note"},
   {"id":"approve.label","component":"Text","text":"Approve"},
   {"id":"approve","component":"Button","child":"approve.label","action":{"event":{"name":"approve"}}}
 ]}}
]`

func TestAgentSurface(t *testing.T) {
	q := broker.QuestionView{ID: "q8", Prompt: "Roll out?", Kind: driver.KindForm, Surface: json.RawMessage(agentSurfaceV09)}
	if spec := SpecFor(q, canRender); spec.Note != "" {
		t.Fatalf("v0.9 surface fell back: %s", spec.Note)
	}
	got := answerAfter(t, q, keys(typed("lgtm"), tab, enter)...)
	var v struct {
		Action string         `json:"action"`
		Values map[string]any `json:"values"`
	}
	if err := json.Unmarshal(got, &v); err != nil {
		t.Fatal(err)
	}
	if v.Action != "approve" || v.Values["note"] != "lgtm" {
		t.Fatalf("got %s", got)
	}
}

func TestUnsupportedSurfaceFallsBack(t *testing.T) {
	v10 := strings.ReplaceAll(agentSurfaceV09, `"v0.9"`, `"v1.0"`)
	q := broker.QuestionView{ID: "q9", Prompt: "Roll out?", Kind: driver.KindForm, Surface: json.RawMessage(v10),
		Schema: json.RawMessage(`{"properties":{"note":{"type":"string"}}}`)}
	spec := SpecFor(q, canRender)
	if spec.Note == "" {
		t.Fatal("expected a note about the fallback")
	}
	if got := answerAfter(t, q, keys(typed("ok"), tab, enter)...); string(got) != `{"note":"ok"}` {
		t.Fatalf("got %s", got)
	}
}
