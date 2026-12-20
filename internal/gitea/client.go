// Package gitea provides a client interface and HTTP implementation for the
// Gitea REST API. The interface enables TDD — core queue and monitoring logic
// can be tested entirely with mocks.
package gitea

import (
	"context"
	"time"

	"github.com/Mic92/gitea-mq/internal/forge"
)

// PR represents a pull request from the Gitea API.
// Field names and JSON tags match the Gitea API response.
type PR struct {
	ID        int64      `json:"id"`
	Index     int64      `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"` // "open", "closed"
	HasMerged bool       `json:"merged"`
	Merged    *time.Time `json:"merged_at"`
	User      *User      `json:"user"`
	Head      *PRRef     `json:"head"`
	Base      *PRRef     `json:"base"`
	HTMLURL   string     `json:"html_url"`
	Labels    []*Label   `json:"labels"`
	Draft     bool       `json:"draft"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Label represents an issue/PR label from the Gitea API (subset of fields).
type Label struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Exclusive bool   `json:"exclusive"`
}

// PRRef holds a branch ref and its current SHA.
// Gitea uses "label" for the branch name in the JSON, "ref" for the short ref,
// and "sha" for the commit.
type PRRef struct {
	Label  string `json:"label"`
	Ref    string `json:"ref"`
	Sha    string `json:"sha"`
	RepoID int64  `json:"repo_id"`
}

// User represents a Gitea user (subset of fields).
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// TimelineComment represents a comment in a PR's timeline.
// The Type field is the string representation of Gitea's internal CommentType.
// Relevant values:
//   - "pull_scheduled_merge" (type 34) — automerge scheduled
//   - "pull_cancel_scheduled_merge" (type 35) — automerge cancelled
type TimelineComment struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	User      *User     `json:"user"`
	Label     *Label    `json:"label"`
}

// CommitStatus is a status to post on a commit via
// POST /repos/{owner}/{repo}/statuses/{sha}.
type CommitStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"` // "pending", "success", "failure", "error"
	Description string `json:"description"`
	TargetURL   string `json:"target_url,omitempty"`
}

// MQStatus creates a CommitStatus with the "gitea-mq" context.
// Centralises the context string so callers don't repeat it.
func MQStatus(state, description, targetURL string) CommitStatus {
	return CommitStatus{Context: "gitea-mq", State: state, Description: description, TargetURL: targetURL}
}

// Branch represents a branch from the Gitea API.
// Only the fields we need are included.
type Branch struct {
	Name string `json:"name"`
}

// BranchProtection holds the relevant fields from a branch protection rule.
// Matches Gitea's BranchProtection API response.
type BranchProtection struct {
	BranchName                    string   `json:"branch_name"`
	RuleName                      string   `json:"rule_name"`
	EnableStatusCheck             bool     `json:"enable_status_check"`
	StatusCheckContexts           []string `json:"status_check_contexts"`
	RequiredApprovals             int64    `json:"required_approvals"`
	BlockOnRejectedReviews        bool     `json:"block_on_rejected_reviews"`
	BlockOnOfficialReviewRequests bool     `json:"block_on_official_review_requests"`
	IgnoreStaleApprovals          bool     `json:"ignore_stale_approvals"`
}

// Review is a pull request review (subset of fields). Gitea marks only a
// reviewer's latest review official, and only reviews by users allowed to
// approve, so official reviews are what branch protection counts.
type Review struct {
	State     string `json:"state"` // "APPROVED", "REQUEST_CHANGES", "REQUEST_REVIEW", "COMMENT", "PENDING"
	Official  bool   `json:"official"`
	Stale     bool   `json:"stale"`
	Dismissed bool   `json:"dismissed"`
}

// Compare is the response from GET /repos/{owner}/{repo}/compare/{base}...{head}.
// TotalCommits counts commits reachable from head but not from base.
type Compare struct {
	TotalCommits int `json:"total_commits"`
}

// MergeResult holds the outcome of merging two branches.
type MergeResult struct {
	SHA string // SHA of the merge commit on the new branch
}

// Webhook represents a Gitea webhook.
// Config is map[string]string per the Gitea API.
type Webhook struct {
	ID     int64             `json:"id"`
	Type   string            `json:"type"`
	Config map[string]string `json:"config"`
	Events []string          `json:"events"`
	Active bool              `json:"active"`
	// Always empty on Gitea >= 1.27, which treats it as a secret.
	AuthorizationHeader string `json:"authorization_header"`
	BranchFilter        string `json:"branch_filter"`
}

// EditBranchProtectionOpts holds options for editing branch protection.
// Only the fields we need — Gitea accepts partial updates via PATCH.
type EditBranchProtectionOpts struct {
	EnableStatusCheck   *bool    `json:"enable_status_check,omitempty"`
	StatusCheckContexts []string `json:"status_check_contexts"`
}

