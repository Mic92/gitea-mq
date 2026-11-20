package poller_test

import (
	"context"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/poller"
)

func TestTargetBranches(t *testing.T) {
	labeled := []string{"merge-queue"}
	for _, tc := range []struct {
		name     string
		allowed  []string
		pr       forge.PR
		resolved string
		admitted bool
	}{
		{name: "unset allows any branch", pr: forge.PR{BaseBranch: "release", Labels: labeled}, resolved: "release", admitted: true},
		{name: "base and target listed", allowed: []string{"main"}, pr: forge.PR{BaseBranch: "main", Labels: labeled}, resolved: "main", admitted: true},
		{name: "target not listed", allowed: []string{"main"}, pr: forge.PR{BaseBranch: "main", Labels: labeled}, resolved: "release"},
		{name: "base not listed", allowed: []string{"main"}, pr: forge.PR{BaseBranch: "feature", Labels: labeled}, resolved: "main"},
		{name: "automerge base not listed", allowed: []string{"main"}, pr: forge.PR{BaseBranch: "release", AutoMergeEnabled: true}, resolved: "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, mock, svc, ctx, repoID := setupLabelTest(t)
			deps.TargetBranches = tc.allowed
			pr := tc.pr
			pr.Number, pr.State, pr.HeadSHA = 42, "open", "sha42"
			mock.ListOpenPRsFn = func(context.Context, string, string) ([]forge.PR, error) {
				return []forge.PR{pr}, nil
			}
			mock.ResolveStackFn = func(context.Context, string, string, int64) (*forge.Stack, error) {
				return &forge.Stack{BaseBranch: tc.resolved, PRs: []forge.StackPR{{Number: 42, HeadSHA: "sha42"}}}, nil
			}
			mock.CreateMergeBranchFn = func(context.Context, string, string, string, string, string) (string, bool, error) {
				return "merge42", false, nil
			}

			// Polled twice: the waiting status must not be posted again.
			for range 2 {
				if got, err := poller.PollOnce(ctx, deps); err != nil || len(got.Errors) != 0 {
					t.Fatalf("PollOnce: %+v %v", got, err)
				}
			}
			entry, err := svc.GetEntry(ctx, repoID, 42)
			if err != nil {
				t.Fatal(err)
			}
			if tc.admitted {
				if entry == nil || entry.TargetBranch != tc.resolved {
					t.Fatalf("entry = %+v, want target %q", entry, tc.resolved)
				}
				return
			}
			if entry != nil {
				t.Fatalf("PR queued for %q: %+v", entry.TargetBranch, entry)
			}
			if n := len(mock.CallsTo("GetCheckStates")); n != 0 {
				t.Fatalf("CI read %d times for a PR that cannot be admitted", n)
			}
			if n := len(mock.CallsTo("SetMQStatus")); n != 1 {
				t.Fatalf("waiting status posted %d times, want 1", n)
			}
		})
	}
}
