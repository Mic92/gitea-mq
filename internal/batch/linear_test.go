package batch_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/metrics"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

// linearBuilds makes BuildLinear replay each pick as "l(<tip>,<head>)" onto
// the live target, honouring f.conflict, and records every build's picks.
func linearBuilds(f *fakeForge) *[][]forge.Pick {
	var builds [][]forge.Pick
	f.BuildLinearFn = func(_ context.Context, _, _, base string, picks []forge.Pick, _ string) (string, []forge.MergeStep, error) {
		if base != "main" {
			return "", nil, fmt.Errorf("base = %q", base)
		}
		builds = append(builds, slices.Clone(picks))
		tip, cur := "", f.target
		steps := make([]forge.MergeStep, len(picks))
		for i, p := range picks {
			if f.conflict[p.Head] {
				steps[i].Conflict = true
				continue
			}
			cur = fmt.Sprintf("l(%s,%s)", cur, p.Head)
			tip = cur
		}
		return tip, steps, nil
	}
	return &builds
}

func linearSetup(t *testing.T, prs ...int64) (*batch.Engine, *fakeForge, *[][]forge.Pick, context.Context) {
	t.Helper()
	e, f, svc, ctx := setup(t)
	for _, n := range prs {
		if _, err := svc.Enqueue(ctx, e.RepoID, n, fmt.Sprintf("sha%d", n), "main", false, "dev", fmt.Sprintf("feat: pr %d", n)); err != nil {
			t.Fatal(err)
		}
	}
	e.Linear = true
	return e, f, linearBuilds(f), ctx
}

func pickNumbers(picks []forge.Pick) []int64 {
	out := make([]int64, len(picks))
	for i, p := range picks {
		out[i] = p.Number
	}
	return out
}

func TestLinear_BuildsOneCommitPerPRInQueueOrder(t *testing.T) {
	e, f, builds, ctx := linearSetup(t, 10, 20, 30)
	// A landing must not wait for a merged state the forge never reports.
	e.MergedPollInterval, e.MergedPollAttempts = 1, 1000

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("CreateMergeBranch")) + len(f.CallsTo("MergeInto")); n != 0 {
		t.Fatalf("merge build used %d times in linear mode", n)
	}
	if len(*builds) != 1 || !slices.Equal(pickNumbers((*builds)[0]), []int64{10, 20, 30}) {
		t.Fatalf("builds = %+v", *builds)
	}
	if p := (*builds)[0][1]; p.Head != "sha20" || p.Title != "feat: pr 20" {
		t.Fatalf("pick = %+v, want the queued head and the PR title", p)
	}
	want := "l(l(l(main0,sha10),sha20),sha30)"
	if b.BranchSha.String != want {
		t.Fatalf("branch sha = %q, want %q", b.BranchSha.String, want)
	}

	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if f.target != want {
		t.Fatalf("target = %q, want the tested %q", f.target, want)
	}
	if n := len(f.CallsTo("GetPR")); n != 0 {
		t.Fatalf("GetPR polled %d times waiting for a merged state linear PRs never get", n)
	}
	for _, n := range []int64{10, 20, 30} {
		cs := commentsTo(f, n)
		if len(cs) != 1 || !strings.Contains(cs[0], want) {
			t.Fatalf("PR #%d comments = %q", n, cs)
		}
		if !slices.ContainsFunc(f.CallsTo("ClosePR"), func(c forge.MockCall) bool { return c.Args[2].(int64) == n }) {
			t.Fatalf("PR #%d not closed", n)
		}
	}
}

func TestLinear_ConflictEjectsOnlyThatPR(t *testing.T) {
	e, f, _, ctx := linearSetup(t, 10, 20, 30)
	f.conflict["sha20"] = true
	before := dequeued(t, metrics.ReasonConflict)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if b.BranchSha.String != "l(l(main0,sha10),sha30)" || len(b.CurrentIds) != 2 {
		t.Fatalf("batch = %+v", b)
	}
	if cs := commentsTo(f, 20); len(cs) != 1 || !strings.Contains(cs[0], "conflict") {
		t.Fatalf("comments on #20 = %q", cs)
	}
	if got := dequeued(t, metrics.ReasonConflict) - before; got != 1 {
		t.Fatalf("conflict ejections = %v, want 1", got)
	}
}

