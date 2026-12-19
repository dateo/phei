package hooks

// dialect is what differs between the agents whose hooks the handler reads:
// how they are named, and how a finished turn is continued.
type dialect struct {
	label     string // what phei calls the agent to the human
	sidPrefix string // keeps one session id of two agents apart in the broker
	agent     string // the session's agent name unless $PHEI_AGENT sets one
	// continueTurn is the Stop hook's output that has the agent go on with text.
	continueTurn func(text string) map[string]any
}

var claudeDialect = dialect{
	label: "Claude Code", sidPrefix: "cc-", agent: "claude-code",
	continueTurn: func(text string) map[string]any { return withContext("Stop", text) },
}

// codexDialect: Codex reads a permission decision of allow or deny only, which
// is all the handler gives for an ordinary tool call, and continues a stopped
// turn with a block and its reason.
var codexDialect = dialect{
	label: "Codex", sidPrefix: "cx-", agent: "codex",
	continueTurn: func(text string) map[string]any { return map[string]any{"decision": "block", "reason": text} },
}
