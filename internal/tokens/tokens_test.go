package tokens

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type memStore map[string]Token

func (m memStore) PutToken(t Token) error      { m[t.ID] = t; return nil }
func (m memStore) DeleteToken(id string) error { delete(m, id); return nil }
func (m memStore) LoadTokens() ([]Token, error) {
	var out []Token
	for _, t := range m {
		out = append(out, t)
	}
	return out, nil
}

func TestTokens(t *testing.T) {
	st := memStore{}
	m, _ := New(st, nil)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	secret, tok, err := m.Create("alice", "laptop", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "phei_") || tok.Hash != Hash(secret) || strings.Contains(st[tok.ID].Hash, secret) || tok.Prefix != secret[:9] {
		t.Fatalf("token %+v for %s", tok, secret)
	}
	if got, ok := m.Lookup(secret); !ok || got.User != "alice" || got.LastUsed == nil {
		t.Fatalf("lookup: %v %+v", ok, got)
	}
	if _, ok := m.Lookup(secret + "x"); ok {
		t.Fatal("a wrong secret matched")
	}

	short, _, _ := m.Create("alice", "ci", time.Hour)
	now = now.Add(2 * time.Hour)
	if _, ok := m.Lookup(short); ok {
		t.Fatal("an expired token still works")
	}
	if _, _, err := m.Create("bob", "  ", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nameless token: %v", err)
	}
	if n := len(m.List("alice")); n != 2 {
		t.Fatalf("alice has %d tokens", n)
	}
	if len(m.List("bob")) != 0 {
		t.Fatal("bob sees tokens")
	}
	if err := m.Revoke("bob", tok.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob revoked alice's token: %v", err)
	}

	// A restart keeps them.
	m2, _ := New(st, nil)
	if _, ok := m2.Lookup(secret); !ok {
		t.Fatal("token lost across restart")
	}
	if err := m2.Revoke("alice", tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := m2.Lookup(secret); ok {
		t.Fatal("a revoked token still works")
	}
	if _, ok := st[tok.ID]; ok {
		t.Fatal("revoked token still stored")
	}
}

func TestPerUserCap(t *testing.T) {
	m, _ := New(nil, nil)
	for i := 0; i < MaxPerUser; i++ {
		if _, _, err := m.Create("alice", "t", 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := m.Create("alice", "one more", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cap: %v", err)
	}
}
