package plugins

import (
	"context"
	"path/filepath"

	"bytes"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"log/slog"
	"strings"
	"testing"
)

func TestPluginOutputIsLoggedByLine(t *testing.T) {
	var buf bytes.Buffer
	w := &pluginOutput{log: slog.New(slog.NewTextHandler(&buf, nil)), plugin: "mail"}
	for _, p := range []string{"mail: could not ", "answer bob\n\n", "mail: imap: login failed\nmail: half"} {
		_, _ = w.Write([]byte(p))
	}
	got := buf.String()
	if strings.Count(got, "plugin output") != 2 ||
		!strings.Contains(got, `plugin=mail line="mail: could not answer bob"`) ||
		!strings.Contains(got, `line="mail: imap: login failed"`) {
		t.Fatalf("%s", got)
	}
	if strings.Contains(got, "half") {
		t.Fatal("an unfinished line was logged")
	}
}

// TestOnlyConfiguredPluginsStart: a plugin without a drivers section stays
// off, so a directory (or an image) can hold more plugins than one uses.
func TestOnlyConfiguredPluginsStart(t *testing.T) {
	bin := echoPlugin(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "phei-driver-echo"), bin)
	var logs syncBuffer
	h := New(&config.Config{PluginDir: dir, Drivers: map[string]any{"slack": map[string]any{}}}, slog.New(slog.NewTextHandler(&logs, nil)), nil)
	t.Cleanup(h.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.Get("echo"); ok {
		t.Fatal("an unconfigured plugin started")
	}
	if l := logs.String(); !strings.Contains(l, "plugin not started: the config has no section for it") || !strings.Contains(l, "plugin=echo") {
		t.Fatalf("log:\n%s", l)
	}
}
