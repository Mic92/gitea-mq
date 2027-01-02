package batch_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

// linearSetup queues prs. The fake forge names squashed commits
// "l(<parent>,<head>)" and refuses pushes that include the denied head.
func linearSetup(t *testing.T, denied string, prs ...int64) (*batch.Engine, *fakeForge, context.Context) {
	t.Helper()
	e, f, svc, ctx := setup(t)
	e.Linear = true
	for _, n := range prs {
		if _, err := svc.Enqueue(ctx, e.RepoID, n, fmt.Sprintf("sha%d", n), "main", false, "dev", "title"); err != nil {
			t.Fatal(err)
		}
	}
	f.BuildLinearFn = func(_ context.Context, _, _, _ string, picks []forge.Pick, branch string) (string, []forge.MergeStep, error) {
		tip := f.target
		for _, p := range picks {
			if p.Head == denied {
				return "", nil, &forge.PushDeniedError{Branch: branch, Message: "no workflows permission"}
			}
			tip = fmt.Sprintf("l(%s,%s)", tip, p.Head)
		}
		return tip, make([]forge.MergeStep, len(picks)), nil
	}
	return e, f, ctx
}

func TestLinear_LandsAndClosesPRs(t *testing.T) {
	e, f, ctx := linearSetup(t, "", 10, 20)
	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if want := "l(l(main0,sha10),sha20)"; f.target != want {
		t.Fatalf("target = %q, want %q", f.target, want)
	}
	if n := len(f.CallsTo("ClosePR")); n != 2 {
		t.Fatalf("closed %d PRs, want 2", n)
	}
	// Auto-merge must be off before the success status, or PRs merge twice.
	green := callIndex(f, func(c forge.MockCall) bool {
		return c.Method == "SetMQStatus" && c.Args[3].(forge.MQStatus).State == pg.CheckStateSuccess
	})
	cancelled := 0
	for _, c := range f.Calls[:green] {
		if c.Method == "CancelAutoMerge" {
			cancelled++
		}
	}
	if cancelled != 2 {
		t.Fatalf("auto-merge cancelled for %d PRs before the status turned green, want 2", cancelled)
	}
}

func TestLinear_RefusedPushEjectsOnlyTheCulprit(t *testing.T) {
	e, f, ctx := linearSetup(t, "sha20", 10, 20, 30)
	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	for b.State == pg.BatchStateTesting {
		if err := e.HandlePass(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if want := "l(l(main0,sha10),sha30)"; f.target != want {
		t.Fatalf("target = %q, want %q", f.target, want)
	}
	if !slices.ContainsFunc(f.CallsTo("Comment"), func(c forge.MockCall) bool {
		return c.Args[2].(int64) == 20 && strings.Contains(c.Args[3].(string), "no workflows permission")
	}) {
		t.Fatal("#20 was not told why it was removed")
	}
}

func TestLinear_StackKeepsMergeBuild(t *testing.T) {
	e, f, ctx := linearSetup(t, "", 10)
	stackFor(f, 10)
	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if len(f.CallsTo("BuildLinear")) != 0 || len(f.CallsTo("CreateMergeBranch")) != 1 {
		t.Fatal("stack was not built as a merge")
	}
}
