// Package forge defines a forge-agnostic interface for repo, PR, status,
// branch, comment and setup operations. Concrete implementations live in
// sibling packages (internal/gitea, internal/github).
package forge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Mic92/gitea-mq/internal/store/pg"
)

// ErrNotFastForward is returned by FastForward when sha is not a descendant
// of the branch's current tip. Callers treat it as "target moved, rebuild".
var ErrNotFastForward = errors.New("forge: not a fast-forward")

// PushDeniedError is returned by FastForward when the push is rejected by
// branch protection / ruleset. Carries the forge's message so the user gets
// an actionable hint (e.g. which whitelist to add the token user to).
type PushDeniedError struct {
	Branch  string
	Message string
}

// MergeStep is the per-head outcome of a StackMerges call.
type MergeStep struct {
	Conflict bool
	Err      error // non-conflict failure for this head; the stacker continues
}

// MergeStacker is optionally implemented by a Forge that can build a stack of
// merge commits in one repository checkout. The batch engine type-asserts for
// it and falls back to CreateMergeBranch + MergeInto otherwise. A returned
// error is a whole-operation failure (clone/push); per-head outcomes are in
// steps. tip is the branch SHA after the last successful merge, or "" when
// every head conflicted/failed.
type MergeStacker interface {
	StackMerges(ctx context.Context, owner, repo, base string, heads []string, branch string) (tip string, steps []MergeStep, err error)
}

// Pick is one PR replayed onto a linear batch branch.
type Pick struct {
	Head   string
	Number int64
	Title  string
}

// LinearBuilder is optionally implemented by forges that can build a batch
// branch as one commit per PR on top of base, with no merge commits, pushed
// once. A PR of one commit keeps its author, date and message; a longer one is
// squashed under its title. Per-PR outcomes are in steps; err is a
// whole-operation failure, *PushDeniedError when the forge refused the pushed
// commits (e.g. a token without permission for a file they touch).
type LinearBuilder interface {
	BuildLinear(ctx context.Context, owner, repo, base string, picks []Pick, branch string) (tip string, steps []MergeStep, err error)
}

func (e *PushDeniedError) Error() string {
	return fmt.Sprintf("forge: push to %s denied: %s", e.Branch, e.Message)
}

// Kind identifies the hosting forge of a repository.
type Kind string

const (
	KindGitea  Kind = "gitea"
	KindGithub Kind = "github"
)

const (
	MQContext           = "gitea-mq"
	MirrorContextPrefix = MQContext + "/"
)

// IsOwnContext recognises statuses gitea-mq itself produced so callers can
// drop them before they feed back into the monitor.
func IsOwnContext(ctx string) bool {
	return ctx == MQContext || strings.HasPrefix(ctx, MirrorContextPrefix)
}

// DashboardPRURL builds the gitea-mq dashboard link for a PR. It is the
// target_url of every MQStatus so users land on the queue page from the
// forge's check UI.
func DashboardPRURL(base string, kind Kind, owner, repo string, n int64) string {
	return fmt.Sprintf("%s/repo/%s/%s/%s/pr/%d", strings.TrimRight(base, "/"), kind, owner, repo, n)
}

// Valid reports whether k is a known forge kind.
func (k Kind) Valid() bool {
	switch k {
	case KindGitea, KindGithub:
		return true
	}
	return false
}

// RepoRef identifies a repository on a specific forge.
type RepoRef struct {
	Forge Kind
	Owner string
	Name  string
}

// String returns the canonical "<forge>:<owner>/<name>" form.
func (r RepoRef) String() string {
	return string(r.Forge) + ":" + r.Owner + "/" + r.Name
}

