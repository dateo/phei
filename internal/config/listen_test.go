package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestListenDefaults: phei listens on every interface by default, and its
// public URL then names this host; --listen moves a public URL the config
// didn't set, and only that.
func TestListenDefaults(t *testing.T) {
	host, _ := os.Hostname()
	load := func(yaml string) *Config {
		t.Helper()
		p := filepath.Join(t.TempDir(), "phei.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := load("users: [{id: a}]\n")
	if c.Listen != ":7777" || c.PublicURL != "http://"+host+":7777" {
		t.Fatalf("defaults: %q %q", c.Listen, c.PublicURL)
	}
	c.SetListen("127.0.0.1:9000")
	if c.PublicURL != "http://127.0.0.1:9000" {
		t.Fatalf("after --listen: %q", c.PublicURL)
	}
	c.SetListen("[::]:9001")
	if c.PublicURL != "http://"+host+":9001" {
		t.Fatalf("after --listen [::]: %q", c.PublicURL)
	}
	c = load("listen: 0.0.0.0:8080\npublic_url: https://phei.example.org/\nusers: [{id: a}]\n")
	c.SetListen(":9000")
	if c.PublicURL != "https://phei.example.org" {
		t.Fatalf("a configured public URL moved: %q", c.PublicURL)
	}

	for addr, want := range map[string]bool{
		"127.0.0.1:7777": true, "localhost:7777": true, "[::1]:7777": true,
		":7777": false, "0.0.0.0:7777": false, "192.168.1.5:7777": false, "phei.example.org:7777": false, "nonsense": false,
	} {
		if got := LoopbackOnly(addr); got != want {
			t.Errorf("LoopbackOnly(%q) = %v", addr, got)
		}
	}

	// A config `phei token` writes listens everywhere too.
	p := filepath.Join(t.TempDir(), "phei.yaml")
	if err := os.WriteFile(p, []byte(newConfig("a", "abc")), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := Load(p); err != nil || c.Listen != ":7777" || c.PublicURL != "http://"+host+":7777" {
		t.Fatalf("new config: %+v %v", c, err)
	}
}
