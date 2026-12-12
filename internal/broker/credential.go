package broker

import (
	"context"
	"fmt"
)

// A credential names the token a request came with (a hash of it, never
// the token), so that one agent's token cannot act on a session another
// token opened, even when both tokens belong to the same user. "" is a
// request without a token of its own (stdio, a browser login): it binds
// nothing and is not checked.

type credentialKey struct{}

// WithCredential returns ctx carrying the request's credential.
func WithCredential(ctx context.Context, cred string) context.Context {
	return context.WithValue(ctx, credentialKey{}, cred)
}

// CredentialFrom is the credential WithCredential put in ctx, or "".
func CredentialFrom(ctx context.Context) string {
	c, _ := ctx.Value(credentialKey{}).(string)
	return c
}

// BindCredential ties session id to cred, the credential that first used
// it, and refuses a request for it with another credential or by another
// user.
func (b *Broker) BindCredential(id, principal, cred string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s, ok := b.sessions[id]; ok && s.Principal != principal {
		return fmt.Errorf("%w: session belongs to another user", ErrForbidden)
	}
	if cred == "" {
		return nil
	}
	if b.creds == nil {
		b.creds = map[string]string{}
	}
	switch bound := b.creds[id]; bound {
	case "":
		b.creds[id] = cred
	case cred:
	default:
		return fmt.Errorf("%w: session %q belongs to another token", ErrForbidden, id)
	}
	return nil
}

// CredentialMatches says whether cred may act as session id: the session
// is bound to cred, or to none, or the request has no credential.
func (b *Broker) CredentialMatches(id, cred string) bool {
	if cred == "" {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	bound := b.creds[id]
	return bound == "" || bound == cred
}
