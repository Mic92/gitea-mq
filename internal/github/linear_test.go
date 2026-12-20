package github_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitcache"
	githubpkg "github.com/Mic92/gitea-mq/internal/github"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

// A directory of bare repositories stands in for github.com.
func TestForge_BuildLinear(t *testing.T) {
	origin, work := testutil.NewOriginRepo(t)
	testutil.Git(t, work, "checkout", "-q", "-b", "pr")
	head := testutil.CommitFile(t, work, "a", "a", "feat: a")
	testutil.Git(t, work, "push", "-q", "origin", "pr")
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "org"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(origin, filepath.Join(root, "org", "app.git")); err != nil {
		t.Fatal(err)
	}

	srv, _ := newTestForge(t)
	f := githubpkg.NewForge(newTestApp(t, srv), root, gitcache.New(t.TempDir()))
	tip, _, err := f.(forge.LinearBuilder).BuildLinear(context.Background(), "org", "app", "main",
		[]forge.Pick{{Head: head, Number: 1}}, "gitea-mq/batch/1")
	if err != nil {
		t.Fatal(err)
	}
	if got := testutil.Git(t, origin, "rev-parse", "gitea-mq/batch/1"); got != tip {
		t.Fatalf("pushed %s, want %s", got, tip)
	}
}
