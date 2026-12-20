package forge

import (
	"cmp"
	"context"
	"sync"
)

// MockCall records one invocation on a MockForge.
type MockCall struct {
	Method string
	Args   []any
}

// MockForge is a test double for Forge. Each method delegates to the matching
// *Fn field if set, else returns zero value and nil. Safe for concurrent use.
type MockForge struct {
	mu    sync.Mutex
	Calls []MockCall

	KindVal         Kind
	CapabilitiesVal Capabilities

	RepoHTMLURLFn       func(owner, name string) string
	BranchHTMLURLFn     func(owner, name, branch string) string
	ListOpenPRsFn       func(ctx context.Context, owner, name string) ([]PR, error)
	GetPRFn             func(ctx context.Context, owner, name string, number int64) (*PR, error)
	SetMQStatusFn       func(ctx context.Context, owner, name, sha string, st MQStatus) error
	MirrorCheckFn       func(ctx context.Context, owner, name, sha, checkContext string, c Check) error
	GetRequiredChecksFn func(ctx context.Context, owner, name, branch string) ([]string, error)
	GetCheckStatesFn    func(ctx context.Context, owner, name, sha string) (map[string]Check, error)
	CreateMergeBranchFn func(ctx context.Context, owner, name, base, headSHA, branch string) (string, bool, error)
	DeleteBranchFn      func(ctx context.Context, owner, name, branch string) error
	ListBranchesFn      func(ctx context.Context, owner, name string) ([]string, error)
	BuildLinearFn       func(ctx context.Context, owner, repo, base string, picks []Pick, branch string) (string, []MergeStep, error)
	IsUpToDateFn        func(ctx context.Context, owner, name, base, headSHA string) (bool, error)
	CancelAutoMergeFn   func(ctx context.Context, owner, name string, number int64) error
	RemoveLabelFn       func(ctx context.Context, owner, name string, number int64, label string) error
	MergePRFn           func(ctx context.Context, owner, name string, number int64) error
	ResolveStackFn      func(ctx context.Context, owner, name string, number int64) (*Stack, error)
	CommentFn           func(ctx context.Context, owner, name string, number int64, body string) error
	EnsureRepoSetupFn   func(ctx context.Context, owner, name string, cfg SetupConfig) error
	MergeIntoFn         func(ctx context.Context, owner, name, branch, headSHA string) (string, bool, error)
	FastForwardFn       func(ctx context.Context, owner, name, branch, sha string) error
	ClosePRFn           func(ctx context.Context, owner, name string, number int64) error
	MergeHoldFn         func(ctx context.Context, owner, name string, number int64, base string) (string, error)
	ApplyLabelsFn       func(ctx context.Context, owner, name string, number int64, add, remove []string) error
	DeleteLabelFn       func(ctx context.Context, owner, name, label string) error
	ListLabelsFn        func(ctx context.Context, owner, name string) ([]string, error)
	MergeLabelAdderFn   func(ctx context.Context, owner, name string, number int64, label string) (string, bool, error)
	SetRefFn            func(ctx context.Context, owner, name, ref, sha string) error
	DeleteRefFn         func(ctx context.Context, owner, name, ref string) error
	ListRefsFn          func(ctx context.Context, owner, name, prefix string) (map[string]string, error)
}

var (
	_ Forge         = (*MockForge)(nil)
	_ StackResolver = (*MockForge)(nil)
	_ Labeler       = (*MockForge)(nil)
	_ RefKeeper     = (*MockForge)(nil)
	_ LinearBuilder = (*MockForge)(nil)
)

func (m *MockForge) SetRef(ctx context.Context, owner, name, ref, sha string) error {
	m.record("SetRef", owner, name, ref, sha)
	if m.SetRefFn != nil {
		return m.SetRefFn(ctx, owner, name, ref, sha)
	}
	return nil
}

func (m *MockForge) DeleteRef(ctx context.Context, owner, name, ref string) error {
	m.record("DeleteRef", owner, name, ref)
	if m.DeleteRefFn != nil {
		return m.DeleteRefFn(ctx, owner, name, ref)
	}
	return nil
}

func (m *MockForge) ListRefs(ctx context.Context, owner, name, prefix string) (map[string]string, error) {
	m.record("ListRefs", owner, name, prefix)
	if m.ListRefsFn != nil {
		return m.ListRefsFn(ctx, owner, name, prefix)
	}
	return nil, nil
}

