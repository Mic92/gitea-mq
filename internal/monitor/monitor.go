// Package monitor evaluates commit status checks on merge branches and
// decides when the head-of-queue PR passes, fails, or times out.
package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gobwas/glob"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/merge"
	"github.com/Mic92/gitea-mq/internal/metrics"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

type Deps struct {
	Forge          forge.Forge
	Queue          *queue.Service
	Owner          string
	Repo           string
	RepoID         int64
	ExternalURL    string
	CheckTimeout   time.Duration
	FallbackChecks []string // from GITEA_MQ_REQUIRED_CHECKS
	MergeLabel     string

	// Batch, when non-nil, intercepts check results for entries that belong
	// to a live batch. The single-PR success/failure handlers are skipped.
	Batch BatchHandler
}

// BatchHandler dispatches a raw check event to the batch engine. Defined
// here so monitor does not import internal/batch (the engine imports monitor
// for ResolveRequiredChecks/EvaluateChecks). The engine mirrors and persists
// the check itself, after its stale-SHA guard, so a late event can neither
// pollute the ledger of a newer build nor reopen a mirror after landing.
type BatchHandler interface {
	HandleCheck(ctx context.Context, entry *pg.QueueEntry, checkCtx string, c forge.Check) error
}

type CheckResult int

const (
	// CheckWaiting means not all required checks have reported yet.
	CheckWaiting CheckResult = iota
	// CheckSuccess means all required checks passed.
	CheckSuccess
	// CheckFailure means at least one required check failed.
	CheckFailure
)

// ResolveRequiredChecks determines which check contexts are required for a
// target branch: forge-reported required checks first, falling back to config,
// then to "any single success suffices" (empty list).
func ResolveRequiredChecks(ctx context.Context, f forge.Forge, owner, repo, targetBranch string, fallback []string) ([]string, error) {
	checks, err := f.GetRequiredChecks(ctx, owner, repo, targetBranch)
	if err != nil {
		return nil, fmt.Errorf("get required checks for %s: %w", targetBranch, err)
	}
	if len(checks) > 0 {
		return checks, nil
	}
	return fallback, nil
}

// EvaluateChecks compares recorded check statuses against required checks.
// Returns CheckSuccess if all required pass, CheckFailure if any required
// failed, CheckWaiting otherwise. The second string is the failed check name,
// and the third is its target URL (both empty when result is not CheckFailure).
//
// If requiredChecks is empty, any single success status is sufficient; if none
// has succeeded but at least one has failed, that failure is reported so the
// queue does not sit until timeout when CI clearly went red.
func EvaluateChecks(statuses []pg.CheckStatus, requiredChecks []string) (CheckResult, string, string) {
	if len(requiredChecks) == 0 {
		var failed *pg.CheckStatus
		for i, s := range statuses {
			if s.State == pg.CheckStateSuccess {
				return CheckSuccess, "", ""
			}
			if failed == nil && (s.State == pg.CheckStateFailure || s.State == pg.CheckStateError) {
				failed = &statuses[i]
			}
		}
		if failed != nil {
			return CheckFailure, failed.Context, failed.TargetUrl
		}
		return CheckWaiting, "", ""
	}

	// A failed required check decides the outcome even while other required
	// checks are still pending, so scan everything before reporting waiting.
	waiting := false
	for _, req := range requiredChecks {
		matched := matchRequired(statuses, req)
		if len(matched) == 0 {
			waiting = true
		}
		for _, cs := range matched {
			switch cs.State {
			case pg.CheckStateFailure, pg.CheckStateError:
				return CheckFailure, cs.Context, cs.TargetUrl
			case pg.CheckStateSuccess:
			default:
				waiting = true
			}
		}
	}
	if waiting {
		return CheckWaiting, "", ""
	}
	return CheckSuccess, "", ""
}

// MissingRequired returns the required check patterns that match no status at
// all. A required check that was never reported (for example a workflow added
// to branch protection after the branch was cut) keeps EvaluateChecks at
// CheckWaiting forever, so callers use this to say which one is absent.
func MissingRequired(statuses []pg.CheckStatus, requiredChecks []string) []string {
	var missing []string
	for _, req := range requiredChecks {
		if len(matchRequired(statuses, req)) == 0 {
			missing = append(missing, req)
		}
	}
	return missing
}

// matchRequired returns the statuses a required check refers to. Gitea and
// Forgejo allow glob patterns in branch protection status_check_contexts;
// an exact name wins over glob interpretation.
func matchRequired(statuses []pg.CheckStatus, required string) []pg.CheckStatus {
	for _, s := range statuses {
		if s.Context == required {
			return []pg.CheckStatus{s}
		}
	}
	g, err := glob.Compile(required)
	if err != nil {
		return nil
	}
	var out []pg.CheckStatus
	for _, s := range statuses {
		if g.Match(s.Context) {
			out = append(out, s)
		}
	}
	return out
}

func CheckTimeout(entry *pg.QueueEntry, timeout time.Duration) bool {
	if !entry.TestingStartedAt.Valid {
		return false
	}
	return time.Since(entry.TestingStartedAt.Time) > timeout
}

// HandleSuccess processes a successful check evaluation for the head-of-queue.
// Sets gitea-mq to success, deletes the merge branch, transitions to success state.
// Does NOT advance — the poller confirms the PR is actually merged first.
func HandleSuccess(ctx context.Context, deps *Deps, entry *pg.QueueEntry) error {
	slog.Info("all checks passed", "pr", entry.PrNumber)

	targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, entry.PrNumber)

	if err := deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, entry.PrHeadSha, forge.MQStatus{
		State: pg.CheckStateSuccess, Description: "Merge queue passed", TargetURL: targetURL,
	}); err != nil {
		return fmt.Errorf("set success status for PR #%d: %w", entry.PrNumber, err)
	}

	merge.CleanupMergeBranch(ctx, deps.Forge, deps.Owner, deps.Repo, entry)

	if err := deps.Queue.UpdateState(ctx, deps.RepoID, entry.PrNumber, pg.EntryStateSuccess); err != nil {
		return fmt.Errorf("update state to success for PR #%d: %w", entry.PrNumber, err)
	}

	// The queue no longer waits for pending merge-branch checks.
	merge.SkipPendingMirroredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrHeadSha)
	return nil
}

