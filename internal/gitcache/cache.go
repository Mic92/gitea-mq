// Package gitcache keeps one bare clone per repository, so that operations
// only fetch what is new. Clones have no worktree and load file contents on
// demand. Broken clones are recreated, unused ones are deleted after a while.
//
// Credentials are passed on the git command line and never written to disk.
package gitcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const cacheMarkerFile = ".last-used"

// DefaultCacheMaxAge is how long an unused cached repository is kept.
const DefaultCacheMaxAge = 30 * 24 * time.Hour

// Run executes a git command in a cached repository and returns its stdout.
type Run = func(args ...string) (string, error)

// Auth is the Authorization header for all requests below URL. Without a
// Credential no header is sent.
type Auth struct {
	URL        string
	Scheme     string
	Credential string
}

func (a Auth) flags() []string {
	if a.Credential == "" {
		return nil
	}
	return []string{"-c", fmt.Sprintf("http.%s.extraheader=Authorization: %s %s", a.URL, a.Scheme, a.Credential)}
}

func (a Auth) redact(s string) string {
	if a.Credential == "" {
		return s
	}
	return strings.ReplaceAll(s, a.Credential, "***")
}

// Cache holds one clone per repository under a base directory.
type Cache struct {
	baseDir string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// New returns a cache rooted at baseDir.
func New(baseDir string) *Cache {
	return &Cache{baseDir: baseDir, locks: make(map[string]*sync.Mutex)}
}

func (g *Cache) repoLock(key string) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, ok := g.locks[key]
	if !ok {
		l = &sync.Mutex{}
		g.locks[key] = l
	}
	return l
}

// repoPath contains a hash of the URL, since two servers can have a repo of the
// same name.
func (g *Cache) repoPath(url, owner, repo string) string {
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(g.baseDir, owner, fmt.Sprintf("%s-%x.git", repo, sum[:4]))
}

func runner(ctx context.Context, dir string, auth Auth) Run {
	return func(args ...string) (string, error) {
		// Background gc would outlive the repo lock and leave zombies behind
		// when gitea-mq runs as PID 1.
		gitArgs := slices.Concat(
			[]string{
				"-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false",
				// Set here because callers can override -c but not the environment.
				"-c", "author.name=gitea-mq", "-c", "author.email=gitea-mq@localhost",
			},
			auth.flags(),
			args,
		)
		cmd := exec.CommandContext(ctx, "git", gitArgs...)
		cmd.Dir = dir
		cmd.Env = append(
			os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_COMMITTER_NAME=gitea-mq", "GIT_COMMITTER_EMAIL=gitea-mq@localhost",
		)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return auth.redact(string(out)), fmt.Errorf("git %s: %w\n%s",
				auth.redact(strings.Join(args, " ")), err, auth.redact(stderr.String()))
		}
		return string(out), nil
	}
}

// WithRepo fetches refs (refspecs or SHAs) from url and calls fn to run git
// commands in the clone. The repo stays locked until fn returns.
func (g *Cache) WithRepo(ctx context.Context, url string, auth Auth, owner, repo string, refs []string, fn func(run Run) error) error {
	l := g.repoLock(owner + "/" + repo)
	l.Lock()
	defer l.Unlock()

	path := g.repoPath(url, owner, repo)
	run := runner(ctx, path, auth)
	if err := g.ensure(ctx, run, path, url, refs); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(path, cacheMarkerFile), nil, 0o644); err != nil {
		slog.Warn("git cache: write last-used marker", "path", path, "err", err)
	}

	if err := fn(run); err != nil {
		return err
	}
	if _, err := run("gc", "--auto", "--quiet"); err != nil {
		slog.Debug("git cache: gc --auto failed", "path", path, "err", err)
	}
	return nil
}

// ensure fetches refs. If that fails because the clone is broken, it recreates
// the clone and tries again.
func (g *Cache) ensure(ctx context.Context, run Run, path, url string, refs []string) error {
	err := fetch(run, path, url, refs)
	if err == nil || healthy(run, path) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err() // healthy fails on a cancelled context
	}
	slog.Warn("git cache corrupted, re-creating", "path", path, "err", err)
	if rmErr := os.RemoveAll(path); rmErr != nil {
		return fmt.Errorf("remove corrupted cache %s: %w", path, rmErr)
	}
	return fetch(run, path, url, refs)
}