func (m *MockForge) RemoveLabel(ctx context.Context, owner, name string, number int64, label string) error {
	m.record("RemoveLabel", owner, name, number, label)
	if m.RemoveLabelFn != nil {
		return m.RemoveLabelFn(ctx, owner, name, number, label)
	}
	return nil
}

func (m *MockForge) ApplyLabels(ctx context.Context, owner, name string, number int64, add, remove []string) error {
	m.record("ApplyLabels", owner, name, number, add, remove)
	if m.ApplyLabelsFn != nil {
		return m.ApplyLabelsFn(ctx, owner, name, number, add, remove)
	}
	return nil
}

func (m *MockForge) DeleteLabel(ctx context.Context, owner, name, label string) error {
	m.record("DeleteLabel", owner, name, label)
	if m.DeleteLabelFn != nil {
		return m.DeleteLabelFn(ctx, owner, name, label)
	}
	return nil
}

func (m *MockForge) ListLabels(ctx context.Context, owner, name string) ([]string, error) {
	m.record("ListLabels", owner, name)
	if m.ListLabelsFn != nil {
		return m.ListLabelsFn(ctx, owner, name)
	}
	return nil, nil
}

func (m *MockForge) MergePR(ctx context.Context, owner, name string, number int64) error {
	m.record("MergePR", owner, name, number)
	if m.MergePRFn != nil {
		return m.MergePRFn(ctx, owner, name, number)
	}
	return nil
}

func (m *MockForge) ResolveStack(ctx context.Context, owner, name string, number int64) (*Stack, error) {
	m.record("ResolveStack", owner, name, number)
	if m.ResolveStackFn != nil {
		return m.ResolveStackFn(ctx, owner, name, number)
	}
	return nil, nil
}

func (m *MockForge) record(method string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Calls = append(m.Calls, MockCall{Method: method, Args: args})
}

// CallsTo returns all recorded calls to method, in order.
func (m *MockForge) CallsTo(method string) []MockCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MockCall
	for _, c := range m.Calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (m *MockForge) Kind() Kind {
	return cmp.Or(m.KindVal, KindGitea)
}

func (m *MockForge) Capabilities() Capabilities {
	return m.CapabilitiesVal
}

func (m *MockForge) RepoHTMLURL(owner, name string) string {
	m.record("RepoHTMLURL", owner, name)
	if m.RepoHTMLURLFn != nil {
		return m.RepoHTMLURLFn(owner, name)
	}
	return ""
}

func (m *MockForge) BranchHTMLURL(owner, name, branch string) string {
	m.record("BranchHTMLURL", owner, name, branch)
	if m.BranchHTMLURLFn != nil {
		return m.BranchHTMLURLFn(owner, name, branch)
	}
	return ""
}

func (m *MockForge) ListOpenPRs(ctx context.Context, owner, name string) ([]PR, error) {
	m.record("ListOpenPRs", owner, name)
	if m.ListOpenPRsFn != nil {
		return m.ListOpenPRsFn(ctx, owner, name)
	}
	return nil, nil
}

func (m *MockForge) GetPR(ctx context.Context, owner, name string, number int64) (*PR, error) {
	m.record("GetPR", owner, name, number)
	if m.GetPRFn != nil {
		return m.GetPRFn(ctx, owner, name, number)
	}
	return nil, nil
}

func (m *MockForge) SetMQStatus(ctx context.Context, owner, name, sha string, st MQStatus) error {
	m.record("SetMQStatus", owner, name, sha, st)
	if m.SetMQStatusFn != nil {
		return m.SetMQStatusFn(ctx, owner, name, sha, st)
	}
	return nil
}

func (m *MockForge) MirrorCheck(ctx context.Context, owner, name, sha, checkContext string, c Check) error {
	m.record("MirrorCheck", owner, name, sha, checkContext, c)
	if m.MirrorCheckFn != nil {
		return m.MirrorCheckFn(ctx, owner, name, sha, checkContext, c)
	}
	return nil
}

func (m *MockForge) GetRequiredChecks(ctx context.Context, owner, name, branch string) ([]string, error) {
	m.record("GetRequiredChecks", owner, name, branch)
	if m.GetRequiredChecksFn != nil {
		return m.GetRequiredChecksFn(ctx, owner, name, branch)
	}
	return nil, nil
}