// EditWebhookOpts holds options for editing a webhook via
// PATCH /repos/{owner}/{repo}/hooks/{id}. Forgejo and Gitea < 29 reset all of
// these when they are left out, but keep the URL, secret and active flag.
type EditWebhookOpts struct {
	Events       []string `json:"events"`
	BranchFilter string   `json:"branch_filter"`
	// Gitea >= 29 keeps the header if this is left out, but clears it on "".
	AuthorizationHeader string `json:"authorization_header,omitempty"`
}

// CreateWebhookOpts holds options for creating a webhook via
// POST /repos/{owner}/{repo}/hooks.
type CreateWebhookOpts struct {
	Type   string            `json:"type"` // "gitea"
	Events []string          `json:"events"`
	Active bool              `json:"active"`
	Config map[string]string `json:"config"`
}

// Repo represents a repository from the Gitea API.
// Used by topic-based discovery to list accessible repos and check permissions.
type Repo struct {
	FullName    string          `json:"full_name"`
	Owner       RepoOwner       `json:"owner"`
	Name        string          `json:"name"`
	Permissions RepoPermissions `json:"permissions"`
}

// RepoOwner holds the owner info from a Gitea repo response.
type RepoOwner struct {
	Login string `json:"login"`
}

// RepoPermissions holds the permission flags from a Gitea repo response.
type RepoPermissions struct {
	Admin bool `json:"admin"`
	Push  bool `json:"push"`
	Pull  bool `json:"pull"`
}

// CombinedStatus is the response from GET /repos/{owner}/{repo}/commits/{ref}/status.
// Contains the latest status per context (already deduplicated by the API).
type CombinedStatus struct {
	State    string               `json:"state"`
	Statuses []CommitStatusResult `json:"statuses"`
	SHA      string               `json:"sha"`
}

// CommitStatusResult is a single status entry within a CombinedStatus response.
type CommitStatusResult struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
}

