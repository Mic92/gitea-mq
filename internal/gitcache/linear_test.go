package gitcache

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

// commitAs commits content to name in work as author at date.
func commitAs(t *testing.T, work, name, content, msg, author, date string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, work, "add", ".")
	cmd := exec.Command("git", "commit", "-q", "--cleanup=verbatim", "-m", msg)
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+author, "GIT_AUTHOR_EMAIL="+author+"@example.com", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=c", "GIT_COMMITTER_EMAIL=c@c")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	return testutil.Git(t, work, "rev-parse", "HEAD")
}

// branchFromMain creates branch off main's current tip, runs fn on it, pushes
// it and returns its head.
func branchFromMain(t *testing.T, work, branch string, fn func() string) string {
	t.Helper()
	testutil.Git(t, work, "checkout", "-q", "-b", branch, "main")
	sha := fn()
	testutil.Git(t, work, "push", "-q", "origin", branch)
	testutil.Git(t, work, "checkout", "-q", "main")
	return sha
}

type linearRepo struct {
	origin, work string
	a, b, c      string // one-commit PRs: a.txt, b.txt, and c edits f (conflicts with main)
}

// newLinearRepo branches three PRs off main, then advances main so the
// replays are not trivial fast-forwards.
func newLinearRepo(t *testing.T) linearRepo {
	t.Helper()
	origin, work := testutil.NewOriginRepo(t)
	r := linearRepo{origin: origin, work: work}
	r.a = branchFromMain(t, work, "a", func() string {
		return commitAs(t, work, "a.txt", "a\n", "feat(a): add a\n\nBody line one.\n\nCloses #1\n", "alice", "1700000000 +0530")
	})
	r.b = branchFromMain(t, work, "b", func() string {
		return commitAs(t, work, "b.txt", "b\n", "fix(b): add b (#2)\n", "bob", "1700000100 -0800")
	})
	r.c = branchFromMain(t, work, "c", func() string {
		return commitAs(t, work, "f", "theirs\n", "feat(c): rewrite f\n", "carol", "1700000200 +0000")
	})
	testutil.CommitFile(t, work, "f", "ours\n", "main moves on")
	testutil.Git(t, work, "push", "-q", "origin", "main")
	return r
}

