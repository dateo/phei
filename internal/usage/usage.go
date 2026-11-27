// Package usage keeps what agents report about their own usage: tokens,
// cost, model, time, and the machine and OS user they ran as.
//
// Reports are cumulative: each one carries the totals of one agent session
// (and model) so far and replaces the previous report of that session, so
// reporting often never counts anything twice.
package usage

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Report is what an agent (or a hook on its behalf) sends.
type Report struct {
	// ClientSession names the agent's session in its own terms (Claude
	// Code's session id, say); empty means phei's MCP session.
	ClientSession    string  `json:"client_session,omitempty"`
	Model            string  `json:"model,omitempty"`
	InputTokens      int64   `json:"input_tokens,omitempty"`
	OutputTokens     int64   `json:"output_tokens,omitempty"`
	CacheReadTokens  int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64   `json:"cache_write_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	DurationSeconds  float64 `json:"duration_seconds,omitempty"`
	RunID            string  `json:"run_id,omitempty"`
	OSUser           string  `json:"os_user,omitempty"`
	Hostname         string  `json:"hostname,omitempty"`
	Agent            string  `json:"agent,omitempty"`
	Project          string  `json:"project,omitempty"`
}

// Record is a report as kept.
type Record struct {
	Report
	Key     string    `json:"key"`
	User    string    `json:"user"`
	First   time.Time `json:"first"`
	Updated time.Time `json:"updated"`
}

// Store keeps records across restarts.
type Store interface {
	PutUsage(Record) error
	LoadUsage() ([]Record, error)
	DeleteUsage(key string) error
}

// ErrInvalid is a report phei will not take.
var ErrInvalid = errors.New("invalid usage report")

// Keep is how long records stay.
const Keep = 400 * 24 * time.Hour

// Manager takes reports and sums them up.
type Manager struct {
	store Store // nil: in memory only
	now   func() time.Time

	mu      sync.Mutex
	records map[string]*Record
}

// New loads the records of store; a nil store keeps them in memory.
func New(store Store) (*Manager, error) {
	m := &Manager{store: store, now: time.Now, records: map[string]*Record{}}
	if store == nil {
		return m, nil
	}
	recs, err := store.LoadUsage()
	if err != nil {
		return nil, fmt.Errorf("load usage: %w", err)
	}
	cutoff := time.Now().Add(-Keep)
	for i := range recs {
		r := recs[i]
		if r.Updated.Before(cutoff) {
			_ = store.DeleteUsage(r.Key)
			continue
		}
		m.records[r.Key] = &r
	}
	return m, nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// Add takes a report of user, from phei session sessionID when it came
// over MCP. It replaces the earlier report of the same agent session and
// model.
func (m *Manager) Add(user, sessionID string, r Report) (Record, error) {
	if r.InputTokens < 0 || r.OutputTokens < 0 || r.CacheReadTokens < 0 || r.CacheWriteTokens < 0 || r.CostUSD < 0 || r.DurationSeconds < 0 {
		return Record{}, fmt.Errorf("%w: numbers cannot be negative", ErrInvalid)
	}
	if r.InputTokens+r.OutputTokens+r.CacheReadTokens+r.CacheWriteTokens == 0 && r.CostUSD == 0 && r.DurationSeconds == 0 {
		return Record{}, fmt.Errorf("%w: nothing to report", ErrInvalid)
	}
	r.ClientSession, r.Model, r.RunID = clip(r.ClientSession, 200), clip(r.Model, 100), clip(r.RunID, 100)
	r.OSUser, r.Hostname, r.Agent, r.Project = clip(r.OSUser, 100), clip(r.Hostname, 255), clip(r.Agent, 200), clip(r.Project, 300)
	session := r.ClientSession
	if session == "" {
		session = "mcp:" + sessionID
	}
	if session == "mcp:" {
		return Record{}, fmt.Errorf("%w: client_session is required outside an MCP session", ErrInvalid)
	}
	key := user + "\x00" + session + "\x00" + r.Model
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := Record{Report: r, Key: key, User: user, First: now, Updated: now}
	if old, ok := m.records[key]; ok {
		rec.First = old.First
	}
	if m.store != nil {
		if err := m.store.PutUsage(rec); err != nil {
			return Record{}, err
		}
	}
	m.records[key] = &rec
	return rec, nil
}

// Totals are sums over records.
type Totals struct {
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	DurationSeconds  float64 `json:"duration_seconds"`
	Sessions         int     `json:"sessions"`
}

func (t *Totals) add(r Record) {
	t.InputTokens += r.InputTokens
	t.OutputTokens += r.OutputTokens
	t.CacheReadTokens += r.CacheReadTokens
	t.CacheWriteTokens += r.CacheWriteTokens
	t.CostUSD += r.CostUSD
	t.DurationSeconds += r.DurationSeconds
}

// Group is the totals of one value of a breakdown (a model, a host, …).
type Group struct {
	Name string `json:"name"`
	Totals
}

// Summary is a user's usage since a time.
type Summary struct {
	Since   time.Time `json:"since"`
	Total   Totals    `json:"total"`
	ByDay   []Group   `json:"by_day"`
	ByModel []Group   `json:"by_model"`
	ByHost  []Group   `json:"by_host"` // os_user@hostname
	ByAgent []Group   `json:"by_agent"`
	Recent  []Record  `json:"recent"` // latest reports, newest first
}

// Summarize sums user's records updated since since.
func (m *Manager) Summarize(user string, since time.Time) Summary {
	m.mu.Lock()
	var recs []Record
	for _, r := range m.records {
		if r.User == user && !r.Updated.Before(since) {
			recs = append(recs, *r)
		}
	}
	m.mu.Unlock()
	s := Summary{Since: since}
	groups := map[string]map[string]*Group{"day": {}, "model": {}, "host": {}, "agent": {}}
	sessions := map[string]map[string]bool{"total": {}, "day": {}, "model": {}, "host": {}, "agent": {}}
	add := func(kind, name string, r Record) {
		if name == "" {
			name = "unknown"
		}
		g, ok := groups[kind][name]
		if !ok {
			g = &Group{Name: name}
			groups[kind][name] = g
		}
		g.add(r)
		sk := kind + "\x00" + name + "\x00" + sessionOf(r)
		if !sessions[kind][sk] {
			sessions[kind][sk] = true
			g.Sessions++
		}
	}
	for _, r := range recs {
		s.Total.add(r)
		if sk := sessionOf(r); !sessions["total"][sk] {
			sessions["total"][sk] = true
			s.Total.Sessions++
		}
		add("day", r.Updated.UTC().Format("2006-01-02"), r)
		add("model", r.Model, r)
		host := r.Hostname
		if r.OSUser != "" {
			host = r.OSUser + "@" + host
		}
		add("host", host, r)
		add("agent", r.Agent, r)
	}
	flat := func(kind string, byName bool) []Group {
		var out []Group
		for _, g := range groups[kind] {
			out = append(out, *g)
		}
		sort.Slice(out, func(i, j int) bool {
			if byName {
				return out[i].Name > out[j].Name
			}
			return out[i].InputTokens+out[i].OutputTokens > out[j].InputTokens+out[j].OutputTokens
		})
		return out
	}
	s.ByDay, s.ByModel, s.ByHost, s.ByAgent = flat("day", true), flat("model", false), flat("host", false), flat("agent", false)
	slices.SortFunc(recs, func(a, b Record) int { return b.Updated.Compare(a.Updated) })
	if len(recs) > 20 {
		recs = recs[:20]
	}
	s.Recent = recs
	return s
}

// sessionOf is the agent session a record belongs to, across models.
func sessionOf(r Record) string {
	k, _, _ := strings.Cut(strings.TrimPrefix(r.Key, r.User+"\x00"), "\x00")
	return k
}
