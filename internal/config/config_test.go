package config

import "testing"

func TestSameAddress(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"Alice@Example.com", "alice@example.com", true},
		{"+49 151 2345-678", "491512345678", true},
		{"+49 (0151) 2345678", "4901512345678", true},
		{"+491512345678", "+491512345679", false},
		{"alice", "ALICE", true},
		{"U123", "u123", true},
		{"12345", "+12345", false}, // too short to be a phone number
		{"user-1234567", "1234567", false},
	} {
		if got := SameAddress(c.a, c.b); got != c.want {
			t.Errorf("SameAddress(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
