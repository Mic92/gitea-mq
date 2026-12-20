package github_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/github/ghfake"
)

func TestForge_ResolveStack(t *testing.T) {
	srv, f := newTestForge(t)
	srv.AddPR("org", "app", ghfake.PR{Number: 1, HeadRef: "b1", HeadSHA: "sha1", BaseRef: "main"})
	srv.AddPR("org", "app", ghfake.PR{Number: 2, HeadRef: "b2", HeadSHA: "sha2", BaseRef: "b1"})
	ctx := context.Background()

	sr := f.(forge.StackResolver)

	stack, err := sr.ResolveStack(ctx, "org", "app", 2)
	if err != nil {
		t.Fatalf("disabled stacks: %v", err)
	}
	if stack != nil {
		t.Fatalf("expected nil stack when feature disabled, got %+v", stack)
	}

	srv.Repo("org", "app").Stacks = []ghfake.Stack{{BaseRef: "main", PRs: []int64{1, 2}}}

	stack, err = sr.ResolveStack(ctx, "org", "app", 2)
	if err != nil {
		t.Fatalf("ResolveStack: %v", err)
	}
	if stack == nil || stack.BaseBranch != "main" || len(stack.PRs) != 2 {
		t.Fatalf("stack = %+v", stack)
	}
	if stack.PRs[0].HeadSHA != "sha1" || stack.PRs[1].Number != 2 {
		t.Errorf("members = %+v", stack.PRs)
	}

	members, ok := stack.MembersUpTo(1)
	if !ok || len(members) != 1 || members[0].Number != 1 {
		t.Errorf("MembersUpTo(1) = %+v, %v", members, ok)
	}
}

func TestForge_MergePR_Async(t *testing.T) {
	srv, f := newTestForge(t)
	srv.AddPR("org", "app", ghfake.PR{Number: 5, HeadSHA: "sha5", BaseRef: "main"})
	ctx := context.Background()
	rp := srv.Repo("org", "app")

	if err := f.MergePR(ctx, "org", "app", 5); err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if len(rp.AsyncMerges) != 1 || rp.AsyncMerges[0] != 5 {
		t.Fatalf("AsyncMerges = %v", rp.AsyncMerges)
	}

	rp.AsyncMergeConflict = true
	if err := f.MergePR(ctx, "org", "app", 5); err != nil {
		t.Fatalf("409 must be treated as in-flight: %v", err)
	}

	rp.AsyncMergeConflict = false
	rp.AsyncMergeStatus = "failed"
	err := f.MergePR(ctx, "org", "app", 5)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected failure with server message, got %v", err)
	}
}

func TestForge_RemoveLabel(t *testing.T) {
	srv, f := newTestForge(t)
	srv.AddPR("org", "app", ghfake.PR{Number: 3, HeadSHA: "sha3", BaseRef: "main", Labels: []string{"merge-queue"}})
	ctx := context.Background()

	if err := f.RemoveLabel(ctx, "org", "app", 3, "merge-queue"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}
	if got := srv.Repo("org", "app").PRs[3].Labels; len(got) != 0 {
		t.Fatalf("labels = %v", got)
	}
	if err := f.RemoveLabel(ctx, "org", "app", 3, "merge-queue"); err != nil {
		t.Fatalf("second removal must be a no-op: %v", err)
	}
}

// merge-async runs rules in the background; the failure is only visible
// through GET merge-async/{uuid} for the UUID the request returned.
func TestForge_LastMergeResult(t *testing.T) {
	srv, f := newTestForge(t)
	srv.AddPR("org", "app", ghfake.PR{Number: 5, HeadSHA: "sha5", BaseRef: "main"})
	ctx := context.Background()
	rp := srv.Repo("org", "app")
	mr, ok := f.(forge.MergeResulter)
	if !ok {
		t.Fatal("github forge does not report async merge results")
	}

	if res, err := mr.LastMergeResult(ctx, "org", "app", 5); err != nil || res != nil {
		t.Fatalf("result before any merge = %+v, %v", res, err)
	}
	if err := f.MergePR(ctx, "org", "app", 5); err != nil {
		t.Fatal(err)
	}
	res, err := mr.LastMergeResult(ctx, "org", "app", 5)
	if err != nil || res == nil || res.Status != forge.MergePending {
		t.Fatalf("pending result = %+v, %v", res, err)
	}

	rp.AsyncMergeResult = map[string]string{"failed": "Repository rule violations found: 1 review thread unresolved"}
	res, err = mr.LastMergeResult(ctx, "org", "app", 5)
	if err != nil || res == nil || res.Status != forge.MergeFailed || !strings.Contains(res.Message, "rule violations") {
		t.Fatalf("failed result = %+v, %v", res, err)
	}
	if got := rp.AsyncResultReads; len(got) == 0 || got[len(got)-1] != rp.AsyncUUIDs[0] {
		t.Fatalf("result read %v, want the UUID merge-async returned (%v)", got, rp.AsyncUUIDs)
	}

	// A 409 hands back the pending request's UUID; that one is tracked.
	rp.AsyncMergeConflict = true
	if err := f.MergePR(ctx, "org", "app", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := mr.LastMergeResult(ctx, "org", "app", 5); err != nil {
		t.Fatal(err)
	}
	if got := rp.AsyncResultReads[len(rp.AsyncResultReads)-1]; got != "uuid-in-flight" {
		t.Fatalf("after 409 read %q, want the in-flight UUID", got)
	}
}