func TestLinear_BisectionRebuildsLinearly(t *testing.T) {
	e, _, builds, ctx := linearSetup(t, 10, 20, 30, 40)

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandleFail(ctx, b, "ci", ""); err != nil {
		t.Fatal(err)
	}
	if len(*builds) != 2 || !slices.Equal(pickNumbers((*builds)[1]), []int64{10, 20}) {
		t.Fatalf("builds = %+v", *builds)
	}
	if b.BranchSha.String != "l(l(main0,sha10),sha20)" {
		t.Fatalf("bisected branch = %q", b.BranchSha.String)
	}
}

// A refused push (e.g. a token without the workflows permission and a PR
// touching CI files) is bisected like a red build until the PR it refuses is
// alone and ejected; the rest land.
func TestLinear_RefusedPushBisectsToTheCulprit(t *testing.T) {
	e, f, builds, ctx := linearSetup(t, 10, 20, 30)
	build := f.BuildLinearFn
	f.BuildLinearFn = func(ctx context.Context, o, r, base string, picks []forge.Pick, branch string) (string, []forge.MergeStep, error) {
		if slices.ContainsFunc(picks, func(p forge.Pick) bool { return p.Head == "sha20" }) {
			*builds = append(*builds, slices.Clone(picks))
			return "", nil, &forge.PushDeniedError{Branch: branch, Message: "refusing to allow a GitHub App to create or update workflow"}
		}
		return build(ctx, o, r, base, picks, branch)
	}
	before := dequeued(t, metrics.ReasonPushRejected)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if b.BranchSha.String != "l(main0,sha10)" || b.State != pg.BatchStateTesting {
		t.Fatalf("after first split: %+v", b)
	}
	if err := e.HandlePass(ctx, b); err != nil { // lands #10, then [20,30]
		t.Fatal(err)
	}
	want := "l(l(main0,sha10),sha30)"
	if b.State != pg.BatchStateTesting || b.BranchSha.String != want {
		t.Fatalf("after #10 landed: %+v", b)
	}
	cs := commentsTo(f, 20)
	if len(cs) != 1 || !strings.Contains(cs[0], "workflows") && !strings.Contains(cs[0], "workflow") {
		t.Fatalf("comments on #20 = %q", cs)
	}
	if got := dequeued(t, metrics.ReasonPushRejected) - before; got != 1 {
		t.Fatalf("push_rejected ejections = %v, want 1", got)
	}
	if len(commentsTo(f, 30)) != 0 {
		t.Fatal("#30 was ejected although its push was accepted")
	}
}

// Stacks land through the forge's stack merge and keep the merge build.
func TestLinear_StackKeepsMergeBuild(t *testing.T) {
	e, f, builds, ctx := linearSetup(t, 10)
	stackFor(f, 10)

	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if len(*builds) != 0 || len(f.CallsTo("CreateMergeBranch")) != 1 {
		t.Fatalf("linear builds %d, merge builds %d", len(*builds), len(f.CallsTo("CreateMergeBranch")))
	}
}

// plainForge hides every optional capability of the mock.
type plainForge struct{ forge.Forge }

func TestLinear_ForgeWithoutLinearBuilderFailsLoudly(t *testing.T) {
	e, f, _, ctx := linearSetup(t, 10)
	e.Forge = plainForge{f.MockForge}
	before := buildErrors(t)

	_, err := e.FormAndBuild(ctx, "main")
	if err == nil || !strings.Contains(err.Error(), "linear") {
		t.Fatalf("err = %v, want a linear-build error", err)
	}
	if got := buildErrors(t) - before; got != 1 {
		t.Fatalf("batch build errors = %v, want 1", got)
	}
	if !errors.Is(err, batch.ErrNoLinearBuilder) {
		t.Fatalf("err = %v, want ErrNoLinearBuilder", err)
	}
}
