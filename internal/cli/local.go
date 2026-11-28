package cli

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// hostLoad is the 1-minute load average and the available memory in MB,
// where the system tells them (Linux); zero otherwise.
func hostLoad() (load1 float64, memFreeMB int64) {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if rest, ok := strings.CutPrefix(sc.Text(), "MemAvailable:"); ok {
				kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
				memFreeMB = kb / 1024
				break
			}
		}
	}
	return load1, memFreeMB
}

// gitInfo is where dir lies in git: the checkout's root, the repository
// (its origin, else the root), and whether the checkout is a worktree.
func gitInfo(dir string) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	root := git("rev-parse", "--show-toplevel")
	if root == "" {
		return nil
	}
	repo := git("config", "--get", "remote.origin.url")
	if repo == "" {
		repo = root
	}
	gitDir, common := git("rev-parse", "--absolute-git-dir"), git("rev-parse", "--path-format=absolute", "--git-common-dir")
	return map[string]any{
		"git_root": root,
		"repo":     repo,
		"worktree": gitDir != "" && common != "" && filepath.Clean(gitDir) != filepath.Clean(common),
	}
}
