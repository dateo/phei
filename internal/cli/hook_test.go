package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestHookForwards: `phei hook` posts the event with the plugin's token and
// the wait, prints phei's answer, prints nothing for {}, and never fails.
func TestHookForwards(t *testing.T) {
	var gotAuth, gotWait, gotBody string
	answer := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","additionalContext":"hi"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hooks/claude-code" {
			http.NotFound(w, r)
			return
		}
		gotAuth, gotWait = r.Header.Get("Authorization"), r.URL.Query().Get("wait")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	t.Setenv(envPluginURL, srv.URL)
	t.Setenv(envPluginToken, "  plugin-token\n")
	t.Setenv(envToken, "")

	run := func() string {
		cmd := hookCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader(`{"session_id":"s","hook_event_name":"PreToolUse"}`))
		cmd.SetArgs([]string{"--wait", "2m"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := run(); out != answer {
		t.Fatalf("out: %q", out)
	}
	if gotAuth != "Bearer plugin-token" || gotWait != (2*time.Minute).String() || !strings.Contains(gotBody, `"PreToolUse"`) {
		t.Fatalf("request: %q %q %q", gotAuth, gotWait, gotBody)
	}

	answer = `{}`
	if out := run(); out != "" {
		t.Fatalf("{} printed %q", out)
	}
	answer = `oops`
	if out := run(); out != "" {
		t.Fatalf("junk printed %q", out)
	}
	srv.Close() // phei is down: the hook stays quiet and succeeds
	if out := run(); out != "" {
		t.Fatalf("down printed %q", out)
	}
}

// TestHookSendsAgent: $PHEI_AGENT goes along as the agent's name.
func TestHookSendsAgent(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	t.Setenv(envPluginURL, srv.URL)
	t.Setenv(envPluginToken, "tok")
	t.Setenv("PHEI_AGENT", "claude-2")
	cmd := hookCmd()
	cmd.SetOut(io.Discard)
	cmd.SetIn(strings.NewReader(`{"session_id":"s","hook_event_name":"PreToolUse"}`))
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotBody, `"agent":"claude-2"`) {
		t.Fatalf("body: %s", gotBody)
	}
}

// TestHookSendsProc: the Claude process (the hook's parent, which /clear
// keeps) goes along, so the human's team choices survive /clear.
func TestHookSendsProc(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	t.Setenv(envPluginURL, srv.URL)
	t.Setenv(envPluginToken, "tok")
	cmd := hookCmd()
	cmd.SetOut(io.Discard)
	cmd.SetIn(strings.NewReader(`{"session_id":"s","hook_event_name":"PreToolUse"}`))
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	if want := fmt.Sprintf(`"proc":"%s:%d"`, host, os.Getppid()); !strings.Contains(gotBody, want) {
		t.Fatalf("body %s lacks %s", gotBody, want)
	}
}
