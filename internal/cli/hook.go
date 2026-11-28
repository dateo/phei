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
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Forward a Claude Code hook event to phei, as a command hook",
		Long: "Reads a Claude Code hook event from stdin, hands it to phei and prints phei's answer for\n" +
			"Claude Code. phei reports each turn as a run, passes on your messages, stops Claude when\n" +
			"you ask, and, while your question mode is \"phei\", answers permission prompts and continues\n" +
			"finished turns from your phone. The claude-plugin/ directory wires it up.\n\n" +
			"It never fails the hook: when phei can't be reached, Claude Code goes on as without it,\n" +
			"and the problem goes to stderr. The server and token come from the plugin's settings\n" +
			"($" + envPluginURL + ", $" + envPluginToken + "), else as for the other commands.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			out, err := runHook(parent, &f, cmd, cmd.InOrStdin(), wait)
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
	return cmd
}

// runHook forwards one event and returns what Claude Code should read.
func runHook(ctx context.Context, f *clientFlags, cmd *cobra.Command, stdin io.Reader, wait time.Duration) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return nil, err
	}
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
		strings.TrimSuffix(base, "/")+"/api/hooks/claude-code?wait="+url.QueryEscape(wait.String()), bytes.NewReader(body))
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
