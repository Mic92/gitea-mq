package gitea

import (
	"context"
	"fmt"
	"sync"

	"github.com/Mic92/gitea-mq/internal/forge"
)

// MockCall records a single method call made to the mock client.
type MockCall struct {
	Method string
	Args   []any
}

// MockClient is a test double for Client that records all calls and returns
// configurable responses. Safe for concurrent use.
type MockClient struct {
	mu    sync.Mutex
	Calls []MockCall

	// Response configurators. Set these before calling the method under test.
	// Each returns (result, error). If nil, the method returns zero value + nil.

	SearchReposByTopicFn        func(ctx context.Context, topic string) ([]Repo, error)
	ListOpenPRsFn               func(ctx context.Context, owner, repo string) ([]PR, error)
	GetPRFn                     func(ctx context.Context, owner, repo string, index int64) (*PR, error)
	GetPRTimelineFn             func(ctx context.Context, owner, repo string, index int64) ([]TimelineComment, error)
	GetCombinedCommitStatusFn   func(ctx context.Context, owner, repo, ref string) (*CombinedStatus, error)
	CreateCommitStatusFn        func(ctx context.Context, owner, repo, sha string, status CommitStatus) error
	CreateCommentFn             func(ctx context.Context, owner, repo string, index int64, body string) error
	CancelAutoMergeFn           func(ctx context.Context, owner, repo string, index int64) error
	MergePRFn                   func(ctx context.Context, owner, repo string, index int64) error
	RemoveIssueLabelFn          func(ctx context.Context, owner, repo string, index, labelID int64) error
	ListRepoLabelsFn            func(ctx context.Context, owner, repo string) ([]Label, error)
	CreateRepoLabelFn           func(ctx context.Context, owner, repo, name, color string, exclusive bool) (*Label, error)
	DeleteRepoLabelFn           func(ctx context.Context, owner, repo string, labelID int64) error
	AddIssueLabelsFn            func(ctx context.Context, owner, repo string, index int64, labelIDs []int64) ([]Label, error)
	GetBranchProtectionFn       func(ctx context.Context, owner, repo, branch string) (*BranchProtection, error)
	ListBranchesFn              func(ctx context.Context, owner, repo string) ([]Branch, error)
	CreateBranchFn              func(ctx context.Context, owner, repo, name, target string) error
	DeleteBranchFn              func(ctx context.Context, owner, repo, name string) error
	CompareCommitsFn            func(ctx context.Context, owner, repo, base, head string) (*Compare, error)
	MergeBranchesFn             func(ctx context.Context, owner, repo, base, head, branchName string) (*MergeResult, error)
	StackMergesFn               func(ctx context.Context, owner, repo, base string, heads []string, branch string) (string, []StackStep, error)
	FastForwardRefFn            func(ctx context.Context, owner, repo, branch, sha string) error
	EditIssueStateFn            func(ctx context.Context, owner, repo string, index int64, state string) error
	ListBranchProtectionsFn     func(ctx context.Context, owner, repo string) ([]BranchProtection, error)
	EditBranchProtectionFn      func(ctx context.Context, owner, repo, name string, opts EditBranchProtectionOpts) error
	ListWebhooksFn              func(ctx context.Context, owner, repo string) ([]Webhook, error)
	EditWebhookFn               func(ctx context.Context, owner, repo string, id int64, opts EditWebhookOpts) error
	CreateWebhookFn             func(ctx context.Context, owner, repo string, opts CreateWebhookOpts) error
	ServerVersionFn             func(ctx context.Context) (string, error)
	IsForgejoFn                 func(ctx context.Context) (bool, error)
	ListIssueDependenciesFn     func(ctx context.Context, owner, repo string, index int64) ([]Issue, error)
	GetCollaboratorPermissionFn func(ctx context.Context, owner, repo, user string) (string, error)
	SetRefFn                    func(ctx context.Context, owner, repo, ref, sha string) error
	DeleteRefFn                 func(ctx context.Context, owner, repo, ref string) error
	ListRefsFn                  func(ctx context.Context, owner, repo, prefix string) (map[string]string, error)
	ListPRReviewsFn             func(ctx context.Context, owner, repo string, index int64) ([]Review, error)
}

