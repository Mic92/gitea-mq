package github_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitcache"
	githubpkg "github.com/Mic92/gitea-mq/internal/github"
	"github.com/Mic92/gitea-mq/internal/github/ghfake"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

// The GitHub forge builds linear batches in its own clone. A local bare repo
// at <root>/org/app.git stands in for github.com; the API side is ghfake.
func TestForge_BuildLinearPushesBatchBranch(t *testing.T) {
	root := t.TempDir()
	origin, work := testutil.NewOriginRepo(t)
	testutil.Git(t, work, "checkout", "-q", "-b", "pr1")
	head := testutil.CommitFile(t, work, "a.txt", "a\n", "feat: a (#1)")
	testutil.Git(t, work, "push", "-q", "origin", "pr1")
	mirror := filepath.Join(root, "org", "app.git")
	testutil.Git(t, root, "clone", "-q", "--bare", origin, mirror)
	testutil.Git(t, mirror, "config", "uploadpack.allowFilter", "true")
	testutil.Git(t, mirror, "config", "uploadpack.allowAnySHA1InWant", "true")

	srv := ghfake.New()
	t.Cleanup(srv.Close)
	srv.AddRepo("org", "app")
	srv.AddInstallation(100, "org/app")
	f := githubpkg.NewForge(newTestApp(t, srv), "",
		githubpkg.WithGitCache(gitcache.New(t.TempDir())), githubpkg.WithGitURL(root))
	lb, ok := f.(forge.LinearBuilder)
	if !ok {
		t.Fatal("github forge does not build linear batches")
	}

	tip, steps, err := lb.BuildLinear(context.Background(), "org", "app", "main",
		[]forge.Pick{{Head: head, Number: 1, Title: "feat: a"}}, "gitea-mq/batch/1")
	if err != nil || len(steps) != 1 || steps[0] != (forge.MergeStep{}) {
		t.Fatalf("BuildLinear = %q, %+v, %v", tip, steps, err)
	}
	if got := testutil.Git(t, mirror, "rev-parse", "refs/heads/gitea-mq/batch/1"); got != tip {
		t.Fatalf("pushed branch = %s, want %s", got, tip)
	}
	if parents := strings.Fields(testutil.Git(t, mirror, "log", "-1", "--format=%P", tip)); len(parents) != 1 {
		t.Fatalf("tip parents = %v, want one", parents)
	}
	if msg := testutil.Git(t, mirror, "log", "-1", "--format=%s", tip); msg != "feat: a (#1)" {
		t.Fatalf("tip subject = %q", msg)
	}
}

func TestForge_BuildLinearWithoutCacheFails(t *testing.T) {
	_, f := newTestForge(t)
	_, _, err := f.(forge.LinearBuilder).BuildLinear(context.Background(), "org", "app", "main",
		[]forge.Pick{{Head: "sha1", Number: 1}}, "gitea-mq/batch/1")
	if err == nil || !strings.Contains(err.Error(), "git cache") {
		t.Fatalf("err = %v, want a missing git cache error", err)
	}
}
