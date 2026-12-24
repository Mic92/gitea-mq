// Package gitcache is a persistent per-repository git cache shared by the
// forges. One bare, blobless clone per repo, fetched incrementally instead of
// re-cloned per operation. Merges happen in-memory (merge-tree/commit-tree),
// so no worktree is ever created.
//
// Every git command runs through one runner that injects the forge's
// credentials as an http.<url>.extraHeader -c option, so pushes, fetches and
// lazy promisor blob fetches are all authenticated and the token never hits
// disk.
//
// The cache is disposable: corrupted clones are deleted and rebuilt, and a
// .last-used marker drives age-based cleanup of repos removed from config.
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

// Run executes one git command inside a cached repository and returns its
// stdout.
type Run = func(args ...string) (string, error)

// Auth is the HTTP header git sends to every URL under Prefix. Secret is
// redacted from all git output, as is the header's value.
type Auth struct {
	Prefix string
	Header string
	Secret string
}

func (a *Auth) flags() []string {
	if a == nil || a.Header == "" {
		return nil
	}
	return []string{"-c", "http." + a.Prefix + ".extraheader=" + a.Header}
}

func (a *Auth) redact(s string) string {
	if a == nil {
		return s
	}
	if _, value, ok := strings.Cut(a.Header, ": "); ok && value != "" {
		s = strings.ReplaceAll(s, value, "***")
	}
	if a.Secret != "" {
		s = strings.ReplaceAll(s, a.Secret, "***")
	}
	return s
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

// repoPath includes a URL hash so same-named repos on different servers don't collide.
func (g *Cache) repoPath(url, owner, repo string) string {
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(g.baseDir, owner, fmt.Sprintf("%s-%x.git", repo, sum[:4]))
}

func runner(ctx context.Context, dir string, auth *Auth) Run {
	return func(args ...string) (string, error) {
		// Keep gc/maintenance in the foreground so PID 1 does not accumulate
		// zombies and housekeeping stays inside the per-repo lock.
		gitArgs := slices.Concat(
			[]string{"-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false"},
			auth.flags(),
			args,
		)
		cmd := exec.CommandContext(ctx, "git", gitArgs...)
		cmd.Dir = dir
		cmd.Env = append(
			os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=gitea-mq", "GIT_AUTHOR_EMAIL=gitea-mq@localhost",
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

// WithRepo fetches refs (branch refspecs or SHAs) into the cached clone of url
// and runs fn with a runner bound to it. The per-repo lock is held for the
// whole operation so gc or a corruption re-clone can't remove objects under fn.
func (g *Cache) WithRepo(ctx context.Context, url string, auth *Auth, owner, repo string, refs []string, fn func(run Run) error) error {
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

// ensure fetches refs, rebuilding the clone if it is corrupted. A healthy
// clone means the failure was transient (network, auth) and is surfaced.
func (g *Cache) ensure(ctx context.Context, run Run, path, url string, refs []string) error {
	err := fetch(run, path, url, refs)
	if err == nil || healthy(run, path) {
		return err
	}
	slog.Warn("git cache corrupted, re-creating", "path", path, "err", err)
	if rmErr := os.RemoveAll(path); rmErr != nil {
		return fmt.Errorf("remove corrupted cache %s: %w", path, rmErr)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fetch(run, path, url, refs)
}

func fetch(run Run, path, url string, refs []string) error {
	if _, err := os.Stat(filepath.Join(path, "HEAD")); err != nil {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return fmt.Errorf("create cache dir: %w", err)
		}
		// Promisor remote lets git backfill blobs lazily whenever a later
		// command (merge-tree, cat-file, ...) needs file contents.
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
	// Keep the remote URL current in case the base URL changed.
	if _, err := run("remote", "set-url", "origin", url); err != nil {
		return fmt.Errorf("configure cache: %w", err)
	}
	args := append([]string{"fetch", "--quiet", "--force", "--prune", "--filter=blob:none", "origin"}, refs...)
	if _, err := run(args...); err != nil {
		return fmt.Errorf("fetch into cache: %w", err)
	}
	return nil
}

// healthy is a cheap corruption check used only after a fetch failure.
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

// CleanupStale removes cached repos not used within maxAge; this is how
// caches of repos removed from the configuration go away. Call at startup.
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

// ExitCode extracts the git process exit code from a runner error, or -1.
func ExitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// MergeCommit merges head into base in-memory (merge-tree + commit-tree) and
// returns the merge commit SHA; a conflict returns an empty SHA plus
// merge-tree's report. A merge commit is created even when fast-forward would
// be possible, so CI always sees the combined result (like merge --no-ff).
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

// mergeTree writes the three-way merge of base and head (merge base found by
// git) and returns its tree, or "" plus merge-tree's report on a conflict.
func mergeTree(run Run, base, head string) (tree, conflictOut string, err error) {
	out, err := run("merge-tree", "--write-tree", base, head)
	if err != nil {
		// merge-tree exits 1 on content conflicts and >1 on real errors.
		if ExitCode(err) == 1 {
			return "", out, nil
		}
		return "", "", err
	}
	return strings.TrimSpace(out), "", nil
}

// PushRejection parses `git push --porcelain` output for a rejected ref
// ("!\t<from>:<to>\t<summary> (<reason>)") and returns its summary, e.g.
// "[remote rejected]" or "[rejected]", and reason.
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
