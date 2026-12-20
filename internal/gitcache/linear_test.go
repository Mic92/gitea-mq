package gitcache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

func TestBuildLinear(t *testing.T) {
	origin, work := testutil.NewOriginRepo(t)
	git := func(args ...string) string { return testutil.Git(t, work, args...) }
	commit := func(file, msg string) string { return testutil.CommitFile(t, work, file, msg, msg) }

	git("checkout", "-q", "-b", "one")
	commit("one", "feat: one\n\nBody.")
	git("commit", "-q", "--amend", "--no-edit", "--author=Alice <alice@example.com>")
	one := git("rev-parse", "HEAD")
	git("checkout", "-q", "-b", "conflict", "main")
	conflict := commit("f", "theirs")
	git("checkout", "-q", "-b", "many", "main")
	commit("many1", "part one")
	git("checkout", "-q", "main")
	landed := commit("f", "ours")
	git("checkout", "-q", "many")
	git("merge", "-q", "--no-edit", "main")
	many := commit("many2", "part two")
	git("push", "-q", "origin", "--all")

	build := func() (string, []forge.MergeStep, error) {
		return New(t.TempDir()).BuildLinear(context.Background(), origin, Auth{}, "o", "r", "main", []forge.Pick{
			{Head: one, Number: 1, Title: "unused"},
			{Head: conflict, Number: 2},
			{Head: landed, Number: 3},
			{Head: many, Number: 4, Title: "feat: many"},
		}, "mq/batch/1")
	}
	_, steps, err := build()
	if err != nil {
		t.Fatal(err)
	}
	if steps[0] != (forge.MergeStep{}) || !steps[1].Conflict || steps[2].Err == nil || steps[3] != (forge.MergeStep{}) {
		t.Fatalf("steps = %+v", steps)
	}
	got := testutil.Git(t, origin, "log", "--reverse", "--format=%an <%ae>|%cn|%B", "main..mq/batch/1")
	want := `Alice <alice@example.com>|gitea-mq|feat: one

Body.

t <t@t>|gitea-mq|feat: many (#4)

* part one
* part two`
	if got != want {
		t.Fatalf("log = %s\nwant %s", got, want)
	}
	if n := testutil.Git(t, origin, "rev-list", "--count", "--merges", "main..mq/batch/1"); n != "0" {
		t.Fatalf("%s merge commits in a linear batch", n)
	}
	if files := testutil.Git(t, origin, "ls-tree", "--name-only", "mq/batch/1"); files != "f\nmany1\nmany2\none" {
		t.Fatalf("files = %q", files)
	}

	testutil.Git(t, origin, "branch", "-D", "mq/batch/1")
	hook := filepath.Join(origin, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var denied *forge.PushDeniedError
	if _, _, err := build(); !errors.As(err, &denied) {
		t.Fatalf("refused push: err = %v, want *forge.PushDeniedError", err)
	}
}
