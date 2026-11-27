package usage

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestReportsAreCumulative(t *testing.T) {
	m, _ := New(nil)
	day := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return day }

	r := Report{ClientSession: "cc-1", Model: "claude-opus", InputTokens: 100, OutputTokens: 10, OSUser: "klaus", Hostname: "laptop", Agent: "claude-code"}
	if _, err := m.Add("alice", "", r); err != nil {
		t.Fatal(err)
	}
	// The same session reports again with its new totals: replaced.
	r.InputTokens, r.OutputTokens = 300, 40
	if _, err := m.Add("alice", "", r); err != nil {
		t.Fatal(err)
	}
	// Another model in the same session, and another session over MCP.
	_, _ = m.Add("alice", "", Report{ClientSession: "cc-1", Model: "claude-haiku", InputTokens: 50, OSUser: "klaus", Hostname: "laptop", Agent: "claude-code"})
	_, _ = m.Add("alice", "S1", Report{Model: "gpt", OutputTokens: 5, CostUSD: 0.25, Hostname: "ci", Agent: "codex"})
	// bob's never shows in alice's.
	_, _ = m.Add("bob", "", Report{ClientSession: "x", InputTokens: 9999})

	s := m.Summarize("alice", day.Add(-time.Hour))
	if s.Total.InputTokens != 350 || s.Total.OutputTokens != 45 || s.Total.CostUSD != 0.25 || s.Total.Sessions != 2 {
		t.Fatalf("total %+v", s.Total)
	}
	if len(s.ByHost) != 2 || s.ByHost[0].Name != "klaus@laptop" || s.ByHost[0].InputTokens != 350 || s.ByHost[0].Sessions != 1 {
		t.Fatalf("by host %+v", s.ByHost)
	}
	if len(s.ByModel) != 3 || s.ByModel[0].Name != "claude-opus" {
		t.Fatalf("by model %+v", s.ByModel)
	}
	if len(s.ByDay) != 1 || s.ByDay[0].Name != "2026-11-27" {
		t.Fatalf("by day %+v", s.ByDay)
	}
	if got := m.Summarize("alice", day.Add(time.Hour)); got.Total.Sessions != 0 {
		t.Fatalf("since filters: %+v", got.Total)
	}

	for name, bad := range map[string]Report{
		"negative":   {ClientSession: "a", InputTokens: -1},
		"empty":      {ClientSession: "a"},
		"no session": {InputTokens: 1},
	} {
		if _, err := m.Add("alice", "", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

const transcript = `{"type":"user","timestamp":"2026-11-27T10:00:00Z","message":{"role":"user","content":"hi"}}
{"type":"assistant","timestamp":"2026-11-27T10:00:05Z","message":{"id":"msg_1","model":"claude-opus-4","usage":{"input_tokens":10,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":3}}}
{"type":"assistant","timestamp":"2026-11-27T10:00:09Z","message":{"id":"msg_1","model":"claude-opus-4","usage":{"input_tokens":10,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":250}}}
not json
{"type":"assistant","timestamp":"2026-11-27T10:05:00Z","message":{"id":"msg_2","model":"claude-opus-4","usage":{"input_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":1000,"output_tokens":100}}}
{"type":"assistant","timestamp":"2026-11-27T10:06:00Z","message":{"id":"msg_3","model":"claude-haiku-4","usage":{"input_tokens":7,"output_tokens":1}}}
{"type":"assistant","timestamp":"2026-11-27T10:07:00Z","message":{"id":"msg_4","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}
`

func TestFromClaudeTranscript(t *testing.T) {
	per, dur, err := FromClaudeTranscript(strings.NewReader(transcript))
	if err != nil {
		t.Fatal(err)
	}
	opus := per["claude-opus-4"]
	if opus.InputTokens != 30 || opus.OutputTokens != 350 || opus.CacheWriteTokens != 1000 || opus.CacheReadTokens != 1000 {
		t.Fatalf("opus %+v", opus)
	}
	if per["claude-haiku-4"].InputTokens != 7 || len(per) != 2 {
		t.Fatalf("models %+v", per)
	}
	if dur != 7*time.Minute {
		t.Fatalf("duration %s", dur)
	}
}
