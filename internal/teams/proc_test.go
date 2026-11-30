package teams

import "testing"

// SessionOfProc: the hook session a Claude process runs now, so its MCP
// connection acts in the session's team.
func TestSessionOfProc(t *testing.T) {
	b, m := setup(t, nil)
	open(t, b, "alice", "cc-a", "cc-b")
	open(t, b, "bob", "cc-x")
	m.SetProc("cc-a", "box:1")
	m.SetProc("cc-b", "box:2")
	m.SetProc("cc-x", "box:3")
	if got := m.SessionOfProc("alice", "box:1", "claude-code"); got != "cc-a" {
		t.Fatalf("box:1 → %q", got)
	}
	if got := m.SessionOfProc("alice", "box:3", "claude-code"); got != "" {
		t.Fatalf("another user's process: %q", got)
	}
	// /clear: a new session in the same process.
	m.SessionEnded("cc-a", "clear")
	b.CloseSession("cc-a")
	open(t, b, "alice", "cc-c")
	m.SetProc("cc-c", "box:1")
	if got := m.SessionOfProc("alice", "box:1", "claude-code"); got != "cc-c" {
		t.Fatalf("after /clear → %q", got)
	}
	if got := m.SessionOfProc("alice", "", "claude-code"); got != "" {
		t.Fatalf("no proc → %q", got)
	}
}

// Review fix: another agent of the same user naming this process gets
// nothing; only the process's own agent is linked.
func TestSessionOfProcOnlyForTheSameAgent(t *testing.T) {
	b, m := setup(t, nil)
	openAs(t, b, "alice", "claude-1", "cc-lead")
	m.SetProc("cc-lead", "box:1")
	if got := m.SessionOfProc("alice", "box:1", "claude-2"); got != "" {
		t.Fatalf("claude-2 linked to claude-1's session: %q", got)
	}
	if got := m.SessionOfProc("alice", "box:1", ""); got != "" {
		t.Fatalf("no agent named: %q", got)
	}
	if got := m.SessionOfProc("alice", "box:1", "claude-1"); got != "cc-lead" {
		t.Fatalf("own agent: %q", got)
	}
}
