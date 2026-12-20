package gitcache

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mic92/gitea-mq/internal/testutil"
)

func newTestCache(t *testing.T) *Cache {
	t.Helper()
	return New(t.TempDir())
}

// TestGitCache_IncrementalFetch verifies the clone persists across operations
// and later fetches pick up new commits without re-cloning.
func TestGitCache_IncrementalFetch(t *testing.T) {
	origin, work := testutil.NewOriginRepo(t)
	g := newTestCache(t)
	ctx := context.Background()
	refs := []string{"+refs/heads/main:refs/heads/main"}

	if err := g.WithRepo(ctx, origin, Auth{}, "o", "r", refs, func(run Run) error {
		_, err := run("rev-parse", "refs/heads/main")
		return err
	}); err != nil {
		t.Fatalf("first withRepo: %v", err)
	}

	sha2 := testutil.CommitFile(t, work, "g", "more\n", "second")
	testutil.Git(t, work, "push", "-q", "origin", "main")

	if err := g.WithRepo(ctx, origin, Auth{}, "o", "r", refs, func(run Run) error {
		out, err := run("rev-parse", "refs/heads/main")
		if err != nil {
			return err
		}
		if got := strings.TrimSpace(out); got != sha2 {
			t.Errorf("main = %s, want %s", got, sha2)
		}
		return nil
	}); err != nil {
		t.Fatalf("second withRepo: %v", err)
	}

	// A cancelled fetch, e.g. on shutdown, must not delete the clone.
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := g.WithRepo(ctx, origin, Auth{}, "o", "r", refs, func(Run) error { return nil }); err == nil {
		t.Fatal("cancelled fetch succeeded")
	}
	if _, err := os.Stat(filepath.Join(g.repoPath(origin, "o", "r"), "HEAD")); err != nil {
		t.Fatalf("clone was deleted: %v", err)
	}
}

// TestGitCache_CorruptionRecreates verifies a corrupted cache is rebuilt
// instead of failing the operation.
func TestGitCache_CorruptionRecreates(t *testing.T) {
	origin, _ := testutil.NewOriginRepo(t)
	g := newTestCache(t)
	ctx := context.Background()
	refs := []string{"+refs/heads/main:refs/heads/main"}

	if err := g.WithRepo(ctx, origin, Auth{}, "o", "r", refs, func(Run) error { return nil }); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	// Truncate every object file: refs still resolve but nothing is readable.
	path := g.repoPath(origin, "o", "r")
	err := filepath.Walk(filepath.Join(path, "objects"), func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		// Pack files are written read-only.
		if err := os.Chmod(p, 0o644); err != nil {
			return err
		}
		return os.Truncate(p, 0)
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := g.WithRepo(ctx, origin, Auth{}, "o", "r", refs, func(run Run) error {
		_, err := run("cat-file", "-e", "refs/heads/main^{commit}")
		return err
	}); err != nil {
		t.Fatalf("withRepo after corruption: %v", err)
	}
}

// TestGitCache_CleanupStale verifies unused cache repos are removed and
// recently used ones kept.
func TestGitCache_CleanupStale(t *testing.T) {
	origin, _ := testutil.NewOriginRepo(t)
	g := newTestCache(t)
	ctx := context.Background()
	refs := []string{"+refs/heads/main:refs/heads/main"}

	if err := g.WithRepo(ctx, origin, Auth{}, "o", "fresh", refs, func(Run) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := g.WithRepo(ctx, origin, Auth{}, "o", "stale", refs, func(Run) error { return nil }); err != nil {
		t.Fatal(err)
	}
	stalePath := g.repoPath(origin, "o", "stale")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(stalePath, cacheMarkerFile), old, old); err != nil {
		t.Fatal(err)
	}

	g.CleanupStale(24 * time.Hour)

	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Errorf("stale cache still present: %v", err)
	}
	if _, err := os.Stat(g.repoPath(origin, "o", "fresh")); err != nil {
		t.Errorf("fresh cache removed: %v", err)
	}
}

// TestMergeCommit exercises the in-memory merge: clean merge produces a
// two-parent commit, conflicting branches report a conflict.
func TestMergeCommit(t *testing.T) {
	origin, work := testutil.NewOriginRepo(t)

	branchHead := func(branch, file, content string) string {
		testutil.Git(t, work, "checkout", "-q", "-b", branch, "main")
		sha := testutil.CommitFile(t, work, file, content, branch)
		testutil.Git(t, work, "push", "-q", "origin", branch)
		testutil.Git(t, work, "checkout", "-q", "main")
		return sha
	}
	clean := branchHead("clean", "other", "x\n")
	conflict := branchHead("conflict", "f", "theirs\n")
	// Advance main so "conflict" collides on file f.
	testutil.CommitFile(t, work, "f", "ours\n", "main edit")
	testutil.Git(t, work, "push", "-q", "origin", "main")

	g := newTestCache(t)
	refs := []string{"+refs/heads/main:refs/heads/main", clean, conflict}
	err := g.WithRepo(context.Background(), origin, Auth{}, "o", "r", refs, func(run Run) error {
		sha, _, err := MergeCommit(run, "refs/heads/main", clean, "merge clean")
		if err != nil || sha == "" {
			t.Fatalf("clean merge: sha=%q err=%v", sha, err)
		}
		if parents, _ := run("rev-list", "--parents", "-1", sha); len(strings.Fields(parents)) != 3 {
			t.Errorf("expected 2-parent merge commit, got %q", parents)
		}

		sha, out, err := MergeCommit(run, "refs/heads/main", conflict, "merge conflict")
		if err != nil {
			t.Fatalf("conflict merge errored: %v", err)
		}
		if sha != "" || !strings.Contains(out, "f") {
			t.Errorf("expected conflict on f, got sha=%q out=%q", sha, out)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