// ParseRepoRef parses a "<forge>:<owner>/<name>" string.
// Returns false on invalid format or unknown forge kind.
func ParseRepoRef(s string) (RepoRef, bool) {
	forge, rest, ok := strings.Cut(s, ":")
	if !ok {
		return RepoRef{}, false
	}
	k := Kind(forge)
	if !k.Valid() {
		return RepoRef{}, false
	}
	owner, name, ok := strings.Cut(rest, "/")
	if !ok || owner == "" || name == "" {
		return RepoRef{}, false
	}
	return RepoRef{Forge: k, Owner: owner, Name: name}, true
}

// PR is a forge-agnostic pull request.
//
// AutoMergeEnabled normalises forge-specific signals (Gitea timeline comments,
// GitHub auto_merge field) so callers do not handle forge internals.
type PR struct {
	Number           int64
	Title            string
	State            string // "open", "closed"
	Merged           bool
	AuthorLogin      string
	HeadBranch       string
	HeadSHA          string
	BaseBranch       string
	HTMLURL          string
	AutoMergeEnabled bool
	Labels           []string
	Draft            bool
	// MergeableState is the forge's own verdict on whether the PR can merge
	// now (GitHub's mergeable_state: "clean", "blocked", "dirty", ...); empty
	// when the forge does not report one.
	MergeableState string
}

// HasLabel reports whether the PR carries the given label (case-insensitive,
// matching forge semantics).
func (p *PR) HasLabel(name string) bool {
	if name == "" {
		return false
	}
	for _, l := range p.Labels {
		if strings.EqualFold(l, name) {
			return true
		}
	}
	return false
}

type StackPR struct {
	Number  int64
	HeadSHA string
	Merged  bool
}

// Stack is an ordered (bottom→top) chain of stacked PRs targeting BaseBranch.
type Stack struct {
	BaseBranch string
	PRs        []StackPR
}

// MembersUpTo returns the members up to and including number, and whether
// number is part of the stack.
func (s *Stack) MembersUpTo(number int64) ([]StackPR, bool) {
	for i, p := range s.PRs {
		if p.Number == number {
			return s.PRs[:i+1], true
		}
	}
	return nil, false
}

// StackResolver is optionally implemented by forges with native stacked-PR
// support (GitHub). ResolveStack returns nil (no error) when the PR is not
// part of a stack or the feature is unavailable.
type StackResolver interface {
	ResolveStack(ctx context.Context, owner, name string, number int64) (*Stack, error)
}

// ResolveStack looks up the PR's stack when the forge supports stacks.
func ResolveStack(ctx context.Context, f Forge, owner, name string, number int64) (*Stack, error) {
	sr, ok := f.(StackResolver)
	if !ok {
		return nil, nil
	}
	return sr.ResolveStack(ctx, owner, name, number)
}

// MergeBlockerFinder is optionally implemented by forges that can say why a
// PR cannot merge into base right now (GitHub). It returns short reasons per
// PR number, e.g. "2 unresolved review threads"; a mergeable PR has none. The
// gitea-mq status itself is never a blocker: it is pending by design.
type MergeBlockerFinder interface {
	MergeBlockers(ctx context.Context, owner, name, base string, numbers []int64) (map[int64][]string, error)
}

// MergeBlockers returns none for forges that cannot tell.
func MergeBlockers(ctx context.Context, f Forge, owner, name, base string, numbers []int64) (map[int64][]string, error) {
	mb, ok := f.(MergeBlockerFinder)
	if !ok || len(numbers) == 0 {
		return nil, nil
	}
	return mb.MergeBlockers(ctx, owner, name, base, numbers)
}

// Results of a merge the forge runs in the background.
const (
	MergePending  = "pending"
	MergeMerged   = "merged"
	MergeEnqueued = "enqueued"
	MergeFailed   = "failed"
)

// MergeResult is the forge's verdict on a background merge: one of the
// Merge* statuses, with the forge's message (the failure reason when failed).
type MergeResult struct {
	Status  string
	Message string
}

// MergeResulter is optionally implemented by forges whose MergePR runs in the
// background (GitHub merge-async), where repository rules are evaluated after
// the request was accepted. LastMergeResult reads the result of the last merge
// gitea-mq requested for the PR; nil when none is known.
type MergeResulter interface {
	LastMergeResult(ctx context.Context, owner, name string, number int64) (*MergeResult, error)
}

