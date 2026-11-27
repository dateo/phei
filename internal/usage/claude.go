package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// FromClaudeTranscript sums the token usage a Claude Code session
// transcript (JSONL) records, per model. A streamed reply appears in several
// lines with the same message id and growing counts; the last one counts.
// It also reports how long the session ran, first line to last.
func FromClaudeTranscript(r io.Reader) (perModel map[string]Report, duration time.Duration, err error) {
	type usage struct {
		InputTokens      int64 `json:"input_tokens"`
		OutputTokens     int64 `json:"output_tokens"`
		CacheReadTokens  int64 `json:"cache_read_input_tokens"`
		CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
	}
	type line struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Message   struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *usage `json:"usage"`
		} `json:"message"`
	}
	type msg struct {
		model string
		u     usage
	}
	byID := map[string]msg{}
	var order []string
	var first, last time.Time
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var l line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		if !l.Timestamp.IsZero() {
			if first.IsZero() || l.Timestamp.Before(first) {
				first = l.Timestamp
			}
			if l.Timestamp.After(last) {
				last = l.Timestamp
			}
		}
		m := l.Message
		if l.Type != "assistant" || m.Usage == nil || m.Model == "" || m.Model == "<synthetic>" {
			continue
		}
		id := m.ID
		if id == "" {
			id = fmt.Sprintf("line %d", len(order)) // no id: count each line
		}
		if _, seen := byID[id]; !seen {
			order = append(order, id)
		}
		byID[id] = msg{model: m.Model, u: *m.Usage}
	}
	if err := sc.Err(); err != nil {
		return nil, 0, err
	}
	perModel = map[string]Report{}
	for _, id := range order {
		m := byID[id]
		r := perModel[m.model]
		r.Model = m.model
		r.InputTokens += m.u.InputTokens
		r.OutputTokens += m.u.OutputTokens
		r.CacheReadTokens += m.u.CacheReadTokens
		r.CacheWriteTokens += m.u.CacheWriteTokens
		perModel[m.model] = r
	}
	if !first.IsZero() {
		duration = last.Sub(first)
	}
	return perModel, duration, nil
}