func fetch(run Run, path, url string, refs []string) error {
	if _, err := os.Stat(filepath.Join(path, "HEAD")); err != nil {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return fmt.Errorf("create cache dir: %w", err)
		}
		// With a promisor remote, git downloads missing file contents on demand.
		for _, args := range [][]string{
			{"init", "--bare", "--quiet"},
			{"remote", "add", "origin", url},
			{"config", "remote.origin.promisor", "true"},
			{"config", "remote.origin.partialclonefilter", "blob:none"},
		} {
			if _, err := run(args...); err != nil {
				return fmt.Errorf("init cache: %w", err)
			}
		}
	}
	if _, err := run("remote", "set-url", "origin", url); err != nil {
		return fmt.Errorf("configure cache: %w", err)
	}
	args := append([]string{"fetch", "--quiet", "--force", "--prune", "--filter=blob:none", "origin"}, refs...)
	if _, err := run(args...); err != nil {
		return fmt.Errorf("fetch into cache: %w", err)
	}
	return nil
}

// healthy reports whether the clone is still readable.
func healthy(run Run, path string) bool {
	if _, err := os.Stat(filepath.Join(path, "HEAD")); err != nil {
		return false
	}
	out, err := run("for-each-ref", "--count=1", "--format=%(objectname)", "refs/heads")
	if err != nil {
		return false
	}
	if sha := strings.TrimSpace(out); sha != "" {
		if _, err := run("cat-file", "-e", sha+"^{commit}"); err != nil {
			return false
		}
	}
	return true
}

// CleanupStale deletes clones that were not used within maxAge, for example of
// repos that are no longer configured.
func (g *Cache) CleanupStale(maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge)
	dirs, err := filepath.Glob(filepath.Join(g.baseDir, "*", "*.git"))
	if err != nil {
		return
	}
	for _, dir := range dirs {
		info, err := os.Stat(filepath.Join(dir, cacheMarkerFile))
		if err != nil {
			if info, err = os.Stat(dir); err != nil {
				continue
			}
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		slog.Info("git cache: removing stale repository", "path", dir)
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("git cache: remove stale repository", "path", dir, "err", err)
		}
	}
}

// exitCode returns git's exit code, or -1 if err is not from a failed command.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// MergeCommit merges head into base and returns the merge commit, like
// git merge --no-ff. On a conflict sha is empty and conflictOut describes it.
func MergeCommit(run Run, base, head, msg string) (sha, conflictOut string, err error) {
	tree, conflictOut, err := mergeTree(run, base, head)
	if err != nil || tree == "" {
		return "", conflictOut, err
	}
	commit, err := run("commit-tree", tree, "-p", base, "-p", head, "-m", msg)
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(commit), "", nil
}

// mergeTree is MergeCommit without the commit: it returns the merged tree.
func mergeTree(run Run, base, head string) (tree, conflictOut string, err error) {
	out, err := run("merge-tree", "--write-tree", base, head)
	if err != nil {
		// merge-tree exits with 1 on conflicts and higher on errors.
		if exitCode(err) == 1 {
			return "", out, nil
		}
		return "", "", err
	}
	return strings.TrimSpace(out), "", nil
}

// PushRejection finds a rejected ref in the output of git push --porcelain:
// "!\t<from>:<to>\t<summary> (<reason>)". The summary is "[rejected]" or
// "[remote rejected]".
func PushRejection(out string) (summary, reason string, ok bool) {
	for line := range strings.Lines(out) {
		flag, rest, ok := strings.Cut(line, "\t")
		if !ok || flag != "!" {
			continue
		}
		_, result, ok := strings.Cut(rest, "\t")
		if !ok {
			continue
		}
		summary, reason, _ = strings.Cut(strings.TrimSpace(result), " (")
		return summary, strings.TrimSuffix(reason, ")"), true
	}
	return "", "", false
}