// CancelMergeIntent withdraws whatever signal put the PR into the queue:
// forge-native automerge and, when configured, the merge label.
func CancelMergeIntent(ctx context.Context, f Forge, owner, name string, number int64, mergeLabel string) error {
	err := f.CancelAutoMerge(ctx, owner, name, number)
	if mergeLabel != "" {
		if lerr := f.RemoveLabel(ctx, owner, name, number, mergeLabel); lerr != nil && err == nil {
			err = lerr
		}
	}
	return err
}

// MQStatus is the lifecycle state reported by gitea-mq for a head SHA.
type MQStatus struct {
	State       CheckState
	Description string
	TargetURL   string
}

// CheckState aliases pg.CheckState so callers do not import the store package.
type CheckState = pg.CheckState

// ParseCheckState folds a forge status string to a CheckState. Gitea's
// "warning"/"skipped" are treated as success; GitHub's vocabulary is a subset.
func ParseCheckState(s string) CheckState {
	switch s {
	case "success", "warning", "skipped":
		return pg.CheckStateSuccess
	case "failure":
		return pg.CheckStateFailure
	case "error":
		return pg.CheckStateError
	default:
		return pg.CheckStatePending
	}
}

// Check is a single context's status as reported by GetCheckStates.
// Description and TargetURL are passed through so callers can implement
// status mirroring and stale-mirror cleanup without forge-specific code.
type Check struct {
	State       CheckState
	Description string
	TargetURL   string
}

// SetupConfig holds inputs to EnsureRepoSetup.
type SetupConfig struct {
	// ExternalURL is the public base URL of the gitea-mq instance. Used by
	// Gitea for webhook URL construction and as the dashboard link target.
	ExternalURL string
	// WebhookSecret is the shared secret for Gitea webhook signatures.
	// Ignored by GitHub adapters (App webhook is configured out-of-band).
	WebhookSecret string
}

// Capabilities lets callers branch on forge features instead of on Kind.
type Capabilities struct {
	// StatusWebhook: forge delivers commit-status/check-run results via
	// webhooks. Without it CI results must be polled, so idle gating is
	// unsafe.
	StatusWebhook bool
}

