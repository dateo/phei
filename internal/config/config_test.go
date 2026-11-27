package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSameAddress(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"Alice@Example.com", "alice@example.com", true},
		{"+49 151 2345-678", "491512345678", true},
		{"+49 (0151) 2345678", "4901512345678", true},
		{"+491512345678", "+491512345679", false},
		{"alice", "ALICE", true},
		{"U123", "u123", true},
		{"12345", "+12345", false}, // too short to be a phone number
		{"user-1234567", "1234567", false},
	} {
		if got := SameAddress(c.a, c.b); got != c.want {
			t.Errorf("SameAddress(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestPluginPathsAreRelativeToTheConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "phei.yaml")
	key := "RWRL6dZ10zdcMU5CwhN5460H2b3JKY9+oHa3TmYHc0iGlY2/UZWPrxOi"
	yaml := "plugin_dir: plugins\nplugin_exec_dir: run/plugins\nplugin_keys:\n  - keys/phei.pub\n  - /etc/phei/other.pub\n  - " + key + "\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "keys/phei.pub"), "/etc/phei/other.pub", key}
	if c.PluginExecDir != filepath.Join(dir, "run/plugins") || strings.Join(c.PluginKeys, " ") != strings.Join(want, " ") {
		t.Fatalf("%q %q", c.PluginExecDir, c.PluginKeys)
	}
}
