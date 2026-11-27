package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// ParseTextAnswer reads an answer someone typed (a chat reply, an SMS, a
// mail) for a question of kind with options or schema:
//
//   - confirm: yes / no, in a few words and languages, or 👍 / 👎
//   - choice: an option's number (1-based, as listed), id or label
//   - text: the text itself
//   - form: one "field: value" line per field (name or title), or a JSON object
//
// Its errors are meant for the person who typed it.
func ParseTextAnswer(kind string, options []Option, schema json.RawMessage, text string) (json.RawMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("the answer is empty")
	}
	switch kind {
	case KindConfirm:
		word := strings.ToLower(strings.TrimFunc(text, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSpace(r) }))
		switch word {
		case "yes", "y", "ja", "j", "true", "ok", "okay", "sure", "yep", "👍", "✅":
			return json.RawMessage("true"), nil
		case "no", "n", "nein", "false", "nope", "👎", "❌":
			return json.RawMessage("false"), nil
		}
		return nil, errors.New("answer yes or no")
	case KindChoice:
		if n, err := strconv.Atoi(strings.TrimSuffix(text, ".")); err == nil && n >= 1 && n <= len(options) {
			return json.Marshal(options[n-1].ID)
		}
		for _, o := range options {
			if strings.EqualFold(text, o.ID) || strings.EqualFold(text, o.Label) {
				return json.Marshal(o.ID)
			}
		}
		var list []string
		for i, o := range options {
			list = append(list, fmt.Sprintf("%d. %s", i+1, o.Label))
		}
		return nil, fmt.Errorf("answer with the number of one of: %s", strings.Join(list, ", "))
	case KindForm:
		return parseFormText(SchemaFields(schema), text)
	}
	return json.Marshal(text)
}

func parseFormText(fields []Field, text string) (json.RawMessage, error) {
	if strings.HasPrefix(text, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(text), &obj); err != nil {
			return nil, fmt.Errorf("not a JSON object: %v", err)
		}
		return json.Marshal(obj)
	}
	if len(fields) == 0 {
		return nil, errors.New("answer with a JSON object")
	}
	out := map[string]any{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*•"))
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			key, value, ok = strings.Cut(line, "=")
		}
		if !ok {
			return nil, fmt.Errorf("write one field per line, like %q", fields[0].Name+": …")
		}
		key = strings.Trim(strings.TrimSpace(key), "`*_")
		f, found := findField(fields, key)
		if !found {
			return nil, fmt.Errorf("there is no field %q", key)
		}
		v, ok, err := f.Parse(value)
		if err != nil {
			return nil, err
		}
		if ok {
			out[f.Name] = v
		}
	}
	for _, f := range fields {
		if _, ok := out[f.Name]; !ok && f.Required {
			return nil, fmt.Errorf("%s is required", f.Title)
		}
	}
	return json.Marshal(out)
}

func findField(fields []Field, key string) (Field, bool) {
	for _, f := range fields {
		if strings.EqualFold(key, f.Name) || strings.EqualFold(key, f.Title) {
			return f, true
		}
	}
	return Field{}, false
}
