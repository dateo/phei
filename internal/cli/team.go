package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"gitlab.autonubil.net/czeumer/phei/internal/teams"
)

func teamCmd() *cobra.Command {
	var f clientFlags
	cmd := &cobra.Command{
		Use:   "team",
		Short: "Show your agent teams: members, what they work on, their pressure, and tasks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			url, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			var views []teams.View
			if err := apiCall(cmd.Context(), url, token, http.MethodGet, "/api/teams", nil, &views); err != nil {
				return err
			}
			printTeams(cmd.OutOrStdout(), views)
			return nil
		},
	}
	f.add(cmd)
	cmd.AddCommand(workerCmd(), spawnCmd(), leadCmd())
	return cmd
}

func leadCmd() *cobra.Command {
	var f clientFlags
	var pin bool
	cmd := &cobra.Command{
		Use:   "lead TEAM SESSION",
		Short: "Make an agent lead your team (`phei team` lists the session ids)",
		Long: "Makes the agent session SESSION the leader of TEAM (its name or id). With --pin (the default),\n" +
			"agents can't move the lead away from it, and phei hands it on only when that session ends; the\n" +
			"old and the new leader are told. --pin=false sets an ordinary leader.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			base, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			var t teams.Team
			body := map[string]any{"session_id": args[1], "pin": pin}
			if err := apiCall(cmd.Context(), base, token, http.MethodPost, "/api/teams/"+url.PathEscape(args[0])+"/leader", body, &t); err != nil {
				return err
			}
			state := ""
			if t.Pinned != "" {
				state = ", pinned"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s now leads team %s%s\n", t.Leader(), t.Name, state)
			return nil
		},
	}
	f.add(cmd)
	cmd.Flags().BoolVar(&pin, "pin", true, "keep agents from moving the lead away from it")
	return cmd
}

func printTeams(w io.Writer, views []teams.View) {
	if len(views) == 0 {
		fmt.Fprintln(w, "No teams.")
		return
	}
	for _, v := range views {
		fmt.Fprintf(w, "%s (%s)  %s\n", v.Team.Name, v.Team.ID, v.Team.Repo)
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		for _, p := range v.Peers {
			pressure := []string{}
			if !p.Info.LimitedAt.IsZero() {
				pressure = append(pressure, "usage limit "+p.Info.LimitedAt.Local().Format("15:04"))
			}
			if p.Info.Compactions > 0 {
				pressure = append(pressure, fmt.Sprintf("%d compactions", p.Info.Compactions))
			}
			if p.Info.Load1 > 0 {
				pressure = append(pressure, fmt.Sprintf("load %.1f, %d MB free", p.Info.Load1, p.Info.MemFreeMB))
			}
			doing := p.Info.Activity
			if p.Run != nil {
				doing = p.Run.Title
			}
			role := p.Role
			if p.SessionID == v.Team.Pinned {
				role += " (pinned)"
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", role, p.SessionID, p.Label, p.Info.State, doing, strings.Join(pressure, ", "))
		}
		_ = tw.Flush()
		for _, t := range v.Tasks {
			fmt.Fprintf(w, "  task %s  %-9s %s\n", t.ID, t.Status, t.Title)
		}
	}
}

func workerCmd() *cobra.Command {
	var f clientFlags
	var team, name, dir, command string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Wait for tasks a team hands out and work on each with an agent, e.g. in a container",
		Long: "Joins the team (by name or id) as a worker: a headless member that never leads. It waits for tasks\n" +
			"the team's agents delegate, runs --command with the task as its last argument in --dir, and reports\n" +
			"the agent's answer as the result. The agent's own phei hooks see $PHEI_TASK and $PHEI_WORKER, so its\n" +
			"progress shows on the task's run, and a usage limit hands the task back to the team.\n\n" +
			"The default command is `claude -p --output-format json`; give the agent the permissions its tasks\n" +
			"need up front (a container with --permission-mode, or allow rules), since nobody watches it.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			url, token, err := f.resolve(cmd)
			if err != nil {
				return err
			}
			if name == "" {
				name, _ = os.Hostname()
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runWorker(ctx, workerConfig{url: url, token: token, team: team, name: name, dir: dir,
				command: strings.Fields(command), timeout: timeout, out: cmd.ErrOrStderr()})
		},
	}
	f.add(cmd)
	cmd.Flags().StringVar(&team, "team", "", "the team to work for, by name or id (required)")
	cmd.Flags().StringVar(&name, "name", "", "this worker's name (default: the host name)")
	cmd.Flags().StringVar(&dir, "dir", ".", "where the agent works")
	cmd.Flags().StringVar(&command, "command", "claude -p --output-format json", "the agent to run; the task is appended as one argument")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Hour, "longest an agent may work on one task")
	_ = cmd.MarkFlagRequired("team")
	return cmd
}

type workerConfig struct {
	url, token, team, name, dir string
	command                     []string
	timeout                     time.Duration
	out                         io.Writer
}

