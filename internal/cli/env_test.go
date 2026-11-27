package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(path, []byte("# mine\nOTHER=1\nexport PHEI_TOKEN=old\n"), 0o644)
	replaced, err := updateEnv(path, map[string]string{envToken: "phei_new", envURL: "http://x"})
	if err != nil || !replaced {
		t.Fatalf("%v %v", replaced, err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "# mine\nOTHER=1\nPHEI_TOKEN=phei_new\nPHEI_URL=http://x\n" {
		t.Fatalf("%q", raw)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if readEnv(path, envToken) != "phei_new" || readEnv(path, "NOPE") != "" {
		t.Fatal("readEnv")
	}

	fresh := filepath.Join(t.TempDir(), ".env")
	if replaced, err := updateEnv(fresh, map[string]string{envToken: "a"}); err != nil || replaced {
		t.Fatalf("%v %v", replaced, err)
	}
	if raw, _ := os.ReadFile(fresh); string(raw) != "PHEI_TOKEN=a\n" {
		t.Fatalf("%q", raw)
	}
}

func TestIgnoreInGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if did, err := ignoreInGit(env); err != nil || did != "" {
		t.Fatalf("outside a repository: %q %v", did, err)
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/bin"), 0o644)
	did, err := ignoreInGit(env)
	if err != nil || !strings.Contains(did, "added /.env") {
		t.Fatalf("%q %v", did, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, ".gitignore")); string(raw) != "/bin\n/.env\n" {
		t.Fatalf("%q", raw)
	}
	if did, _ := ignoreInGit(env); did != "" {
		t.Fatalf("added twice: %q", did)
	}
}
