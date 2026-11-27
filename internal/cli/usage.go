package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"gitlab.autonubil.net/czeumer/phei/internal/usage"
)

func usageCmd() *cobra.Command {
	var f clientFlags
	var days int
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show what your agents reported about their usage",
		RunE: func(cmd *cobra.Command, _ []string) error {
			url, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			var s usage.Summary
			if err := apiCall(cmd.Context(), url, token, http.MethodGet, fmt.Sprintf("/api/usage?days=%d", days), nil, &s); err != nil {
				return err
			}
			printSummary(os.Stdout, s, days)
			return nil
		},
	}
	f.add(cmd)
	cmd.Flags().IntVar(&days, "days", 30, "how many days back")
	cmd.AddCommand(usageReportCmd(), usageHookCmd())
	return cmd
}

func usageReportCmd() *cobra.Command {
	var f clientFlags
	var r usage.Report
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Report usage by hand (totals of one session so far; a later report replaces it)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			url, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			fillMachine(&r)
			return apiCall(cmd.Context(), url, token, http.MethodPost, "/api/usage", r, nil)
		},
	}
	f.add(cmd)
	fl := cmd.Flags()
	fl.StringVar(&r.ClientSession, "session", "", "the session these totals are for (required)")
	fl.StringVar(&r.Model, "model", "", "model")
	fl.Int64Var(&r.InputTokens, "input-tokens", 0, "input tokens")
	fl.Int64Var(&r.OutputTokens, "output-tokens", 0, "output tokens")
	fl.Int64Var(&r.CacheReadTokens, "cache-read-tokens", 0, "cache read tokens")
	fl.Int64Var(&r.CacheWriteTokens, "cache-write-tokens", 0, "cache write tokens")
	fl.Float64Var(&r.CostUSD, "cost", 0, "cost in USD")
	fl.Float64Var(&r.DurationSeconds, "seconds", 0, "duration in seconds")
	fl.StringVar(&r.Agent, "agent", "", "the agent, e.g. codex")
	fl.StringVar(&r.Project, "project", "", "what was worked on")
	return cmd
}

func usageHookCmd() *cobra.Command {
	var f clientFlags
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Report a Claude Code session's usage, as a Stop or SessionEnd hook",
		Long: "Reads the hook's JSON from stdin, sums the token usage in the session's transcript per model, and\n" +
			"reports it with this machine's OS user and host name. It never fails the hook: problems go to\n" +
			"stderr. The token comes from $PHEI_TOKEN, --env-file or --token-file.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			ctx, cancel := context.WithTimeout(parent, 10*time.Second)
			defer cancel()
			if err := runUsageHook(ctx, &f, cmd, cmd.InOrStdin()); err != nil {
				fmt.Fprintln(os.Stderr, "phei usage hook:", err)
			}
			return nil
		},
	}
	f.add(cmd)
	return cmd
}

// runUsageHook does the work of `phei usage hook`.
func runUsageHook(ctx context.Context, f *clientFlags, cmd *cobra.Command, stdin io.Reader) error {
	var in struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		Cwd            string `json:"cwd"`
	}
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return fmt.Errorf("reading the hook input: %w", err)
	}
	if in.SessionID == "" || in.TranscriptPath == "" {
		return errors.New("the hook input has no session_id or transcript_path")
	}
	tf, err := os.Open(in.TranscriptPath)
	if err != nil {
		return err
	}
	defer tf.Close()
	perModel, dur, err := usage.FromClaudeTranscript(tf)
	if err != nil {
		return err
	}
	if len(perModel) == 0 {
		return nil // nothing used yet
	}
	url, token, err := f.resolve(cmd)
	if err != nil {
		return err
	}
	// The session's time goes with one model only, the busiest, so totals
	// across models do not count it twice.
	busiest := ""
	for m, r := range perModel {
		if busiest == "" || r.OutputTokens > perModel[busiest].OutputTokens || (r.OutputTokens == perModel[busiest].OutputTokens && m < busiest) {
			busiest = m
		}
	}
	for model, r := range perModel {
		r.ClientSession = "claude-code:" + in.SessionID
		r.Agent = "claude-code"
		r.Project = in.Cwd
		if model == busiest {
			r.DurationSeconds = dur.Seconds()
		}
		fillMachine(&r)
		if err := apiCall(ctx, url, token, http.MethodPost, "/api/usage", r, nil); err != nil {
			return err
		}
	}
	return nil
}

// fillMachine adds this machine's OS user and host name where missing.
func fillMachine(r *usage.Report) {
	if r.OSUser == "" {
		if u, err := user.Current(); err == nil {
			r.OSUser = u.Username
		}
	}
	if r.Hostname == "" {
		r.Hostname, _ = os.Hostname()
	}
}

func apiCall(ctx context.Context, base, token, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(base, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return fmt.Errorf("%s %s: %s %s", method, path, resp.Status, e.Error)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func printSummary(w io.Writer, s usage.Summary, days int) {
	tok := func(t usage.Totals) string {
		cost := "–"
		if t.CostUSD > 0 {
			cost = fmt.Sprintf("$%.2f", t.CostUSD)
		}
		return fmt.Sprintf("%s in\t%s out\t%s cache\t%s\t%d sessions", num(t.InputTokens), num(t.OutputTokens),
			num(t.CacheReadTokens+t.CacheWriteTokens), cost, t.Sessions)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Last %d days\t%s\n", days, tok(s.Total))
	for _, sec := range []struct {
		title  string
		groups []usage.Group
	}{{"By machine", s.ByHost}, {"By model", s.ByModel}, {"By agent", s.ByAgent}} {
		if len(sec.groups) == 0 {
			continue
		}
		fmt.Fprintf(tw, "\n%s\n", sec.title)
		for _, g := range sec.groups {
			fmt.Fprintf(tw, "  %s\t%s\n", g.Name, tok(g.Totals))
		}
	}
	if len(s.ByDay) > 0 {
		fmt.Fprintf(tw, "\nBy day\n")
		days := append([]usage.Group(nil), s.ByDay...)
		sort.Slice(days, func(i, j int) bool { return days[i].Name > days[j].Name })
		for _, g := range days {
			fmt.Fprintf(tw, "  %s\t%s\n", g.Name, tok(g.Totals))
		}
	}
	tw.Flush()
}

// num writes 1234567 as 1.2M.
func num(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}
