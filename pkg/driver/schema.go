package driver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Field is one property of a form question's JSON Schema, which phei keeps
// flat: strings, numbers, integers, booleans and enums.
type Field struct {
	Name     string
	Title    string
	Type     string
	Enum     []string
	Required bool
}

// SchemaFields reads the properties of a form schema in the order they are
// written. It returns nil when there is no usable schema.
func SchemaFields(schema json.RawMessage) []Field {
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
	var out []Field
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
		f := Field{Name: name, Title: p.Title, Type: p.Type, Required: slices.Contains(s.Required, name)}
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

// Parse converts a field value a channel returned as text (a form input)
// to the field's type. ok is false for an empty value.
func (f Field) Parse(s string) (v any, ok bool, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false, nil
	}
	switch f.Type {
	case "integer":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("%s: not a whole number", f.Title)
		}
		return n, true, nil
	case "number":
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, false, fmt.Errorf("%s: not a number", f.Title)
		}
		return n, true, nil
	case "boolean":
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, false, fmt.Errorf("%s: not true or false", f.Title)
		}
		return b, true, nil
	}
	if len(f.Enum) > 0 && !slices.Contains(f.Enum, s) {
		return nil, false, fmt.Errorf("%s: not one of the choices", f.Title)
	}
	return s, true, nil
}
