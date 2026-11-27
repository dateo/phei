package driver

import (
	"encoding/json"
	"testing"
)

func TestParseTextAnswer(t *testing.T) {
	opts := []Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}
	schema := json.RawMessage(`{"properties":{"version":{"type":"string","title":"Version"},"replicas":{"type":"integer"},"canary":{"type":"boolean"}},"required":["version"]}`)
	ok := []struct {
		kind, text, want string
	}{
		{KindConfirm, "Yes!", "true"},
		{KindConfirm, " ja ", "true"},
		{KindConfirm, "👍", "true"},
		{KindConfirm, "nope.", "false"},
		{KindChoice, "2", `"prod"`},
		{KindChoice, "1.", `"stg"`},
		{KindChoice, "production", `"prod"`},
		{KindChoice, "STG", `"stg"`},
		{KindText, "  blue-green  ", `"blue-green"`},
		{KindForm, "version: 1.4.2\n- replicas = 3\n*canary*: yes?", ""}, // bad bool below
		{KindForm, "Version: 1.4.2\nreplicas: 3\ncanary: true", `{"canary":true,"replicas":3,"version":"1.4.2"}`},
		{KindForm, `{"version":"2"}`, `{"version":"2"}`},
	}
	for _, c := range ok {
		got, err := ParseTextAnswer(c.kind, opts, schema, c.text)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s %q: accepted as %s", c.kind, c.text, got)
			}
			continue
		}
		if err != nil || string(got) != c.want {
			t.Errorf("%s %q: got %s, %v; want %s", c.kind, c.text, got, err, c.want)
		}
	}
	bad := []struct{ kind, text string }{
		{KindConfirm, "maybe"},
		{KindChoice, "3"},
		{KindChoice, "qa"},
		{KindText, "   "},
		{KindForm, "replicas: 3"},     // version is required
		{KindForm, "colour: blue"},    // no such field
		{KindForm, "just some words"}, // not field lines
		{KindForm, "version: 1\nreplicas: three"},
	}
	for _, c := range bad {
		if got, err := ParseTextAnswer(c.kind, opts, schema, c.text); err == nil {
			t.Errorf("%s %q: accepted as %s", c.kind, c.text, got)
		}
	}
	if _, err := ParseTextAnswer(KindForm, nil, nil, "a: b"); err == nil {
		t.Error("a form without schema took field lines")
	}
}