func withCache(t *testing.T, origin string, refs []string, fn func(run Run)) {
	t.Helper()
	err := New(t.TempDir()).WithRepo(context.Background(), origin, nil, "o", "r",
		append([]string{"+refs/heads/main:refs/heads/main"}, refs...), func(run Run) error {
			fn(run)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
}

func field(t *testing.T, run Run, format, rev string) string {
	t.Helper()
	out, err := run("log", "-1", "--format="+format, rev)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuildLinear_OneCommitPerPRWithAuthorAndMessage(t *testing.T) {
	r := newLinearRepo(t)
	withCache(t, r.origin, nil, func(run Run) {
		tip, steps := BuildLinear(run, "refs/heads/main", []forge.Pick{
			{Head: r.a, Number: 1, Title: "feat(a): add a"},
			{Head: r.b, Number: 2, Title: "fix(b): add b"},
		})
		for i, s := range steps {
			if s.Conflict || s.Err != nil {
				t.Fatalf("step %d = %+v", i, s)
			}
		}
		main := strings.TrimSpace(field(t, run, "%H", "refs/heads/main"))
		// tip = b' <- a' <- main, each with exactly one parent.
		chain, _ := run("rev-list", "--parents", main+".."+tip)
		lines := strings.Split(strings.TrimSpace(chain), "\n")
		if len(lines) != 2 {
			t.Fatalf("commits on top of main = %q, want 2", lines)
		}
		for _, l := range lines {
			if len(strings.Fields(l)) != 2 {
				t.Fatalf("commit %q is not single-parent", l)
			}
		}
		aPrime := strings.TrimSpace(field(t, run, "%H", tip+"^"))
		if parent := strings.TrimSpace(field(t, run, "%P", aPrime)); parent != main {
			t.Fatalf("a' parent = %s, want main %s", parent, main)
		}
		for _, c := range []struct{ orig, replay string }{{r.a, aPrime}, {r.b, tip}} {
			for _, f := range []string{"%an <%ae>", "%ad", "%B"} {
				if want, got := field(t, run, f+"%x00", c.orig), field(t, run, f+"%x00", c.replay); got != want {
					t.Fatalf("%s of %s = %q, want %q", f, c.replay, got, want)
				}
			}
			if got := field(t, run, "%ai", c.replay); got != field(t, run, "%ai", c.orig) {
				t.Fatalf("author date/zone changed: %q", got)
			}
			if got := strings.TrimSpace(field(t, run, "%cn <%ce>", c.replay)); got != Committer {
				t.Fatalf("committer = %q, want %q", got, Committer)
			}
		}
		files, _ := run("ls-tree", "--name-only", tip)
		if got := strings.Fields(files); strings.Join(got, ",") != "a.txt,b.txt,f" {
			t.Fatalf("tip files = %v", got)
		}
		if f, _ := run("cat-file", "-p", tip+":f"); f != "ours\n" {
			t.Fatalf("main's own change lost: f = %q", f)
		}
	})
}

// The linear tip carries exactly the tree the merge build would have tested.
func TestBuildLinear_SameTreeAsMergeBuild(t *testing.T) {
	r := newLinearRepo(t)
	withCache(t, r.origin, []string{r.a, r.b}, func(run Run) {
		tip, _ := BuildLinear(run, "refs/heads/main", []forge.Pick{{Head: r.a, Number: 1}, {Head: r.b, Number: 2}})
		m1, _, err := MergeCommit(run, "refs/heads/main", r.a, "m1")
		if err != nil {
			t.Fatal(err)
		}
		m2, _, err := MergeCommit(run, m1, r.b, "m2")
		if err != nil {
			t.Fatal(err)
		}
		if lt, mt := field(t, run, "%T", tip), field(t, run, "%T", m2); lt != mt {
			t.Fatalf("linear tree %s != merge tree %s", lt, mt)
		}
	})
}

func TestBuildLinear_ConflictSkipsOnlyThatPR(t *testing.T) {
	r := newLinearRepo(t)
	withCache(t, r.origin, nil, func(run Run) {
		tip, steps := BuildLinear(run, "refs/heads/main", []forge.Pick{
			{Head: r.a, Number: 1}, {Head: r.c, Number: 3}, {Head: r.b, Number: 2},
		})
		if steps[0].Conflict || !steps[1].Conflict || steps[1].Err != nil || steps[2].Conflict {
			t.Fatalf("steps = %+v", steps)
		}
		if got := strings.TrimSpace(field(t, run, "%s", tip)); got != "fix(b): add b (#2)" {
			t.Fatalf("tip subject = %q", got)
		}
		if got := strings.TrimSpace(field(t, run, "%s", tip+"^")); got != "feat(a): add a" {
			t.Fatalf("tip^ subject = %q, want a's (c skipped)", got)
		}
	})
}

// A PR with several commits and a merge of main lands as one commit, like
// GitHub's squash merge.
func TestBuildLinear_SquashesMultiCommitPR(t *testing.T) {
	r := newLinearRepo(t)
	head := branchFromMain(t, r.work, "multi", func() string {
		commitAs(t, r.work, "m1.txt", "1\n", "feat(m): part one\n", "dave", "1700000300 +0100")
		testutil.Git(t, r.work, "checkout", "-q", "main")
		testutil.CommitFile(t, r.work, "f", "ours\nmore\n", "main again")
		testutil.Git(t, r.work, "push", "-q", "origin", "main")
		testutil.Git(t, r.work, "checkout", "-q", "multi")
		testutil.Git(t, r.work, "merge", "-q", "--no-edit", "main")
		return commitAs(t, r.work, "m2.txt", "2\n", "feat(m): part two\n", "erin", "1700000400 +0100")
	})
	withCache(t, r.origin, nil, func(run Run) {
		tip, steps := BuildLinear(run, "refs/heads/main", []forge.Pick{{Head: head, Number: 7, Title: "feat(m): multi"}})
		if steps[0].Conflict || steps[0].Err != nil {
			t.Fatalf("step = %+v", steps[0])
		}
		if parents := strings.Fields(field(t, run, "%P", tip)); len(parents) != 1 {
			t.Fatalf("squash has parents %v", parents)
		}
		if got, want := field(t, run, "%B", tip), "feat(m): multi (#7)\n\n* feat(m): part one\n* feat(m): part two\n"; got != want+"\n" && got != want {
			t.Fatalf("message = %q, want %q", got, want)
		}
		if got := strings.TrimSpace(field(t, run, "%an", tip)); got != "dave" {
			t.Fatalf("author = %q, want the first commit's", got)
		}
		if lt, ht := field(t, run, "%T", tip), field(t, run, "%T", head); lt != ht {
			t.Fatalf("squash tree %s != head tree %s", lt, ht)
		}
	})
}

func TestBuildLinear_HeadAlreadyOnTargetFails(t *testing.T) {
	r := newLinearRepo(t)
	main := testutil.Git(t, r.work, "rev-parse", "main~1")
	withCache(t, r.origin, nil, func(run Run) {
		tip, steps := BuildLinear(run, "refs/heads/main", []forge.Pick{{Head: main, Number: 9}})
		if tip != "" || steps[0].Err == nil || !strings.Contains(steps[0].Err.Error(), "already") {
			t.Fatalf("tip=%q steps=%+v", tip, steps)
		}
	})
}

// hook installs an executable server-side hook script in a bare repo.
func hook(t *testing.T, origin, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(origin, "hooks", name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func pushCount(t *testing.T, origin string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(origin, "pushes"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// The batch branch is pushed exactly once, at the final tip, so CI starts
// one run instead of one per member.
func TestBuildLinearBranch_PushesOnceAtTip(t *testing.T) {
	r := newLinearRepo(t)
	hook(t, r.origin, "post-receive", `cat >> "$GIT_DIR/pushes"`+"\n")
	// A leftover branch from an earlier build is replaced, not fast-forwarded.
	testutil.Git(t, r.work, "push", "-q", "origin", "c:refs/heads/mq/batch/1")
	before := pushCount(t, r.origin)

	tip, steps, err := New(t.TempDir()).BuildLinearBranch(context.Background(), r.origin, nil, "o", "r", "main",
		[]forge.Pick{{Head: r.a, Number: 1}, {Head: r.b, Number: 2}}, "mq/batch/1")
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || steps[0] != (forge.MergeStep{}) || steps[1] != (forge.MergeStep{}) {
		t.Fatalf("steps = %+v", steps)
	}
	if got := testutil.Git(t, r.origin, "rev-parse", "refs/heads/mq/batch/1"); got != tip {
		t.Fatalf("batch branch = %s, want tip %s", got, tip)
	}
	if n := pushCount(t, r.origin) - before; n != 1 {
		t.Fatalf("pushes = %d, want 1", n)
	}
}

func TestBuildLinearBranch_RefusedPushIsPushDenied(t *testing.T) {
	r := newLinearRepo(t)
	hook(t, r.origin, "pre-receive", "echo 'refusing to allow a GitHub App to create or update workflow' >&2\nexit 1\n")

	_, _, err := New(t.TempDir()).BuildLinearBranch(context.Background(), r.origin, nil, "o", "r", "main",
		[]forge.Pick{{Head: r.a, Number: 1}}, "mq/batch/1")
	var denied *forge.PushDeniedError
	if !errors.As(err, &denied) || denied.Branch != "mq/batch/1" {
		t.Fatalf("err = %v, want *forge.PushDeniedError", err)
	}
}

func TestBuildLinearBranch_NothingAppliedPushesNothing(t *testing.T) {
	r := newLinearRepo(t)
	hook(t, r.origin, "post-receive", `cat >> "$GIT_DIR/pushes"`+"\n")
	before := pushCount(t, r.origin)

	tip, steps, err := New(t.TempDir()).BuildLinearBranch(context.Background(), r.origin, nil, "o", "r", "main",
		[]forge.Pick{{Head: r.c, Number: 3}}, "mq/batch/1")
	if err != nil || tip != "" || !steps[0].Conflict {
		t.Fatalf("tip=%q steps=%+v err=%v", tip, steps, err)
	}
	if n := pushCount(t, r.origin) - before; n != 0 {
		t.Fatalf("pushes = %d, want 0", n)
	}
}