// Ensure MockClient implements Client at compile time.
var _ Client = (*MockClient)(nil)

func (m *MockClient) record(method string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.Calls = append(m.Calls, MockCall{Method: method, Args: args})
}

// CallsTo returns all recorded calls to the named method.
func (m *MockClient) CallsTo(method string) []MockCall {
	m.mu.Lock()
	defer m.mu.Unlock()

	var result []MockCall
	for _, c := range m.Calls {
		if c.Method == method {
			result = append(result, c)
		}
	}

	return result
}

func (m *MockClient) MergePR(ctx context.Context, owner, repo string, index int64) error {
	m.record("MergePR", owner, repo, index)

	if m.MergePRFn != nil {
		return m.MergePRFn(ctx, owner, repo, index)
	}

	return nil
}

func (m *MockClient) RemoveIssueLabel(ctx context.Context, owner, repo string, index, labelID int64) error {
	m.record("RemoveIssueLabel", owner, repo, index, labelID)

	if m.RemoveIssueLabelFn != nil {
		return m.RemoveIssueLabelFn(ctx, owner, repo, index, labelID)
	}

	return nil
}

func (m *MockClient) ListRepoLabels(ctx context.Context, owner, repo string) ([]Label, error) {
	m.record("ListRepoLabels", owner, repo)

	if m.ListRepoLabelsFn != nil {
		return m.ListRepoLabelsFn(ctx, owner, repo)
	}

	return nil, nil
}

func (m *MockClient) CreateRepoLabel(ctx context.Context, owner, repo, name, color string, exclusive bool) (*Label, error) {
	m.record("CreateRepoLabel", owner, repo, name, color, exclusive)

	if m.CreateRepoLabelFn != nil {
		return m.CreateRepoLabelFn(ctx, owner, repo, name, color, exclusive)
	}

	return &Label{Name: name, Exclusive: exclusive}, nil
}

func (m *MockClient) DeleteRepoLabel(ctx context.Context, owner, repo string, labelID int64) error {
	m.record("DeleteRepoLabel", owner, repo, labelID)

	if m.DeleteRepoLabelFn != nil {
		return m.DeleteRepoLabelFn(ctx, owner, repo, labelID)
	}

	return nil
}

func (m *MockClient) AddIssueLabels(ctx context.Context, owner, repo string, index int64, labelIDs []int64) ([]Label, error) {
	m.record("AddIssueLabels", owner, repo, index, labelIDs)

	if m.AddIssueLabelsFn != nil {
		return m.AddIssueLabelsFn(ctx, owner, repo, index, labelIDs)
	}

	return nil, nil
}

// Reset clears all recorded calls.
func (m *MockClient) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.Calls = nil
}

func (m *MockClient) SearchReposByTopic(ctx context.Context, topic string) ([]Repo, error) {
	m.record("SearchReposByTopic", topic)

	if m.SearchReposByTopicFn != nil {
		return m.SearchReposByTopicFn(ctx, topic)
	}

	return nil, nil
}

func (m *MockClient) ListOpenPRs(ctx context.Context, owner, repo string) ([]PR, error) {
	m.record("ListOpenPRs", owner, repo)

	if m.ListOpenPRsFn != nil {
		return m.ListOpenPRsFn(ctx, owner, repo)
	}

	return nil, nil
}

func (m *MockClient) GetPR(ctx context.Context, owner, repo string, index int64) (*PR, error) {
	m.record("GetPR", owner, repo, index)

	if m.GetPRFn != nil {
		return m.GetPRFn(ctx, owner, repo, index)
	}

	return nil, fmt.Errorf("PR #%d not found", index)
}

func (m *MockClient) GetPRTimeline(ctx context.Context, owner, repo string, index int64) ([]TimelineComment, error) {
	m.record("GetPRTimeline", owner, repo, index)

	if m.GetPRTimelineFn != nil {
		return m.GetPRTimelineFn(ctx, owner, repo, index)
	}

	return nil, nil
}

