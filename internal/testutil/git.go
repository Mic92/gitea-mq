package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Git runs git in dir and fails the test on errors.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// NewOriginRepo creates a bare repo with one commit on main and a worktree that
// can push to it, and returns both paths.
func NewOriginRepo(t *testing.T) (string, string) {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin.git")
	Git(t, t.TempDir(), "init", "--bare", "-b", "main", origin)
	// Needed to fetch without file contents (--filter=blob:none).
	Git(t, origin, "config", "uploadpack.allowFilter", "true")
	work := t.TempDir()
	Git(t, work, "init", "-q", "-b", "main")
	Git(t, work, "remote", "add", "origin", origin)
	CommitFile(t, work, "f", "base\n", "base")
	Git(t, work, "push", "-q", "origin", "main")
	return origin, work
}

// CommitFile commits a file in work and returns the commit SHA.
func CommitFile(t *testing.T, work, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	Git(t, work, "add", ".")
	Git(t, work, "commit", "-q", "-m", msg)
	return Git(t, work, "rev-parse", "HEAD")
}
