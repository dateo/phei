package cli

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// mcpHeadersCmd is Claude Code's headersHelper for phei's MCP server: it
// names the Claude process (its parent, host:pid, as phei hook does), so
// phei links the MCP connection to the process's hook session and the
// agent's team tools act in the team that session joined.
func mcpHeadersCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mcp-headers",
		Short: "Print the MCP headers that link a Claude Code process to its phei hook session (for headersHelper)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			host, _ := os.Hostname()
			h := map[string]string{"X-Phei-Proc": fmt.Sprintf("%s:%d", host, os.Getppid())}
			if a := os.Getenv("PHEI_AGENT"); a != "" {
				h["X-Phei-Agent"] = a
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(h)
		},
	}
}
