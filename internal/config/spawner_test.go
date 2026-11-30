package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSpawnerReadsItsTokenFromTheEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.yaml")
	yaml := "spawner:\n  url: http://session-broker:8790/hook/spawn\n  token_env: TEST_SPAWN_TOKEN\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SPAWN_TOKEN", "s3cret")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Spawner == nil || c.Spawner.URL != "http://session-broker:8790/hook/spawn" || c.Spawner.Token != "s3cret" {
		t.Fatalf("spawner: %+v", c.Spawner)
	}
}

func TestSpawnerNeedsAURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.yaml")
	if err := os.WriteFile(path, []byte("spawner:\n  token_env: X\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a spawner without url loaded")
	}
}
