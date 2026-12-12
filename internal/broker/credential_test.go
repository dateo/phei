package broker

import (
	"errors"
	"testing"
)

func TestBindCredential(t *testing.T) {
	b, _ := setup(t)
	if _, err := b.OpenSession("cc-1", "alice", "claude-1"); err != nil {
		t.Fatal(err)
	}
	if err := b.BindCredential("cc-1", "alice", "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.BindCredential("cc-1", "alice", "a"); err != nil {
		t.Fatalf("same credential again: %v", err)
	}
	if err := b.BindCredential("cc-1", "alice", "b"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another credential: %v", err)
	}
	if err := b.BindCredential("cc-1", "bob", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another user: %v", err)
	}
	if !b.CredentialMatches("cc-1", "a") || b.CredentialMatches("cc-1", "b") || !b.CredentialMatches("cc-1", "") || !b.CredentialMatches("cc-2", "b") {
		t.Fatal("CredentialMatches")
	}
}
