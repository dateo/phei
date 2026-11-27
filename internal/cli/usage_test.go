package cli

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/internal/tokens"
	"gitlab.autonubil.net/czeumer/phei/internal/usage"
	"gitlab.autonubil.net/czeumer/phei/internal/web"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

const transcript = `{"type":"user","timestamp":"2026-11-27T10:00:00Z"}
{"type":"assistant","timestamp":"2026-11-27T10:00:30Z","message":{"id":"m1","model":"claude-opus-4","usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":2000,"cache_creation_input_tokens":300}}}
{"type":"assistant","timestamp":"2026-11-27T10:02:00Z","message":{"id":"m2","model":"claude-haiku-4","usage":{"input_tokens":10,"output_tokens":5}}}
`

func TestUsageHook(t *testing.T) {
	cfg := &config.Config{Secret: "x", Users: []config.User{{ID: "klaus", TokenSHA256: []string{tokens.Hash("tok")}}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	host := plugins.New(cfg, log, func(context.Context, string, driver.Answer) driver.AnswerResult { return driver.AnswerResult{} })
	defer host.Close()
	use, _ := usage.New(nil)
	ws := web.New(cfg, host, nil, log)
	ws.SetUsage(use)
	srv := httptest.NewServer(ws.Handler(nil))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	_ = os.WriteFile(path, []byte(transcript), 0o600)
	in, _ := json.Marshal(map[string]string{"session_id": "abc", "transcript_path": path, "cwd": "/src/phei", "hook_event_name": "Stop"})

	t.Setenv("PHEI_TOKEN", "tok")
	t.Setenv("PHEI_URL", srv.URL)
	flags := &cobra.Command{}
	var f clientFlags
	f.add(flags)
	// Twice, as Stop fires after every turn: still counted once.
	for i := 0; i < 2; i++ {
		if err := runUsageHook(context.Background(), &f, flags, strings.NewReader(string(in))); err != nil {
			t.Fatal(err)
		}
	}
	s := use.Summarize("klaus", time.Now().Add(-time.Hour))
	if s.Total.InputTokens != 110 || s.Total.OutputTokens != 55 || s.Total.CacheReadTokens != 2000 || s.Total.Sessions != 1 {
		t.Fatalf("total %+v", s.Total)
	}
	if s.Total.DurationSeconds != 120 {
		t.Fatalf("duration counted %v s, want 120 once", s.Total.DurationSeconds)
	}
	hostname, _ := os.Hostname()
	r := s.Recent[0]
	if r.Hostname != hostname || r.OSUser == "" || r.Agent != "claude-code" || r.Project != "/src/phei" || r.ClientSession != "claude-code:abc" {
		t.Fatalf("record %+v", r.Report)
	}

	// A broken hook input never fails the hook command.
	cmd := usageHookCmd()
	cmd.SetArgs(nil)
	cmd.SetIn(strings.NewReader("not json"))
	cmd.SetErr(io.Discard)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("the hook failed: %v", err)
	}
}
