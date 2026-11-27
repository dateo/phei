package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The .env file phei token writes and phei tui reads: KEY=VALUE lines, as
// direnv, docker compose and most shells' `set -a; . .env` take them.
const (
	envToken = "PHEI_TOKEN"
	envURL   = "PHEI_URL"
)

// updateEnv sets keys in the env file at path, keeping its other lines, and
// reports whether an existing value of PHEI_TOKEN was replaced.
func updateEnv(path string, set map[string]string) (replaced bool, err error) {
	var lines []string
	if raw, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	done := map[string]bool{}
	for i, l := range lines {
		key, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(l), "export "), "=")
		key = strings.TrimSpace(key)
		if v, want := set[key]; ok && want {
			if key == envToken && !done[key] {
				replaced = true
			}
			lines[i] = key + "=" + v
			done[key] = true
		}
	}
	for _, key := range []string{envToken, envURL} {
		if v, want := set[key]; want && !done[key] {
			lines = append(lines, key+"="+v)
		}
	}
	if len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return false, err
	}
	return replaced, os.Chmod(path, 0o600)
}

// readEnv returns the value of key in the env file at path, or "".
func readEnv(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimPrefix(strings.TrimSpace(sc.Text()), "export ")
		k, v, ok := strings.Cut(l, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// ignoreInGit makes sure git ignores the file at path when its directory is
// in a repository, adding it to the .gitignore there if needed. It returns
// what it did, for the user; "" when nothing was needed.
func ignoreInGit(path string) (string, error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if _, err := exec.LookPath("git"); err != nil {
		return "", nil
	}
	err := exec.Command("git", "-C", dir, "check-ignore", "-q", "--", name).Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return "", nil // already ignored
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		// in a repository, not ignored
	default:
		return "", nil // not a repository
	}
	gi := filepath.Join(dir, ".gitignore")
	raw, err := os.ReadFile(gi)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	text := string(raw)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if err := os.WriteFile(gi, []byte(text+"/"+name+"\n"), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("added /%s to %s", name, gi), nil
}