// Forge abstracts all operations gitea-mq performs against a hosting forge.
type Forge interface {
	Kind() Kind
	Capabilities() Capabilities
	RepoHTMLURL(owner, name string) string
	BranchHTMLURL(owner, name, branch string) string

	ListOpenPRs(ctx context.Context, owner, name string) ([]PR, error)
	GetPR(ctx context.Context, owner, name string, number int64) (*PR, error)

	SetMQStatus(ctx context.Context, owner, name, sha string, st MQStatus) error
	// MirrorCheck posts a status/check with an arbitrary context name on sha,
	// used to surface merge-branch CI results on the PR head.
	MirrorCheck(ctx context.Context, owner, name, sha, checkContext string, c Check) error
	GetRequiredChecks(ctx context.Context, owner, name, branch string) ([]string, error)
	GetCheckStates(ctx context.Context, owner, name, sha string) (map[string]Check, error)

	// CreateMergeBranch creates branch at base's tip and merges headSHA into it.
	// conflict=true (err=nil) indicates the merge could not complete.
	CreateMergeBranch(ctx context.Context, owner, name, base, headSHA, branch string) (sha string, conflict bool, err error)
	DeleteBranch(ctx context.Context, owner, name, branch string) error
	ListBranches(ctx context.Context, owner, name string) ([]string, error)
	// BranchSHA returns the commit branch points at, read from the forge.
	BranchSHA(ctx context.Context, owner, name, branch string) (string, error)
	// IsUpToDate reports whether headSHA already contains the tip of base
	// (i.e. merging base into head would be a no-op).
	IsUpToDate(ctx context.Context, owner, name, base, headSHA string) (bool, error)

	CancelAutoMerge(ctx context.Context, owner, name string, number int64) error
	// RemoveLabel removes a label from a PR; a missing label is not an error.
	// MergeLabelAdder returns who last added label and whether they may merge.
	MergeLabelAdder(ctx context.Context, owner, name string, number int64, label string) (login string, canMerge bool, err error)
	RemoveLabel(ctx context.Context, owner, name string, number int64, label string) error
	// MergePR merges the PR (on GitHub: the whole stack up to and including
	// it, atomically). May complete asynchronously; callers observe the
	// PR's merged state.
	MergePR(ctx context.Context, owner, name string, number int64) error
	Comment(ctx context.Context, owner, name string, number int64, body string) error

	EnsureRepoSetup(ctx context.Context, owner, name string, cfg SetupConfig) error

	// MergeInto merges headSHA into an existing branch and returns the new
	// tip. conflict=true (err=nil) on merge conflict. Used to stack batch
	// members onto the batch branch after CreateMergeBranch seeded it.
	MergeInto(ctx context.Context, owner, name, branch, headSHA string) (sha string, conflict bool, err error)

	// FastForward updates branch to sha without force. Returns
	// ErrNotFastForward when sha is not a descendant of the current tip,
	// *PushDeniedError when branch protection rejects the push.
	FastForward(ctx context.Context, owner, name, branch, sha string) error

	// ClosePR closes an open PR without merging. Idempotent on
	// already-closed/merged.
	ClosePR(ctx context.Context, owner, name string, number int64) error
}

// UnknownForgeError is returned by Set.For when no adapter is registered for
// a ref's forge kind.
type UnknownForgeError struct {
	Kind Kind
}

func (e *UnknownForgeError) Error() string {
	return fmt.Sprintf("forge: no adapter registered for kind %q", e.Kind)
}

// Dependency is an open issue or PR that another PR is blocked by.
type Dependency struct {
	Repo   string // "owner/name"; empty means the PR's own repository
	Number int64
}

// Ref renders "#N" in the PR's own repository, "owner/name#N" elsewhere.
func (d Dependency) Ref(owner, name string) string {
	if d.Repo == "" || strings.EqualFold(d.Repo, owner+"/"+name) {
		return fmt.Sprintf("#%d", d.Number)
	}
	return fmt.Sprintf("%s#%d", d.Repo, d.Number)
}

// DependencyRefs joins the refs of deps, e.g. "#12, #15".
func DependencyRefs(deps []Dependency, owner, name string) string {
	refs := make([]string, len(deps))
	for i, d := range deps {
		refs[i] = d.Ref(owner, name)
	}
	return strings.Join(refs, ", ")
}

// DependencyResolver is optionally implemented by forges with native issue
// dependencies (Gitea). Closed dependencies no longer block.
type DependencyResolver interface {
	OpenDependencies(ctx context.Context, owner, name string, number int64) ([]Dependency, error)
}

// OpenDependencies returns none for forges without dependency support.
func OpenDependencies(ctx context.Context, f Forge, owner, name string, number int64) ([]Dependency, error) {
	dr, ok := f.(DependencyResolver)
	if !ok {
		return nil, nil
	}
	return dr.OpenDependencies(ctx, owner, name, number)
}

// BlockedStatus is the MQ status description of a PR held back by open
// dependencies.
func BlockedStatus(deps []Dependency, owner, name string) string {
	return "Blocked by open dependency " + DependencyRefs(deps, owner, name)
}

// BlockedComment explains why a queued PR left the queue with its merge intent
// intact.
func BlockedComment(deps []Dependency, owner, name string) string {
	return fmt.Sprintf("⏸️ Removed from merge queue: this PR depends on %s, which is still open. "+
		"The merge stays scheduled: the PR re-enters the queue on its own once that is closed.",
		DependencyRefs(deps, owner, name))
}