func (m *MockForge) GetCheckStates(ctx context.Context, owner, name, sha string) (map[string]Check, error) {
	m.record("GetCheckStates", owner, name, sha)
	if m.GetCheckStatesFn != nil {
		return m.GetCheckStatesFn(ctx, owner, name, sha)
	}
	return nil, nil
}

func (m *MockForge) CreateMergeBranch(ctx context.Context, owner, name, base, headSHA, branch string) (string, bool, error) {
	m.record("CreateMergeBranch", owner, name, base, headSHA, branch)
	if m.CreateMergeBranchFn != nil {
		return m.CreateMergeBranchFn(ctx, owner, name, base, headSHA, branch)
	}
	return "", false, nil
}

func (m *MockForge) DeleteBranch(ctx context.Context, owner, name, branch string) error {
	m.record("DeleteBranch", owner, name, branch)
	if m.DeleteBranchFn != nil {
		return m.DeleteBranchFn(ctx, owner, name, branch)
	}
	return nil
}

func (m *MockForge) ListBranches(ctx context.Context, owner, name string) ([]string, error) {
	m.record("ListBranches", owner, name)
	if m.ListBranchesFn != nil {
		return m.ListBranchesFn(ctx, owner, name)
	}
	return nil, nil
}

func (m *MockForge) BuildLinear(ctx context.Context, owner, repo, base string, picks []Pick, branch string) (string, []MergeStep, error) {
	m.record("BuildLinear", owner, repo, base, picks, branch)
	if m.BuildLinearFn != nil {
		return m.BuildLinearFn(ctx, owner, repo, base, picks, branch)
	}
	return "", make([]MergeStep, len(picks)), nil
}

func (m *MockForge) IsUpToDate(ctx context.Context, owner, name, base, headSHA string) (bool, error) {
	m.record("IsUpToDate", owner, name, base, headSHA)
	if m.IsUpToDateFn != nil {
		return m.IsUpToDateFn(ctx, owner, name, base, headSHA)
	}
	return false, nil
}

func (m *MockForge) CancelAutoMerge(ctx context.Context, owner, name string, number int64) error {
	m.record("CancelAutoMerge", owner, name, number)
	if m.CancelAutoMergeFn != nil {
		return m.CancelAutoMergeFn(ctx, owner, name, number)
	}
	return nil
}

func (m *MockForge) Comment(ctx context.Context, owner, name string, number int64, body string) error {
	m.record("Comment", owner, name, number, body)
	if m.CommentFn != nil {
		return m.CommentFn(ctx, owner, name, number, body)
	}
	return nil
}

func (m *MockForge) EnsureRepoSetup(ctx context.Context, owner, name string, cfg SetupConfig) error {
	m.record("EnsureRepoSetup", owner, name, cfg)
	if m.EnsureRepoSetupFn != nil {
		return m.EnsureRepoSetupFn(ctx, owner, name, cfg)
	}
	return nil
}

func (m *MockForge) MergeInto(ctx context.Context, owner, name, branch, headSHA string) (string, bool, error) {
	m.record("MergeInto", owner, name, branch, headSHA)
	if m.MergeIntoFn != nil {
		return m.MergeIntoFn(ctx, owner, name, branch, headSHA)
	}
	return "", false, nil
}

func (m *MockForge) FastForward(ctx context.Context, owner, name, branch, sha string) error {
	m.record("FastForward", owner, name, branch, sha)
	if m.FastForwardFn != nil {
		return m.FastForwardFn(ctx, owner, name, branch, sha)
	}
	return nil
}

func (m *MockForge) ClosePR(ctx context.Context, owner, name string, number int64) error {
	m.record("ClosePR", owner, name, number)
	if m.ClosePRFn != nil {
		return m.ClosePRFn(ctx, owner, name, number)
	}
	return nil
}

func (m *MockForge) MergeHold(ctx context.Context, owner, name string, number int64, base string) (string, error) {
	m.record("MergeHold", owner, name, number, base)
	if m.MergeHoldFn != nil {
		return m.MergeHoldFn(ctx, owner, name, number, base)
	}
	return "", nil
}

func (m *MockForge) MergeLabelAdder(ctx context.Context, owner, name string, number int64, label string) (string, bool, error) {
	m.record("MergeLabelAdder", owner, name, number, label)
	if m.MergeLabelAdderFn != nil {
		return m.MergeLabelAdderFn(ctx, owner, name, number, label)
	}
	return "maintainer", true, nil
}
