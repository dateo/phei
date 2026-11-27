// Package tokens keeps the access tokens users make for themselves: for
// their agents (MCP), the TUI and scripts. Only a token's SHA-256 is kept;
// the token itself is shown once, when it is made.
package tokens

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// Token is a token's record; the secret is not in it.
type Token struct {
	ID       string     `json:"id"`
	User     string     `json:"user"`
	Name     string     `json:"name"`
	Hash     string     `json:"hash"`
	Prefix   string     `json:"prefix"`
	Created  time.Time  `json:"created"`
	Expires  *time.Time `json:"expires,omitempty"`
	LastUsed *time.Time `json:"lastUsed,omitempty"`
}

// Store keeps tokens across restarts.
type Store interface {
	PutToken(Token) error
	DeleteToken(id string) error
	LoadTokens() ([]Token, error)
}

var (
	ErrNotFound = errors.New("no such token")
	ErrInvalid  = errors.New("invalid token request")
)

// Manager makes, checks and revokes tokens.
type Manager struct {
	store Store // nil: in memory only
	log   *slog.Logger
	now   func() time.Time

	mu     sync.Mutex
	byID   map[string]*Token
	byHash map[string]*Token
}

// lastUsedEvery is how often a token's last use is written to the store;
// it is kept exactly in memory.
const lastUsedEvery = 10 * time.Minute

// MaxPerUser caps how many tokens one user can hold.
const MaxPerUser = 50

// New loads the tokens of store; a nil store keeps them in memory.
func New(store Store, log *slog.Logger) (*Manager, error) {
	m := &Manager{store: store, log: log, now: time.Now, byID: map[string]*Token{}, byHash: map[string]*Token{}}
	if store == nil {
		return m, nil
	}
	ts, err := store.LoadTokens()
	if err != nil {
		return nil, fmt.Errorf("load tokens: %w", err)
	}
	for i := range ts {
		t := ts[i]
		m.byID[t.ID], m.byHash[t.Hash] = &t, &t
	}
	return m, nil
}

// Hash is how a token is kept.
func Hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// NewSecret makes a token secret.
func NewSecret() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "phei_" + base64.RawURLEncoding.EncodeToString(b)
}

// Create makes a token for user, valid for ttl (0: until revoked), and
// returns its secret, which is not kept.
func (m *Manager) Create(user, name string, ttl time.Duration) (string, Token, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return "", Token{}, fmt.Errorf("%w: give the token a name of up to 100 characters", ErrInvalid)
	}
	if ttl < 0 {
		return "", Token{}, fmt.Errorf("%w: negative lifetime", ErrInvalid)
	}
	secret := NewSecret()
	now := m.now()
	t := Token{ID: "t_" + NewSecret()[5:17], User: user, Name: name, Hash: Hash(secret), Prefix: secret[:9], Created: now}
	if ttl > 0 {
		exp := now.Add(ttl)
		t.Expires = &exp
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.list(user)) >= MaxPerUser {
		return "", Token{}, fmt.Errorf("%w: at most %d tokens per user; revoke some first", ErrInvalid, MaxPerUser)
	}
	if m.store != nil {
		if err := m.store.PutToken(t); err != nil {
			return "", Token{}, err
		}
	}
	m.byID[t.ID], m.byHash[t.Hash] = &t, &t
	return secret, t, nil
}

// Lookup returns the token secret belongs to, if it is valid, and notes its
// use.
func (m *Manager) Lookup(secret string) (Token, bool) {
	h := Hash(secret)
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.byHash[h]
	if !ok {
		return Token{}, false
	}
	now := m.now()
	if t.Expires != nil && now.After(*t.Expires) {
		return Token{}, false
	}
	persist := t.LastUsed == nil || now.Sub(*t.LastUsed) > lastUsedEvery
	t.LastUsed = &now
	if persist && m.store != nil {
		if err := m.store.PutToken(*t); err != nil && m.log != nil {
			m.log.Warn("saving token use failed", "token", t.ID, "err", err)
		}
	}
	return *t, true
}

// List returns user's tokens, newest first.
func (m *Manager) List(user string) []Token {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list(user)
}

func (m *Manager) list(user string) []Token {
	var out []Token
	for _, t := range m.byID {
		if t.User == user {
			out = append(out, *t)
		}
	}
	slices.SortFunc(out, func(a, b Token) int { return b.Created.Compare(a.Created) })
	return out
}

// Revoke deletes user's token id.
func (m *Manager) Revoke(user, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.byID[id]
	if !ok || t.User != user {
		return ErrNotFound
	}
	if m.store != nil {
		if err := m.store.DeleteToken(id); err != nil {
			return err
		}
	}
	delete(m.byID, id)
	delete(m.byHash, t.Hash)
	return nil
}