func HandleFailure(ctx context.Context, deps *Deps, entry *pg.QueueEntry, failedCheck, targetURL string) error {
	slog.Info("check failed", "pr", entry.PrNumber, "check", failedCheck)

	desc := fmt.Sprintf("Check failed: %s", failedCheck)
	checkRef := failedCheck
	if targetURL != "" {
		checkRef = fmt.Sprintf("[%s](%s)", failedCheck, targetURL)
	}

	return removeFromQueue(ctx, deps, entry, metrics.ReasonCheckFailed, pg.CheckStateFailure, desc,
		fmt.Sprintf("❌ Removed from merge queue: Check failed: %s", checkRef))
}

func HandleTimeout(ctx context.Context, deps *Deps, entry *pg.QueueEntry) error {
	slog.Info("check timeout exceeded", "pr", entry.PrNumber)

	return removeFromQueue(ctx, deps, entry, metrics.ReasonTimeout, pg.CheckStateError, "Check timeout exceeded",
		"⏰ Removed from merge queue: check timeout exceeded. Required checks did not complete in time.")
}

func removeFromQueue(ctx context.Context, deps *Deps, entry *pg.QueueEntry, reason metrics.Reason, statusState pg.CheckState, statusDesc, comment string) error {
	targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, entry.PrNumber)
	if err := deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, entry.PrHeadSha, forge.MQStatus{
		State: statusState, Description: statusDesc, TargetURL: targetURL,
	}); err != nil {
		slog.Warn("failed to set status", "pr", entry.PrNumber, "error", err)
	}

	if err := forge.CancelMergeIntent(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrNumber, deps.MergeLabel); err != nil {
		slog.Warn("failed to cancel merge intent", "pr", entry.PrNumber, "error", err)
	}

	if err := deps.Forge.Comment(ctx, deps.Owner, deps.Repo, entry.PrNumber, comment); err != nil {
		slog.Warn("failed to post comment", "pr", entry.PrNumber, "error", err)
	}

	merge.CleanupMergeBranch(ctx, deps.Forge, deps.Owner, deps.Repo, entry)

	if err := deps.Queue.Dequeue(ctx, deps.RepoID, entry.PrNumber); err != nil {
		return err
	}
	metrics.Dequeued(deps.Forge.Kind(), deps.Owner, deps.Repo, entry, reason)
	merge.SkipPendingMirroredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrHeadSha)

	return nil
}

// ApplyCheck mirrors an external merge-branch check onto the PR head and feeds
// it to the monitor. Shared by the webhook handler (Gitea status events) and
// the poller's status poll (Forgejo, which has no status webhook).
func ApplyCheck(ctx context.Context, deps *Deps, entry *pg.QueueEntry, checkCtx string, c forge.Check) error {
	if deps.Batch != nil && entry.ActiveBatchID.Valid {
		return deps.Batch.HandleCheck(ctx, entry, checkCtx, c)
	}
	MirrorCheck(ctx, deps.Forge, deps.Owner, deps.Repo, entry, checkCtx, c)
	return ProcessCheckStatus(ctx, deps, entry, checkCtx, c.State, c.TargetURL)
}

// MirrorCheck copies a merge-branch check onto the PR head under the
// gitea-mq/ prefix.
func MirrorCheck(ctx context.Context, f forge.Forge, owner, repo string, entry *pg.QueueEntry, checkCtx string, c forge.Check) {
	mirrorCtx := forge.MirrorContextPrefix + checkCtx
	if err := f.MirrorCheck(ctx, owner, repo, entry.PrHeadSha, mirrorCtx, c); err != nil {
		slog.Warn("failed to mirror status to PR head", "pr", entry.PrNumber, "context", mirrorCtx, "err", err)
	}
}

// ProcessCheckStatus is the main entry point called when a webhook delivers
// a commit status event for a merge branch. It records the status, evaluates
// checks, and triggers success/failure handling as appropriate.
func ProcessCheckStatus(ctx context.Context, deps *Deps, entry *pg.QueueEntry, checkContext string, checkState pg.CheckState, targetURL string) error {
	if err := deps.Queue.SaveCheckStatus(ctx, entry.ID, checkContext, checkState, targetURL); err != nil {
		return fmt.Errorf("save check status for PR #%d: %w", entry.PrNumber, err)
	}

	requiredChecks, err := ResolveRequiredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, entry.TargetBranch, deps.FallbackChecks)
	if err != nil {
		return fmt.Errorf("resolve required checks: %w", err)
	}

	statuses, err := deps.Queue.GetCheckStatuses(ctx, entry.ID)
	if err != nil {
		return fmt.Errorf("get check statuses for PR #%d: %w", entry.PrNumber, err)
	}

	result, failedCheck, failedURL := EvaluateChecks(statuses, requiredChecks)

	switch result {
	case CheckSuccess:
		return HandleSuccess(ctx, deps, entry)
	case CheckFailure:
		return HandleFailure(ctx, deps, entry, failedCheck, failedURL)
	case CheckWaiting:
		if CheckTimeout(entry, deps.CheckTimeout) {
			return HandleTimeout(ctx, deps, entry)
		}
	}

	return nil
}