// Client defines the Gitea API surface used by gitea-mq.
// All methods accept a context for cancellation and return an error on failure.
type Client interface {
	// SearchReposByTopic returns all repositories with the given topic.
	// Uses the search endpoint which, for site admins, returns repos across the
	// entire instance — not just repos the user owns or collaborates on.
	// GET /repos/search?q={topic}&topic=true
	SearchReposByTopic(ctx context.Context, topic string) ([]Repo, error)

	// ListOpenPRs returns all open pull requests for a repository.
	ListOpenPRs(ctx context.Context, owner, repo string) ([]PR, error)

	// GetPR returns a single pull request by index.
	GetPR(ctx context.Context, owner, repo string, index int64) (*PR, error)

	// GetPRTimeline returns timeline comments for a pull request.
	// Used to detect automerge scheduling via "pull_scheduled_merge" /
	// "pull_cancel_scheduled_merge" comment types.
	GetPRTimeline(ctx context.Context, owner, repo string, index int64) ([]TimelineComment, error)

	// GetCombinedCommitStatus returns the combined status for a commit ref.
	// GET /repos/{owner}/{repo}/commits/{ref}/status
	GetCombinedCommitStatus(ctx context.Context, owner, repo, ref string) (*CombinedStatus, error)

	// CreateCommitStatus posts a commit status on a specific SHA.
	// POST /repos/{owner}/{repo}/statuses/{sha}
	CreateCommitStatus(ctx context.Context, owner, repo, sha string, status CommitStatus) error

	// CreateComment posts a comment on a pull request.
	// POST /repos/{owner}/{repo}/issues/{index}/comments
	CreateComment(ctx context.Context, owner, repo string, index int64, body string) error

	// CancelAutoMerge cancels the scheduled automerge for a pull request.
	// DELETE /repos/{owner}/{repo}/pulls/{index}/merge
	CancelAutoMerge(ctx context.Context, owner, repo string, index int64) error

	// MergePR merges a pull request into its base branch.
	// POST /repos/{owner}/{repo}/pulls/{index}/merge
	MergePR(ctx context.Context, owner, repo string, index int64) error

	// RemoveIssueLabel removes a label (by id) from an issue or PR.
	// DELETE /repos/{owner}/{repo}/issues/{index}/labels/{id}
	RemoveIssueLabel(ctx context.Context, owner, repo string, index, labelID int64) error

	// GET /repos/{owner}/{repo}/labels (repo labels only, not org labels)
	ListRepoLabels(ctx context.Context, owner, repo string) ([]Label, error)

	// POST /repos/{owner}/{repo}/labels
	CreateRepoLabel(ctx context.Context, owner, repo, name, color string, exclusive bool) (*Label, error)

	// DELETE /repos/{owner}/{repo}/labels/{id}; detaches from every issue, 404 is success
	DeleteRepoLabel(ctx context.Context, owner, repo string, labelID int64) error

	// POST /repos/{owner}/{repo}/issues/{index}/labels; unknown ids are silently ignored
	AddIssueLabels(ctx context.Context, owner, repo string, index int64, labelIDs []int64) ([]Label, error)

	// GetBranchProtection returns the branch protection rule for a branch.
	// GET /repos/{owner}/{repo}/branch_protections/{name}
	GetBranchProtection(ctx context.Context, owner, repo, branch string) (*BranchProtection, error)

	// ListBranches returns all branches for a repository.
	// Handles pagination internally.
	// GET /repos/{owner}/{repo}/branches
	ListBranches(ctx context.Context, owner, repo string) ([]Branch, error)

	// CreateBranch creates a new branch from a target ref.
	// POST /repos/{owner}/{repo}/branches
	CreateBranch(ctx context.Context, owner, repo, name, target string) error

	// DeleteBranch deletes a branch.
	// DELETE /repos/{owner}/{repo}/branches/{branch}
	DeleteBranch(ctx context.Context, owner, repo, name string) error

	// CompareCommits returns the diff summary between base and head.
	// GET /repos/{owner}/{repo}/compare/{base}...{head}
	CompareCommits(ctx context.Context, owner, repo, base, head string) (*Compare, error)

	// MergeBranches merges head into base and pushes the result as branchName.
	// Returns the merge commit SHA, or a MergeConflictError if there are conflicts.
	// When base == branchName the existing branch is advanced in place.
	MergeBranches(ctx context.Context, owner, repo, base, head, branchName string) (*MergeResult, error)

	// StackMerges builds branch from base with each head merged on top in one
	// clone. See HTTPClient.StackMerges.
	StackMerges(ctx context.Context, owner, repo, base string, heads []string, branch string) (string, []StackStep, error)

	// BuildLinear implements forge.LinearBuilder.
	BuildLinear(ctx context.Context, owner, repo, base string, picks []forge.Pick, branch string) (string, []forge.MergeStep, error)

	// FastForwardRef pushes sha to branch with a non-force refspec via git
	// smart-HTTP (Gitea has no REST ref-update). Returns NotFastForwardError
	// when the server rejects the update as non-ff, ProtectedBranchError
	// when branch protection denies the push.
	FastForwardRef(ctx context.Context, owner, repo, branch, sha string) error

	// See forge.RefKeeper.
	SetRef(ctx context.Context, owner, repo, ref, sha string) error
	DeleteRef(ctx context.Context, owner, repo, ref string) error
	ListRefs(ctx context.Context, owner, repo, prefix string) (map[string]string, error)

	// EditIssueState sets the state ("open"/"closed") of an issue or PR.
	// PATCH /repos/{owner}/{repo}/issues/{index}
	EditIssueState(ctx context.Context, owner, repo string, index int64, state string) error

	// ListBranchProtections lists all branch protection rules for a repository.
	// GET /repos/{owner}/{repo}/branch_protections
	ListBranchProtections(ctx context.Context, owner, repo string) ([]BranchProtection, error)

	// EditBranchProtection updates a branch protection rule.
	// PATCH /repos/{owner}/{repo}/branch_protections/{name}
	EditBranchProtection(ctx context.Context, owner, repo, name string, opts EditBranchProtectionOpts) error

	// ListWebhooks lists all webhooks for a repository.
	// GET /repos/{owner}/{repo}/hooks
	ListWebhooks(ctx context.Context, owner, repo string) ([]Webhook, error)

	// EditWebhook updates a webhook.
	// PATCH /repos/{owner}/{repo}/hooks/{id}
	EditWebhook(ctx context.Context, owner, repo string, id int64, opts EditWebhookOpts) error

	// CreateWebhook creates a webhook on a repository.
	// POST /repos/{owner}/{repo}/hooks
	CreateWebhook(ctx context.Context, owner, repo string, opts CreateWebhookOpts) error

	// ListIssueDependencies returns the issues and pull requests the given one
	// depends on ("blocked by"), open and closed. 404 when dependencies are
	// disabled for the repository.
	// GET /repos/{owner}/{repo}/issues/{index}/dependencies
	ListIssueDependencies(ctx context.Context, owner, repo string, index int64) ([]Issue, error)

	// ListPRReviews returns all reviews of a pull request.
	// GET /repos/{owner}/{repo}/pulls/{index}/reviews
	ListPRReviews(ctx context.Context, owner, repo string, index int64) ([]Review, error)

	// GET /repos/{owner}/{repo}/collaborators/{user}/permission
	GetCollaboratorPermission(ctx context.Context, owner, repo, user string) (string, error)

	// ServerVersion returns the Gitea/Forgejo server version string.
	// GET /version
	ServerVersion(ctx context.Context) (string, error)

	// IsForgejo reports whether the server is a Forgejo instance.
	// GET /api/forgejo/v1/version (200 on Forgejo, 404 on Gitea)
	IsForgejo(ctx context.Context) (bool, error)
}

// Issue is the subset of an issue or PR returned by the dependencies endpoint.
type Issue struct {
	Index      int64      `json:"number"`
	State      string     `json:"state"` // "open", "closed"
	Repository *IssueRepo `json:"repository"`
}

// IssueRepo identifies the repository an Issue belongs to.
type IssueRepo struct {
	FullName string `json:"full_name"`
}
