package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// TestMCPHeadersNameTheClaudeProcess: as Claude Code's headersHelper, phei
// names the Claude process (its parent) as the hooks do, so phei links the
// MCP connection to the process's hook session.
func TestMCPHeadersNameTheClaudeProcess(t *testing.T) {
	var out bytes.Buffer
	cmd := mcpHeadersCmd()
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	host, _ := os.Hostname()
	if want := fmt.Sprintf("%s:%d", host, os.Getppid()); got["X-Phei-Proc"] != want {
		t.Fatalf("headers %v, want proc %s", got, want)
	}
}