// runWorker is `phei team worker`'s loop.
func runWorker(ctx context.Context, c workerConfig) error {
	if len(c.command) == 0 {
		return errors.New("--command is empty")
	}
	host, _ := os.Hostname()
	var reg struct {
		SessionID string     `json:"session_id"`
		Team      teams.Team `json:"team"`
	}
	if err := apiCall(ctx, c.url, c.token, http.MethodPost, "/api/teams/workers", map[string]string{"name": c.name, "team": c.team, "host": host}, &reg); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "phei worker %s: in team %s (%s), waiting for tasks\n", c.name, reg.Team.Name, reg.Team.ID)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = apiCall(ctx, c.url, c.token, http.MethodDelete, "/api/teams/workers/"+reg.SessionID, nil, nil)
	}()
	for ctx.Err() == nil {
		task, err := nextTask(ctx, c, reg.SessionID)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			fmt.Fprintln(c.out, "phei worker:", err)
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			continue
		}
		if task == nil {
			continue
		}
		fmt.Fprintf(c.out, "phei worker %s: task %s: %s\n", c.name, task.ID, task.Title)
		ok, result := runTask(ctx, c, reg.SessionID, *task)
		done := map[string]any{"session_id": reg.SessionID, "ok": ok, "result": result}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		if err := apiCall(rctx, c.url, c.token, http.MethodPost, "/api/teams/tasks/"+task.ID+"/complete", done, nil); err != nil {
			fmt.Fprintln(c.out, "phei worker: reporting", task.ID+":", err)
		}
		cancel()
	}
	return nil
}

// nextTask long-polls for the worker's next task; nil when none came.
func nextTask(ctx context.Context, c workerConfig, sid string) (*teams.Task, error) {
	load, free := hostLoad()
	body, _ := json.Marshal(map[string]any{"load1": load, "mem_free_mb": free})
	ctx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.url, "/")+"/api/teams/workers/"+sid+"/next?wait=50s", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return nil, nil
	case resp.StatusCode >= 300:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var t teams.Task
	return &t, json.NewDecoder(resp.Body).Decode(&t)
}

// runTask runs the agent on a task and returns its outcome.
func runTask(ctx context.Context, c workerConfig, sid string, t teams.Task) (ok bool, result string) {
	prompt := fmt.Sprintf("%s\n\n%s\n\nThis task comes from %s through phei (task %s). Work on it on your own: nobody watches "+
		"this session. When you are done, answer with what you did and where (branch, commits, files), or why it failed.",
		t.Title, t.Instructions, t.FromAgent, t.ID)
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.command[0], append(c.command[1:], prompt)...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "PHEI_TASK="+t.ID, "PHEI_WORKER="+sid, "PHEI_URL="+c.url, "PHEI_TOKEN="+c.token)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	result = strings.TrimSpace(stdout.String())
	// claude -p --output-format json: {"is_error": false, "result": "..."}
	var out struct {
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}
	if json.Unmarshal(stdout.Bytes(), &out) == nil && out.Result != "" {
		result = out.Result
		if out.IsError {
			err = firstErr(err, errors.New("the agent reported an error"))
		}
	}
	if err != nil {
		tail := strings.TrimSpace(stderr.String())
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return false, strings.TrimSpace(fmt.Sprintf("%v\n%s\n%s", err, result, tail))
	}
	return true, result
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func spawnCmd() *cobra.Command {
	var team, dir, worktree, name, agent string
	cmd := &cobra.Command{
		Use:   "spawn [flags] -- PROMPT",
		Short: "Start another agent for your team in a new tmux window",
		Long: "Starts an interactive agent (by default `claude`) with PROMPT in a new tmux window, or a new detached\n" +
			"tmux session when not run inside tmux. $PHEI_TEAM makes its phei hooks join the team as a subordinate.\n" +
			"With --worktree BRANCH it works in a new git worktree of its own beside this checkout, on a new branch,\n" +
			"so the agents don't edit the same files. Attach with `tmux attach -t NAME` to watch or take over.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if team == "" {
				return errors.New("name the team with --team (or $PHEI_TEAM)")
			}
			if _, err := exec.LookPath("tmux"); err != nil {
				return errors.New("phei team spawn needs tmux; without it, run `phei team worker` agents instead")
			}
			prompt := strings.Join(args, " ")
			var err error
			if dir, err = filepath.Abs(dir); err != nil {
				return err
			}
			if worktree != "" {
				root := strings.TrimSpace(output(dir, "git", "rev-parse", "--show-toplevel"))
				if root == "" {
					return fmt.Errorf("%s is no git checkout", dir)
				}
				wt := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-"+strings.ReplaceAll(worktree, "/", "-"))
				if out, err := exec.Command("git", "-C", root, "worktree", "add", wt, "-b", worktree).CombinedOutput(); err != nil {
					return fmt.Errorf("git worktree add: %v: %s", err, out)
				}
				dir = wt
			}
			if name == "" {
				name = "phei-" + time.Now().Format("150405")
			}
			tmux := []string{"new-session", "-d", "-s", name}
			if os.Getenv("TMUX") != "" {
				tmux = []string{"new-window", "-d", "-n", name}
			}
			tmux = append(tmux, "-c", dir, "-e", "PHEI_TEAM="+team, agent, prompt)
			if out, err := exec.Command("tmux", tmux...).CombinedOutput(); err != nil {
				return fmt.Errorf("tmux: %v: %s", err, out)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "started %s in tmux %s, in %s; it joins team %s when its session starts\n", agent, name, dir, team)
			return nil
		},
	}
	cmd.Flags().StringVar(&team, "team", os.Getenv("PHEI_TEAM"), "the team it joins, by name or id (see team_status)")
	cmd.Flags().StringVar(&dir, "dir", ".", "where it works")
	cmd.Flags().StringVar(&worktree, "worktree", "", "a new branch to work on in a git worktree of its own")
	cmd.Flags().StringVar(&name, "name", "", "the tmux window or session name")
	cmd.Flags().StringVar(&agent, "agent", "claude", "the agent command; PROMPT is its argument")
	return cmd
}

func output(dir, name string, args ...string) string {
	c := exec.Command(name, args...)
	c.Dir = dir
	out, _ := c.Output()
	return string(out)
}
