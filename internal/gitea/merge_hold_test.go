package gitea_test

import (
	"context"
	"testing"

	"github.com/Mic92/gitea-mq/internal/gitea"
)

func TestForge_MergeHold(t *testing.T) {
	const approved, rejected, requested = "APPROVED", "REQUEST_CHANGES", "REQUEST_REVIEW"
	official := func(states ...string) []gitea.Review {
		out := make([]gitea.Review, len(states))
		for i, s := range states {
			out[i] = gitea.Review{State: s, Official: true}
		}
		return out
	}
	stale := []gitea.Review{{State: approved, Official: true, Stale: true}}

	tests := []struct {
		name    string
		deps    []gitea.Issue
		depsErr error
		bp      *gitea.BranchProtection
		reviews []gitea.Review // nil: must not be fetched, it costs a request per PR and poll
		want    string
		wantErr bool
	}{
		{name: "unprotected"},
		{name: "no review rules", bp: &gitea.BranchProtection{EnableStatusCheck: true}},
		{
			name: "only open dependencies",
			deps: []gitea.Issue{
				{Index: 7, State: "open", Repository: &gitea.IssueRepo{FullName: "org/app"}},
				{Index: 8, State: "closed", Repository: &gitea.IssueRepo{FullName: "org/app"}},
				{Index: 3, State: "open", Repository: &gitea.IssueRepo{FullName: "org/lib"}},
			},
			want: "Blocked by open dependency #7, org/lib#3",
		},
		{name: "dependencies disabled", depsErr: &gitea.APIError{StatusCode: 404}},
		// Taking this for "no dependencies" would let a blocked PR land.
		{name: "dependency lookup fails", depsErr: &gitea.APIError{StatusCode: 500}, wantErr: true},
		{
			name: "missing approvals",
			bp:   &gitea.BranchProtection{RequiredApprovals: 2},
			reviews: []gitea.Review{
				{State: approved, Official: true},
				{State: approved}, // reviewer may not approve
				{State: approved, Official: true, Dismissed: true},
				{State: "COMMENT", Official: true},
			},
			want: "Waiting for approvals (1/2)",
		},
		{name: "enough approvals", bp: &gitea.BranchProtection{RequiredApprovals: 2}, reviews: official(approved, approved)},
		{name: "stale approval kept", bp: &gitea.BranchProtection{RequiredApprovals: 1}, reviews: stale},
		{
			name:    "stale approval ignored by rule",
			bp:      &gitea.BranchProtection{RequiredApprovals: 1, IgnoreStaleApprovals: true},
			reviews: stale,
			want:    "Waiting for approvals (0/1)",
		},
		{
			name:    "changes requested",
			bp:      &gitea.BranchProtection{RequiredApprovals: 1, BlockOnRejectedReviews: true},
			reviews: official(approved, rejected),
			want:    "Changes requested",
		},
		{name: "changes requested without rule", bp: &gitea.BranchProtection{RequiredApprovals: 1}, reviews: official(approved, rejected)},
		{
			name:    "pending review request",
			bp:      &gitea.BranchProtection{BlockOnOfficialReviewRequests: true},
			reviews: official(requested),
			want:    "Waiting for requested reviews",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &gitea.MockClient{
				ListIssueDependenciesFn: func(context.Context, string, string, int64) ([]gitea.Issue, error) {
					return tt.deps, tt.depsErr
				},
				GetBranchProtectionFn: func(_ context.Context, _, _, branch string) (*gitea.BranchProtection, error) {
					if branch != "main" {
						t.Errorf("protection looked up for %q, want main", branch)
					}
					return tt.bp, nil
				},
				ListPRReviewsFn: func(context.Context, string, string, int64) ([]gitea.Review, error) {
					if tt.reviews == nil {
						t.Error("reviews fetched although no rule needs them")
					}
					return tt.reviews, nil
				},
			}
			got, err := newForge(mock).MergeHold(t.Context(), "org", "app", 42, "main")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
