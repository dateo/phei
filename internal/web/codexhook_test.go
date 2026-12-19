package web

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/dateo/phei/internal/hooks"
	"github.com/dateo/phei/internal/settings"
)

// TestCodexHookEndpoint: /api/hooks/codex takes Codex's hook events once the
// server has them, and says so when it does not.
func TestCodexHookEndpoint(t *testing.T) {
	srv, ws := start(t)
	body := map[string]any{"session_id": "cx1", "hook_event_name": "UserPromptSubmit", "cwd": "/src/shop", "prompt": "hi"}

	code, out := api(t, http.MethodPost, srv.URL+"/api/hooks/codex", "tok-alice", body)
	if code != http.StatusNotImplemented || !strings.Contains(out["error"].(string), "hooks are not available on this server") {
		t.Fatalf("without hooks: %d %v", code, out)
	}

	set, _ := settings.New(nil)
	ws.SetCodexHooks(hooks.NewCodex(ws.b, set, slog.New(slog.NewTextHandler(io.Discard, nil))))
	code, out = api(t, http.MethodPost, srv.URL+"/api/hooks/codex", "tok-alice", body)
	hso, _ := out["hookSpecificOutput"].(map[string]any)
	if code != http.StatusOK || hso["additionalContext"] == nil {
		t.Fatalf("with hooks: %d %v", code, out)
	}
}
