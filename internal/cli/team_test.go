package cli

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/drivers"
	"gitlab.autonubil.net/czeumer/phei/internal/mcpserver"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/teams"
	"gitlab.autonubil.net/czeumer/phei/internal/tokens"
	"gitlab.autonubil.net/czeumer/phei/internal/web"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// TestWorker: `phei team worker` takes a task, runs the agent on it with
// the task in its environment, and reports the agent's answer.
func TestWorker(t *testing.T) {
	cfg := &config.Config{Secret: "test", Defaults: config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{ID: "alice", TokenSHA256: []string{tokens.Hash("tok")}, Routes: []config.Route{{Driver: "inbox"}}}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	ws := web.New(cfg, host, nil, log)
	b = broker.New(cfg, host, ws.Link, log)
	ws.SetBroker(b)
	_ = host.Register(context.Background(), drivers.Inbox{})
	tm, _ := teams.New(b, nil, log)
	ws.SetTeams(tm)
	ms := mcpserver.New(b, "test", "", nil)
	srv := httptest.NewServer(ws.Handler(func(*http.Request) *mcp.Server { return ms.MCP() }))
	defer srv.Close()

	_, _ = b.OpenSession("lead", "alice", "claude-code")
	if _, err := tm.Create("alice", "lead", "shop"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.Delegate("alice", "lead", "", "Add an index", "users.email")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var log2 bytes.Buffer
	agent := []string{"sh", "-c", `printf '{"is_error":false,"result":"did %s for %s"}' "$PHEI_TASK" "$(echo "$1" | head -1)"`, "agent"}
	done := make(chan error)
	go func() {
		done <- runWorker(ctx, workerConfig{url: srv.URL, token: "tok", team: "shop", name: "box1", dir: t.TempDir(),
			command: agent, timeout: time.Minute, out: &log2})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for tm.Task(task.ID).Status != teams.TaskDone {
		if time.Now().After(deadline) {
			t.Fatalf("task: %+v\n%s", tm.Task(task.ID), log2.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := tm.Task(task.ID); got.Result != "did "+task.ID+" for Add an index" || got.Assignee != "w-alice-box1" {
		t.Fatalf("task: %+v", got)
	}
	cancel()
	<-done
	if team, _ := tm.TeamOf("lead"); len(team.Members) != 1 {
		t.Fatalf("the worker stayed in the team: %+v", team)
	}
}

// TestGitInfo: the repository and worktree an agent works in.
func TestGitInfo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	main := filepath.Join(dir, "shop")
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", main)
	run("-C", main, "commit", "-q", "--allow-empty", "-m", "x")
	run("-C", main, "remote", "add", "origin", "git@example.org:org/shop.git")
	run("-C", main, "worktree", "add", "-q", filepath.Join(dir, "shop-b"), "-b", "b")
	_ = os.Mkdir(filepath.Join(main, "sub"), 0o755)

	in := gitInfo(filepath.Join(main, "sub"))
	if in["repo"] != "git@example.org:org/shop.git" || in["worktree"] != false || !strings.HasSuffix(in["git_root"].(string), "shop") {
		t.Fatalf("main checkout: %v", in)
	}
	if wt := gitInfo(filepath.Join(dir, "shop-b")); wt["worktree"] != true || wt["repo"] != in["repo"] {
		t.Fatalf("worktree: %v", wt)
	}
	if gitInfo(dir) != nil {
		t.Fatal("no repository, yet info")
	}
	if got := withLocal([]byte(`{"hook_event_name":"SessionStart","cwd":"` + main + `"}`)); !bytes.Contains(got, []byte(`"repo":"git@example.org:org/shop.git"`)) {
		t.Fatalf("withLocal: %s", got)
	}
}
