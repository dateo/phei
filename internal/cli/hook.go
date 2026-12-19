package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// The Claude Code plugin's settings reach hook processes as these.
const (
	envPluginURL   = "CLAUDE_PLUGIN_OPTION_URL"
	envPluginToken = "CLAUDE_PLUGIN_OPTION_TOKEN"
)

func hookCmd() *cobra.Command {
	var f clientFlags
	var wait time.Duration
	var agent string
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Forward a Claude Code or Codex hook event to phei, as a command hook",
		Long: "Reads a hook event of Claude Code or Codex from stdin, hands it to phei and prints\n" +
			"phei's answer for the agent (--agent codex for Codex). phei reports each turn as a run,\n" +
			"passes on your messages, stops the agent when you ask, and, while your question mode is\n" +
			"\"phei\", answers permission prompts and continues finished turns from your phone. The\n" +
			"claude-plugin/ directory wires it up for Claude Code.\n\n" +
			"It never fails the hook: when phei can't be reached, the agent goes on as without it,\n" +
			"and the problem goes to stderr. The server and token come from the plugin's settings\n" +
			"($" + envPluginURL + ", $" + envPluginToken + "), else as for the other commands.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, ok := hookPaths[agent]
			if !ok {
				fmt.Fprintf(os.Stderr, "phei hook: unknown agent %q\n", agent)
				return nil
			}
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			out, err := runHook(parent, &f, cmd, cmd.InOrStdin(), wait, path)
			if err != nil {
				fmt.Fprintln(os.Stderr, "phei hook:", err)
				return nil
			}
			_, _ = cmd.OutOrStdout().Write(out)
			return nil
		},
	}
	f.add(cmd)
	cmd.Flags().DurationVar(&wait, "wait", 55*time.Minute, "how long to wait for you on permission prompts and finished turns; keep it below the hook's timeout")
	cmd.Flags().StringVar(&agent, "agent", "claude-code", "the agent that sends the events: claude-code or codex")
	return cmd
}

// hookPaths maps the --agent values to phei's endpoints for them.
var hookPaths = map[string]string{
	"claude-code": "/api/hooks/claude-code",
	"codex":       "/api/hooks/codex",
}

// withLocal adds what phei can only learn on this machine: the agent's name
// ($PHEI_AGENT), where it works (the repository, for its team), the host's
// load, and the team, task or worker it was started for. Unreadable input
// passes as it is.
func withLocal(body []byte) []byte {
	var ev map[string]any
	if json.Unmarshal(body, &ev) != nil {
		return body
	}
	l := map[string]any{"agent": os.Getenv("PHEI_AGENT"), "team": os.Getenv("PHEI_TEAM"), "task": os.Getenv("PHEI_TASK"), "worker": os.Getenv("PHEI_WORKER")}
	l["host"], _ = os.Hostname()
	// The Claude process that runs this hook: /clear starts a new session in
	// it, so phei can keep the human's team choices for the process.
	l["proc"] = fmt.Sprintf("%s:%d", l["host"], os.Getppid())
	l["load1"], l["mem_free_mb"] = hostLoad()
	if mayHaveMoved(ev) {
		if cwd, _ := ev["cwd"].(string); cwd != "" {
			for k, v := range gitInfo(cwd) {
				l[k] = v
			}
		}
	}
	ev["phei"] = l
	out, err := json.Marshal(ev)
	if err != nil {
		return body
	}
	return out
}

// mayHaveMoved tells the events after which the session may work in another
// folder, so the hook looks up its repository (git costs a few ms, so not on
// every hook): its start, a prompt, a Bash command (a cd), and the end of a
// turn. A /goal turn starts without a prompt, and a phei restart forgets the
// repository until one of these comes.
func mayHaveMoved(ev map[string]any) bool {
	switch ev["hook_event_name"] {
	case "SessionStart", "UserPromptSubmit", "Stop":
		return true
	case "PostToolUse":
		return ev["tool_name"] == "Bash"
	}
	return false
}

// runHook forwards one event to the endpoint at path and returns what the agent should read.
func runHook(ctx context.Context, f *clientFlags, cmd *cobra.Command, stdin io.Reader, wait time.Duration, path string) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return nil, err
	}
	body = withLocal(body)
	base, token := os.Getenv(envPluginURL), cleanToken(os.Getenv(envPluginToken))
	if base == "" || token == "" {
		u, t, err := f.resolve(cmd)
		if err != nil {
			return nil, err
		}
		base, token = cmp.Or(base, u), cmp.Or(token, t)
	}
	// Events that wait for the human need the whole wait; the rest are quick.
	ctx, cancel := context.WithTimeout(ctx, wait+30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(base, "/")+path+"?wait="+url.QueryEscape(wait.String()), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(out, &e)
		return nil, fmt.Errorf("%s: %s", resp.Status, cmp.Or(e.Error, strings.TrimSpace(string(out))))
	}
	// Only a JSON object means something to Claude Code; an empty one is nothing.
	var obj map[string]any
	if json.Unmarshal(out, &obj) != nil || len(obj) == 0 {
		return nil, nil
	}
	return out, nil
}
