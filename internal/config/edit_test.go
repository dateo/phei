package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddTokenHashCreates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.yaml")
	if _, err := AddTokenHash(path, "", "aa"); err == nil {
		t.Fatal("a new file without a user name")
	}
	edit, err := AddTokenHash(path, "alice", "aa")
	if err != nil || !edit.Created || !edit.NewUser {
		t.Fatalf("%+v %v", edit, err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v: the file holds the secret", st.Mode().Perm())
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Secret == "" || c.StateFile != filepath.Join(filepath.Dir(path), "phei.db") || c.User("alice") == nil || c.User("alice").TokenSHA256[0] != "aa" {
		t.Fatalf("new config: %+v", c)
	}
}

func TestAddTokenHashEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phei.yaml")
	orig := `# my phei
listen: 127.0.0.1:7777  # local only
users:
  - id: alice
    name: Alice
    token_sha256: [aa]   # laptop
    routes:
      - driver: inbox
`
	_ = os.WriteFile(path, []byte(orig), 0o640)

	// The only user is the default.
	if edit, err := AddTokenHash(path, "", "bb"); err != nil || edit.User != "alice" || edit.NewUser {
		t.Fatalf("%+v %v", edit, err)
	}
	if edit, err := AddTokenHash(path, "bob", "cc"); err != nil || !edit.NewUser {
		t.Fatalf("%+v %v", edit, err)
	}
	if _, err := AddTokenHash(path, "", "dd"); err == nil || !strings.Contains(err.Error(), "several users") {
		t.Fatalf("ambiguous user: %v", err)
	}
	raw, _ := os.ReadFile(path)
	for _, keep := range []string{"# my phei", "# local only", "# laptop", "name: Alice"} {
		if !strings.Contains(string(raw), keep) {
			t.Fatalf("lost %q:\n%s", keep, raw)
		}
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode changed to %v", st.Mode().Perm())
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.User("alice").TokenSHA256; len(got) != 2 || got[1] != "bb" {
		t.Fatalf("alice: %v\n%s", got, raw)
	}
	if b := c.User("bob"); b == nil || b.TokenSHA256[0] != "cc" || b.Routes[0].Driver != "inbox" {
		t.Fatalf("bob: %+v\n%s", b, raw)
	}
}