func (m *MockClient) GetCombinedCommitStatus(ctx context.Context, owner, repo, ref string) (*CombinedStatus, error) {
	m.record("GetCombinedCommitStatus", owner, repo, ref)

	if m.GetCombinedCommitStatusFn != nil {
		return m.GetCombinedCommitStatusFn(ctx, owner, repo, ref)
	}

	return &CombinedStatus{State: "pending", SHA: ref}, nil
}

func (m *MockClient) CreateCommitStatus(ctx context.Context, owner, repo, sha string, status CommitStatus) error {
	m.record("CreateCommitStatus", owner, repo, sha, status)

	if m.CreateCommitStatusFn != nil {
		return m.CreateCommitStatusFn(ctx, owner, repo, sha, status)
	}

	return nil
}

func (m *MockClient) CreateComment(ctx context.Context, owner, repo string, index int64, body string) error {
	m.record("CreateComment", owner, repo, index, body)

	if m.CreateCommentFn != nil {
		return m.CreateCommentFn(ctx, owner, repo, index, body)
	}

	return nil
}

func (m *MockClient) CancelAutoMerge(ctx context.Context, owner, repo string, index int64) error {
	m.record("CancelAutoMerge", owner, repo, index)

	if m.CancelAutoMergeFn != nil {
		return m.CancelAutoMergeFn(ctx, owner, repo, index)
	}

	return nil
}

func (m *MockClient) GetBranchProtection(ctx context.Context, owner, repo, branch string) (*BranchProtection, error) {
	m.record("GetBranchProtection", owner, repo, branch)

	if m.GetBranchProtectionFn != nil {
		return m.GetBranchProtectionFn(ctx, owner, repo, branch)
	}

	return nil, nil
}

func (m *MockClient) ListBranches(ctx context.Context, owner, repo string) ([]Branch, error) {
	m.record("ListBranches", owner, repo)

	if m.ListBranchesFn != nil {
		return m.ListBranchesFn(ctx, owner, repo)
	}

	return nil, nil
}

func (m *MockClient) CreateBranch(ctx context.Context, owner, repo, name, target string) error {
	m.record("CreateBranch", owner, repo, name, target)

	if m.CreateBranchFn != nil {
		return m.CreateBranchFn(ctx, owner, repo, name, target)
	}

	return nil
}

func (m *MockClient) DeleteBranch(ctx context.Context, owner, repo, name string) error {
	m.record("DeleteBranch", owner, repo, name)

	if m.DeleteBranchFn != nil {
		return m.DeleteBranchFn(ctx, owner, repo, name)
	}

	return nil
}

func (m *MockClient) CompareCommits(ctx context.Context, owner, repo, base, head string) (*Compare, error) {
	m.record("CompareCommits", owner, repo, base, head)

	if m.CompareCommitsFn != nil {
		return m.CompareCommitsFn(ctx, owner, repo, base, head)
	}

	return &Compare{}, nil
}

func (m *MockClient) MergeBranches(ctx context.Context, owner, repo, base, head, branchName string) (*MergeResult, error) {
	m.record("MergeBranches", owner, repo, base, head, branchName)

	if m.MergeBranchesFn != nil {
		return m.MergeBranchesFn(ctx, owner, repo, base, head, branchName)
	}

	return &MergeResult{SHA: "mock-merge-sha"}, nil
}

func (m *MockClient) BuildLinear(ctx context.Context, owner, repo, base string, picks []forge.Pick, branch string) (string, []forge.MergeStep, error) {
	m.record("BuildLinear", owner, repo, base, picks, branch)
	return "", nil, nil
}

func (m *MockClient) StackMerges(ctx context.Context, owner, repo, base string, heads []string, branch string) (string, []StackStep, error) {
	m.record("StackMerges", owner, repo, base, heads, branch)
	if m.StackMergesFn != nil {
		return m.StackMergesFn(ctx, owner, repo, base, heads, branch)
	}
	return "", make([]StackStep, len(heads)), nil
}

func (m *MockClient) FastForwardRef(ctx context.Context, owner, repo, branch, sha string) error {
	m.record("FastForwardRef", owner, repo, branch, sha)

	if m.FastForwardRefFn != nil {
		return m.FastForwardRefFn(ctx, owner, repo, branch, sha)
	}

	return nil
}

