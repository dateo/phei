package plugins

import (
	"bytes"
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