func (m *MockClient) SetRef(ctx context.Context, owner, repo, ref, sha string) error {
	m.record("SetRef", owner, repo, ref, sha)

	if m.SetRefFn != nil {
		return m.SetRefFn(ctx, owner, repo, ref, sha)
	}

	return nil
}

func (m *MockClient) DeleteRef(ctx context.Context, owner, repo, ref string) error {
	m.record("DeleteRef", owner, repo, ref)

	if m.DeleteRefFn != nil {
		return m.DeleteRefFn(ctx, owner, repo, ref)
	}

	return nil
}

func (m *MockClient) ListRefs(ctx context.Context, owner, repo, prefix string) (map[string]string, error) {
	m.record("ListRefs", owner, repo, prefix)

	if m.ListRefsFn != nil {
		return m.ListRefsFn(ctx, owner, repo, prefix)
	}

	return nil, nil
}

func (m *MockClient) EditIssueState(ctx context.Context, owner, repo string, index int64, state string) error {
	m.record("EditIssueState", owner, repo, index, state)

	if m.EditIssueStateFn != nil {
		return m.EditIssueStateFn(ctx, owner, repo, index, state)
	}

	return nil
}

func (m *MockClient) ListBranchProtections(ctx context.Context, owner, repo string) ([]BranchProtection, error) {
	m.record("ListBranchProtections", owner, repo)

	if m.ListBranchProtectionsFn != nil {
		return m.ListBranchProtectionsFn(ctx, owner, repo)
	}

	return nil, nil
}

func (m *MockClient) EditBranchProtection(ctx context.Context, owner, repo, name string, opts EditBranchProtectionOpts) error {
	m.record("EditBranchProtection", owner, repo, name, opts)

	if m.EditBranchProtectionFn != nil {
		return m.EditBranchProtectionFn(ctx, owner, repo, name, opts)
	}

	return nil
}

func (m *MockClient) ListWebhooks(ctx context.Context, owner, repo string) ([]Webhook, error) {
	m.record("ListWebhooks", owner, repo)

	if m.ListWebhooksFn != nil {
		return m.ListWebhooksFn(ctx, owner, repo)
	}

	return nil, nil
}

func (m *MockClient) EditWebhook(ctx context.Context, owner, repo string, id int64, opts EditWebhookOpts) error {
	m.record("EditWebhook", owner, repo, id, opts)

	if m.EditWebhookFn != nil {
		return m.EditWebhookFn(ctx, owner, repo, id, opts)
	}

	return nil
}

func (m *MockClient) CreateWebhook(ctx context.Context, owner, repo string, opts CreateWebhookOpts) error {
	m.record("CreateWebhook", owner, repo, opts)

	if m.CreateWebhookFn != nil {
		return m.CreateWebhookFn(ctx, owner, repo, opts)
	}

	return nil
}

func (m *MockClient) ServerVersion(ctx context.Context) (string, error) {
	m.record("ServerVersion")

	if m.ServerVersionFn != nil {
		return m.ServerVersionFn(ctx)
	}

	return "", nil
}

func (m *MockClient) IsForgejo(ctx context.Context) (bool, error) {
	m.record("IsForgejo")

	if m.IsForgejoFn != nil {
		return m.IsForgejoFn(ctx)
	}

	return false, nil
}

func (m *MockClient) ListIssueDependencies(ctx context.Context, owner, repo string, index int64) ([]Issue, error) {
	m.record("ListIssueDependencies", owner, repo, index)

	if m.ListIssueDependenciesFn != nil {
		return m.ListIssueDependenciesFn(ctx, owner, repo, index)
	}

	return nil, nil
}

func (m *MockClient) GetCollaboratorPermission(ctx context.Context, owner, repo, user string) (string, error) {
	m.record("GetCollaboratorPermission", owner, repo, user)

	if m.GetCollaboratorPermissionFn != nil {
		return m.GetCollaboratorPermissionFn(ctx, owner, repo, user)
	}

	return "", nil
}

func (m *MockClient) ListPRReviews(ctx context.Context, owner, repo string, index int64) ([]Review, error) {
	m.record("ListPRReviews", owner, repo, index)

	if m.ListPRReviewsFn != nil {
		return m.ListPRReviewsFn(ctx, owner, repo, index)
	}

	return nil, nil
}
