// Package poller reconciles the queue with the forge: it discovers PRs with
// auto-merge enabled, enqueues them once their own CI is green, and removes
// queued PRs that were merged/closed/retargeted/pushed/cancelled.
package poller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/logutil"
	"github.com/Mic92/gitea-mq/internal/merge"
	"github.com/Mic92/gitea-mq/internal/metrics"
	"github.com/Mic92/gitea-mq/internal/monitor"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
	"github.com/jackc/pgx/v5/pgtype"
)

type Deps struct {
	Forge  forge.Forge
	Queue  *queue.Service
	RepoID int64
	Owner  string
	Repo   string
	// Trigger fires an immediate reconcile, used by webhooks so PR-level
	// events are reflected without waiting for the poll interval.
	Trigger <-chan struct{}
	// ExternalURL is the dashboard base URL for status target_url.
	ExternalURL string
	// FallbackChecks gates enqueue when branch protection lists none.
	FallbackChecks []string
	// TargetBranches limits new admission to exact PR base and queue target names.
	TargetBranches []string
	// MergeLabel enqueues labeled PRs (stack-aware on GitHub); empty disables.
	MergeLabel string
	// PriorityLabel sorts queued PRs carrying it ahead of others; empty disables.
	PriorityLabel string
	// SuccessTimeout is how long a PR may sit in "success" without merging
	// before we assume the forge's auto-merge failed.
	SuccessTimeout time.Duration
	// SkipQueueIfUpToDate skips the merge-branch CI run when the head PR
	// already contains the target tip: its own green CI covered the same tree.
	SkipQueueIfUpToDate bool
	// CheckTimeout is how long a PR may sit in "testing" without a check
	// status before we abandon it. Without this, a CI server that loses a
	// build (e.g. a restart) leaves the head-of-queue stuck forever since
	// the timeout in monitor.ProcessCheckStatus only runs on webhooks.
	CheckTimeout time.Duration
	// Batch enables bors-style batching when non-nil. The legacy single-PR
	// path is taken when nil so BATCH_MAX=1 stays byte-for-byte unchanged.
	Batch *batch.Engine
	// IdleGating lets the periodic reconcile skip repos with no live queue
	// work. Safe only on forges that deliver CI status via webhooks (GitHub,
	// Gitea >= 1.24); must stay false for forges that need status polling.
	IdleGating bool
	// Now overrides the wall clock in timeout checks; nil means time.Now.
	// Tests use it instead of sleeping past real timeouts.
	Now func() time.Time
	// Ticks replaces Run's periodic ticker when non-nil so tests can drive
	// polls deterministically.
	Ticks <-chan time.Time
	// TickDone, when non-nil, is signalled after each trigger/tick has been
	// fully handled, letting tests sequence polls without sleeping.
	TickDone chan<- struct{}

	// LabelPrefix enables queue state labels (e.g. "mq/"); empty disables.
	LabelPrefix string

	// labelsDisabled is set once the forge refuses label writes.
	labelsDisabled bool
	// stateLabels maps PR number to the label we set, for cleanup after it leaves the open list.
	stateLabels map[int64]string
	// batchLabels are batch labels the repo may still have. A landed batch has no open PR left to find its label on.
	batchLabels map[string]bool
	// batchLabelsListed: the repo's labels were read once, for batches that ended before this process started.
	batchLabelsListed bool
	// hintedSHAs dedupes stack-hint statuses per head SHA.
	hintedSHAs map[string]bool
	// blockedStatus: head SHA -> last "blocked"/"draft" description posted.
	blockedStatus map[string]string
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

type PollResult struct {
	Enqueued []int64
	Dequeued []int64
	Advanced []int64
	Errors   []error
	Paused   bool // forge unreachable
}

type removeOpts struct {
	reason       metrics.Reason
	cancelIntent bool
	comment      string
	advance      bool
	logMsg       string
	logAttrs     []any
}

func removePR(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry, opts removeOpts) error {
	if err := deps.Queue.Dequeue(ctx, deps.RepoID, entry.PrNumber); err != nil {
		return err
	}
	metrics.Dequeued(deps.Forge.Kind(), deps.Owner, deps.Repo, entry, opts.reason)
	merge.SkipPendingMirroredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrHeadSha)

	if opts.cancelIntent {
		logutil.WarnIfErr(forge.CancelMergeIntent(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrNumber, deps.MergeLabel), "cancel merge intent failed", "pr", entry.PrNumber)
	}
	if opts.comment != "" {
		logutil.WarnIfErr(deps.Forge.Comment(ctx, deps.Owner, deps.Repo, entry.PrNumber, opts.comment), "post comment failed", "pr", entry.PrNumber)
	}
	// The batch engine owns gitea-mq/batch/<id>; deleting it here can race a
	// concurrent Build and cause MergeInto to fail with wrong attribution.
	if !entry.ActiveBatchID.Valid {
		merge.CleanupMergeBranch(ctx, deps.Forge, deps.Owner, deps.Repo, entry)
	}

	result.Dequeued = append(result.Dequeued, entry.PrNumber)
	if opts.advance {
		result.Advanced = append(result.Advanced, entry.PrNumber)
	}

	slog.Info(opts.logMsg, append([]any{"pr", entry.PrNumber}, opts.logAttrs...)...)
	return nil
}

// removeEntry drops the entry from the queue and lets the batch engine rebuild
// or cancel a batch it was a member of.
func removeEntry(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry, opts removeOpts) {
	if err := removePR(ctx, deps, result, entry, opts); err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("dequeue %s PR #%d: %w", opts.reason, entry.PrNumber, err))
	}
	if entry.ActiveBatchID.Valid && deps.Batch != nil {
		if err := deps.Batch.OnMemberRemoved(ctx, entry.TargetBranch, entry.ActiveBatchID.Int64, entry.ID); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("batch member removed PR #%d: %w", entry.PrNumber, err))
		}
	}
}

func (deps *Deps) isPriority(pr *forge.PR) bool {
	return deps.PriorityLabel != "" && pr.HasLabel(deps.PriorityLabel)
}

// prCheckResult evaluates the PR's own head-commit checks against the
// required checks. Reports CheckSuccess when no CI is configured at all.
func prCheckResult(ctx context.Context, deps *Deps, pr *forge.PR, targetBranch string) (monitor.CheckResult, error) {
	requiredChecks, err := monitor.ResolveRequiredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, targetBranch, deps.FallbackChecks)
	if err != nil {
		return monitor.CheckWaiting, fmt.Errorf("resolve required checks for PR #%d: %w", pr.Number, err)
	}
	return headCheckResult(ctx, deps, pr, requiredChecks)
}

// headCheckResult is prCheckResult with the required checks already resolved.
func headCheckResult(ctx context.Context, deps *Deps, pr *forge.PR, requiredChecks []string) (monitor.CheckResult, error) {
	checks, err := deps.Forge.GetCheckStates(ctx, deps.Owner, deps.Repo, pr.HeadSHA)
	if err != nil {
		return monitor.CheckWaiting, fmt.Errorf("get check states for PR #%d: %w", pr.Number, err)
	}

	// gitea-mq/* mirrors are our own output, not external CI.
	var externalStatuses []pg.CheckStatus
	for ctxName, c := range checks {
		if forge.IsOwnContext(ctxName) {
			continue
		}
		externalStatuses = append(externalStatuses, pg.CheckStatus{Context: ctxName, State: c.State})
	}

	if len(requiredChecks) == 0 && len(externalStatuses) == 0 {
		return monitor.CheckSuccess, nil
	}

	res, _, _ := monitor.EvaluateChecks(externalStatuses, requiredChecks)
	return res, nil
}

// PollOnce runs a single reconcile cycle for one repository.
func PollOnce(ctx context.Context, deps *Deps) (*PollResult, error) {
	result := &PollResult{}

	openPRs, err := deps.Forge.ListOpenPRs(ctx, deps.Owner, deps.Repo)
	if err != nil {
		return &PollResult{Paused: true, Errors: []error{err}}, nil
	}

	openPRMap := make(map[int64]*forge.PR, len(openPRs))
	for i := range openPRs {
		openPRMap[openPRs[i].Number] = &openPRs[i]
	}

	enqueueAutoMergePRs(ctx, deps, result, openPRs)
	enqueueLabeledPRs(ctx, deps, result, openPRs)
	hintStackedPRs(ctx, deps, openPRs)
	reconcileEntries(ctx, deps, result, openPRMap)
	startQueuedHeads(ctx, deps, result)
	pollMergeBranchChecks(ctx, deps, result)
	syncStateLabels(ctx, deps, result, openPRs)

	return result, nil
}

// monitorDeps adapts the poller's Deps into the monitor's Deps.
func monitorDeps(deps *Deps) *monitor.Deps {
	m := &monitor.Deps{
		Forge:          deps.Forge,
		Queue:          deps.Queue,
		Owner:          deps.Owner,
		Repo:           deps.Repo,
		RepoID:         deps.RepoID,
		ExternalURL:    deps.ExternalURL,
		CheckTimeout:   deps.CheckTimeout,
		FallbackChecks: deps.FallbackChecks,
		MergeLabel:     deps.MergeLabel,
	}
	if deps.Batch.Enabled() {
		m.Batch = deps.Batch
	}
	return m
}

// pollMergeBranchChecks feeds each testing entry's merge-branch commit
// statuses to the monitor, covering forges without a status webhook and
// missed webhook deliveries.
func pollMergeBranchChecks(ctx context.Context, deps *Deps, result *PollResult) {
	activeEntries, err := deps.Queue.ListActiveEntries(ctx, deps.RepoID)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("list active entries for check poll: %w", err))
		return
	}

	mDeps := monitorDeps(deps)

	// Batches are driven from the row's BranchSha so we never feed checks for
	// a stale entry SHA back into the engine after a rebuild. This loop is
	// also the timeout safety net when CI never reports.
	if deps.Batch.Enabled() {
		bs, err := deps.Queue.ListLiveBatches(ctx, deps.RepoID)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("list live batches: %w", err))
		}
		for i := range bs {
			b := &bs[i]
			if b.State != pg.BatchStateTesting || len(b.CurrentIds) == 0 {
				continue
			}
			if batch.TimedOut(b, deps.CheckTimeout) {
				if err := deps.Batch.HandleTimeout(ctx, b.TargetBranch, b.ID); err != nil {
					result.Errors = append(result.Errors, fmt.Errorf("batch #%d timeout: %w", b.ID, err))
				}
				continue
			}
			rep, err := deps.Queue.GetEntriesByIDs(ctx, b.CurrentIds[:1])
			if err != nil || len(rep) == 0 {
				continue
			}
			// rep may have been re-stamped by a concurrent rebuild; the SHA we
			// fetch checks for is the one HandleCheck must guard on.
			rep[0].MergeBranchSha = b.BranchSha
			checks, err := deps.Forge.GetCheckStates(ctx, deps.Owner, deps.Repo, b.BranchSha.String)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("get batch #%d checks: %w", b.ID, err))
				continue
			}
			for ctxName, c := range checks {
				if forge.IsOwnContext(ctxName) {
					continue
				}
				if err := monitor.ApplyCheck(ctx, mDeps, &rep[0], ctxName, c); err != nil {
					result.Errors = append(result.Errors, fmt.Errorf("process batch #%d check: %w", b.ID, err))
				}
			}
		}
	}

	for i := range activeEntries {
		entry := &activeEntries[i]
		// Batch members are handled by the per-batch loop above; the
		// snapshot's merge_branch_sha may be stale here.
		if entry.ActiveBatchID.Valid {
			continue
		}
		if entry.State != pg.EntryStateTesting || !entry.MergeBranchSha.Valid {
			continue
		}

		checks, err := deps.Forge.GetCheckStates(ctx, deps.Owner, deps.Repo, entry.MergeBranchSha.String)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("get merge branch checks for PR #%d: %w", entry.PrNumber, err))
			continue
		}

		for ctxName, c := range checks {
			// gitea-mq/* mirrors are our own output, not external CI.
			if forge.IsOwnContext(ctxName) {
				continue
			}
			if err := monitor.ApplyCheck(ctx, mDeps, entry, ctxName, c); err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("process merge branch check for PR #%d: %w", entry.PrNumber, err))
			}
		}
	}
}

// enqueueAutoMergePRs adds open PRs that have auto-merge enabled and green CI
// to the queue if they are not already tracked.
func enqueueAutoMergePRs(ctx context.Context, deps *Deps, result *PollResult, openPRs []forge.PR) {
	for i := range openPRs {
		pr := &openPRs[i]
		if !pr.AutoMergeEnabled {
			continue
		}

		existing, err := deps.Queue.GetEntry(ctx, deps.RepoID, pr.Number)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("check queue for PR #%d: %w", pr.Number, err))
			continue
		}
		if existing != nil {
			continue
		}

		enqueuePR(ctx, deps, result, pr, pr.BaseBranch, "automerge detection")
	}
}

const draftStatus = "Draft PR: mark it ready for review to enter the queue"

// enqueuePR adds a PR to the queue for targetBranch once its own CI is green.
func enqueuePR(ctx context.Context, deps *Deps, result *PollResult, pr *forge.PR, targetBranch, source string) {
	if len(deps.TargetBranches) > 0 && (!slices.Contains(deps.TargetBranches, pr.BaseBranch) || !slices.Contains(deps.TargetBranches, targetBranch)) {
		markWaiting(ctx, deps, pr.Number, pr.HeadSHA, "Target branch is not admitted by this queue")
		return
	}
	if pr.Draft {
		markWaiting(ctx, deps, pr.Number, pr.HeadSHA, draftStatus)
		return
	}

	res, err := prCheckResult(ctx, deps, pr, targetBranch)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("check CI status for PR #%d: %w", pr.Number, err))
		return
	}
	if res != monitor.CheckSuccess {
		if res == monitor.CheckWaiting {
			markMissingRequired(ctx, deps, pr, targetBranch)
		}
		return
	}

	// Batches fast-forward the target, which skips the forge's dependency
	// check. Merge intent stays, so the PR is picked up once they close.
	blockers, err := forge.OpenDependencies(ctx, deps.Forge, deps.Owner, deps.Repo, pr.Number)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("check dependencies of PR #%d: %w", pr.Number, err))
		return
	}
	if len(blockers) > 0 {
		markBlocked(ctx, deps, pr.Number, pr.HeadSHA, blockers)
		return
	}

	enqResult, err := deps.Queue.Enqueue(ctx, deps.RepoID, pr.Number, pr.HeadSHA, targetBranch, deps.isPriority(pr), pr.AuthorLogin, pr.Title)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("enqueue PR #%d: %w", pr.Number, err))
		return
	}

	if enqResult.IsNew {
		delete(deps.blockedStatus, pr.HeadSHA)
		desc := fmt.Sprintf("Queued (position #%d)", enqResult.Position)
		targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, pr.Number)
		if err := deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, pr.HeadSHA, forge.MQStatus{
			State: pg.CheckStatePending, Description: desc, TargetURL: targetURL,
		}); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("set pending status for PR #%d: %w", pr.Number, err))
		}

		result.Enqueued = append(result.Enqueued, pr.Number)
		metrics.Enqueued(deps.Forge.Kind(), deps.Owner, deps.Repo)
		slog.Info("enqueued PR from "+source, "pr", pr.Number, "position", enqResult.Position)
	}
}

// enqueueLabeledPRs adds open PRs carrying the merge label. For stacked PRs
// the queue target is the stack's base branch, not the parent PR's branch.
func enqueueLabeledPRs(ctx context.Context, deps *Deps, result *PollResult, openPRs []forge.PR) {
	if deps.MergeLabel == "" {
		return
	}
	for i := range openPRs {
		pr := &openPRs[i]
		if !pr.HasLabel(deps.MergeLabel) {
			continue
		}

		existing, err := deps.Queue.GetEntry(ctx, deps.RepoID, pr.Number)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("check queue for PR #%d: %w", pr.Number, err))
			continue
		}
		if existing != nil {
			continue
		}

		login, canMerge, err := deps.Forge.MergeLabelAdder(ctx, deps.Owner, deps.Repo, pr.Number, deps.MergeLabel)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("check who labeled PR #%d: %w", pr.Number, err))
			continue
		}
		if !canMerge {
			rejectMergeLabel(ctx, deps, result, pr.Number, login)
			continue
		}

		// A stack top stays open and labeled while the forge merges it.
		if deps.Batch.RecentlyLanded(pr.Number, pr.HeadSHA) {
			continue
		}

		stack, err := labeledStack(ctx, deps, pr)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("resolve stack for PR #%d: %w", pr.Number, err))
			continue
		}
		target := pr.BaseBranch
		if stack != nil {
			target = stack.BaseBranch
		}
		if deps.Batch.Enabled() && landedOnTarget(ctx, deps, pr, target) {
			continue
		}
		if !stackMembersGreen(ctx, deps, result, pr, stack, target, openPRs) {
			continue
		}
		enqueuePR(ctx, deps, result, pr, target, "merge label")
	}
}

func rejectMergeLabel(ctx context.Context, deps *Deps, result *PollResult, number int64, login string) {
	if err := deps.Forge.RemoveLabel(ctx, deps.Owner, deps.Repo, number, deps.MergeLabel); err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("remove unauthorized merge label from PR #%d: %w", number, err))
		return
	}
	who := "someone"
	if login != "" {
		who = "@" + login
	}
	slog.Warn("removed merge label added without merge permission", "pr", number, "user", login)
	logutil.WarnIfErr(deps.Forge.Comment(ctx, deps.Owner, deps.Repo, number,
		fmt.Sprintf("⚠️ Removed `%s`: it was added by %s, who lacks merge permission. A maintainer has to add it.", deps.MergeLabel, who)),
		"comment on unauthorized merge label failed", "pr", number)
}

// labeledStack is the PR's stack, or nil when it is not part of one.
func labeledStack(ctx context.Context, deps *Deps, pr *forge.PR) (*forge.Stack, error) {
	stack, err := forge.ResolveStack(ctx, deps.Forge, deps.Owner, deps.Repo, pr.Number)
	if err != nil || stack == nil {
		return nil, err
	}
	if _, ok := stack.MembersUpTo(pr.Number); !ok {
		return nil, nil
	}
	return stack, nil
}

// labeledTargetBranch is the stack base branch for stacked PRs, else the PR's
// own base branch.
func labeledTargetBranch(ctx context.Context, deps *Deps, pr *forge.PR) (string, error) {
	stack, err := labeledStack(ctx, deps, pr)
	if err != nil {
		return "", err
	}
	if stack != nil {
		return stack.BaseBranch, nil
	}
	return pr.BaseBranch, nil
}

// landedOnTarget reports whether the PR's head is already in the target, as
// right after a landing, before the forge marks the PR merged. Compare errors
// count as not landed so a flaky API never blocks the queue.
func landedOnTarget(ctx context.Context, deps *Deps, pr *forge.PR, target string) bool {
	landed, err := deps.Forge.IsUpToDate(ctx, deps.Owner, deps.Repo, pr.HeadSHA, target)
	if err != nil {
		slog.Warn("landed check failed", "pr", pr.Number, "error", err)
		return false
	}
	if landed {
		slog.Info("labeled PR already contained in target; not enqueuing", "pr", pr.Number, "target", target)
	}
	return landed
}

// stackMembersGreen holds back a labeled stack top until every lower member's
// own CI is green: the forge's stack merge re-checks each member, and a stuck
// one would leave the top in success until the success timeout
// (Mic92/nixbot#179). The merge intent stays.
func stackMembersGreen(ctx context.Context, deps *Deps, result *PollResult, pr *forge.PR, stack *forge.Stack, target string, openPRs []forge.PR) bool {
	if stack == nil {
		return true
	}
	// Resolved once: all members are held to the stack base's required checks.
	requiredChecks, err := monitor.ResolveRequiredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, target, deps.FallbackChecks)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("resolve required checks for stack of PR #%d: %w", pr.Number, err))
		return false
	}
	members, _ := stack.MembersUpTo(pr.Number)
	byNumber := make(map[int64]*forge.PR, len(openPRs))
	for i := range openPRs {
		byNumber[openPRs[i].Number] = &openPRs[i]
	}
	for _, m := range members {
		if m.Merged || m.Number == pr.Number {
			continue
		}
		member, ok := byNumber[m.Number]
		if !ok {
			continue
		}
		res, err := headCheckResult(ctx, deps, member, requiredChecks)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("check CI status for stack member #%d of PR #%d: %w", m.Number, pr.Number, err))
			return false
		}
		switch res {
		case monitor.CheckSuccess:
			continue
		case monitor.CheckFailure:
			markWaiting(ctx, deps, pr.Number, pr.HeadSHA, fmt.Sprintf("Stack member #%d CI failed", m.Number))
		default:
			if !markMissingRequired(ctx, deps, member, target) {
				markWaiting(ctx, deps, pr.Number, pr.HeadSHA, fmt.Sprintf("Waiting for stack member #%d CI", m.Number))
			}
		}
		return false
	}
	return true
}

// hintStackedPRs surfaces the label workflow on stacked PRs, whose required
// gitea-mq check would otherwise sit unset with no explanation: automerge is
// not offered for stacks, so nothing would ever trigger the queue.
func hintStackedPRs(ctx context.Context, deps *Deps, openPRs []forge.PR) {
	if deps.MergeLabel == "" {
		return
	}
	if _, ok := deps.Forge.(forge.StackResolver); !ok {
		return
	}

	byHeadBranch := make(map[string]*forge.PR, len(openPRs))
	for i := range openPRs {
		byHeadBranch[openPRs[i].HeadBranch] = &openPRs[i]
	}
	stacked := make(map[int64]*forge.PR)
	for i := range openPRs {
		pr := &openPRs[i]
		if parent, ok := byHeadBranch[pr.BaseBranch]; ok {
			stacked[pr.Number] = pr
			stacked[parent.Number] = parent
		}
	}

	for _, pr := range stacked {
		if pr.HasLabel(deps.MergeLabel) || deps.hintedSHAs[pr.HeadSHA] {
			continue
		}
		entry, err := deps.Queue.GetEntry(ctx, deps.RepoID, pr.Number)
		if err != nil || entry != nil {
			continue
		}
		targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, pr.Number)
		if err := deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, pr.HeadSHA, forge.MQStatus{
			State:       pg.CheckStatePending,
			Description: fmt.Sprintf("Stack detected — add the '%s' label to the topmost PR you want to merge", deps.MergeLabel),
			TargetURL:   targetURL,
		}); err != nil {
			slog.Warn("set stack hint status failed", "pr", pr.Number, "error", err)
			continue
		}
		if deps.hintedSHAs == nil {
			deps.hintedSHAs = make(map[string]bool)
		}
		deps.hintedSHAs[pr.HeadSHA] = true
	}
}

// finalizeLabeledMerge merges label-triggered entries in "success" via the
// forge, since no automerge is armed for them. Legacy (non-batch) path only;
// the batch engine lands entries itself.
func finalizeLabeledMerge(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry, pr *forge.PR) {
	if deps.MergeLabel == "" || entry.State != pg.EntryStateSuccess || pr == nil || pr.Merged || !pr.HasLabel(deps.MergeLabel) {
		return
	}

	stack, err := forge.ResolveStack(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrNumber)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("resolve stack for PR #%d: %w", entry.PrNumber, err))
		return
	}
	if stack != nil {
		members, _ := stack.MembersUpTo(entry.PrNumber)
		targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, entry.PrNumber)
		for _, m := range members {
			if m.Merged || m.HeadSHA == entry.PrHeadSha {
				continue
			}
			logutil.WarnIfErr(deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, m.HeadSHA, forge.MQStatus{
				State: pg.CheckStateSuccess, Description: "Merge queue passed (stack)", TargetURL: targetURL,
			}), "set stack member status failed", "pr", m.Number)
		}
	}

	if err := deps.Forge.MergePR(ctx, deps.Owner, deps.Repo, entry.PrNumber); err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("merge labeled PR #%d: %w", entry.PrNumber, err))
	}
}

// reconcileEntries removes queue entries whose PR was merged, closed,
// deleted, retargeted, pushed to, or had auto-merge cancelled.
func reconcileEntries(ctx context.Context, deps *Deps, result *PollResult, openPRMap map[int64]*forge.PR) {
	activeEntries, err := deps.Queue.ListActiveEntries(ctx, deps.RepoID)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("list active entries: %w", err))
		return
	}

	for _, entry := range activeEntries {
		pr, isOpen := openPRMap[entry.PrNumber]
		if !isOpen {
			// PR no longer in the open list: fetch directly to learn merged/closed.
			fullPR, err := deps.Forge.GetPR(ctx, deps.Owner, deps.Repo, entry.PrNumber)
			switch {
			case errors.Is(err, forge.ErrNotFound):
				// There is no PR left to comment on.
				removeEntry(ctx, deps, result, &entry, removeOpts{reason: metrics.ReasonClosed, logMsg: "removed deleted PR from queue"})
				continue
			case err != nil:
				result.Errors = append(result.Errors, fmt.Errorf("get PR #%d: %w", entry.PrNumber, err))
				continue
			}
			pr = fullPR
		}

		labeled := deps.MergeLabel != "" && pr.HasLabel(deps.MergeLabel)
		retargeted := pr.BaseBranch != "" && pr.BaseBranch != entry.TargetBranch
		if retargeted && labeled {
			if target, err := labeledTargetBranch(ctx, deps, pr); err == nil && target == entry.TargetBranch {
				retargeted = false
			}
		}

		checks := []struct {
			when bool
			opts removeOpts
		}{
			{
				when: !isOpen && pr.Merged,
				opts: removeOpts{reason: metrics.ReasonMerged, advance: true, logMsg: "removed merged PR from queue"},
			},
			{
				when: !isOpen,
				opts: removeOpts{reason: metrics.ReasonClosed, logMsg: "removed closed PR from queue"},
			},
			{
				when: retargeted,
				opts: removeOpts{
					reason:       metrics.ReasonRetargeted,
					cancelIntent: true,
					comment:      fmt.Sprintf("⚠️ Removed from merge queue: target branch changed from `%s` to `%s`. Please re-schedule the merge.", entry.TargetBranch, pr.BaseBranch),
					logMsg:       "removed retargeted PR from queue",
					logAttrs:     []any{"old_branch", entry.TargetBranch, "new_branch", pr.BaseBranch},
				},
			},
			{
				when: pr.HeadSHA != "" && pr.HeadSHA != entry.PrHeadSha,
				opts: removeOpts{
					reason:       metrics.ReasonPushed,
					cancelIntent: true,
					comment:      "⚠️ Removed from merge queue: new commits were pushed. Please re-schedule the merge.",
					advance:      true,
					logMsg:       "removed PR due to new push",
				},
			},
			{
				when: !pr.AutoMergeEnabled && !labeled,
				opts: removeOpts{reason: metrics.ReasonCancelled, logMsg: "removed PR due to merge intent cancellation"},
			},
			{
				when: isOpen && pr.Draft,
				opts: removeOpts{
					reason:  metrics.ReasonDraft,
					comment: "⏸️ Removed from merge queue: PR was converted to a draft. It re-enters once marked ready.",
					advance: true,
					logMsg:  "removed PR converted to draft",
				},
			},
		}

		matched := false
		for _, c := range checks {
			if !c.when {
				continue
			}
			removeEntry(ctx, deps, result, &entry, c.opts)
			matched = true
			break
		}
		if matched {
			continue
		}
		if isOpen && holdIfBlocked(ctx, deps, result, &entry) {
			continue
		}
		if prio := deps.isPriority(pr); entry.State == pg.EntryStateQueued && entry.Priority != prio {
			if err := deps.Queue.SetPriority(ctx, deps.RepoID, entry.PrNumber, prio); err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("set priority for PR #%d: %w", entry.PrNumber, err))
			}
		}
		finalizeLabeledMerge(ctx, deps, result, &entry, pr)
		handleSuccessTimeout(ctx, deps, result, &entry, pr)
		handleTestingTimeout(ctx, deps, result, &entry)
	}
}

// handleSuccessTimeout removes entries that reported success but were never
// merged by the forge within SuccessTimeout, which usually points at a branch
// protection misconfiguration. While the PR's own required checks are still
// pending the forge legitimately cannot merge yet, so removal is deferred —
// but only up to CheckTimeout, so a stuck CI cannot block the queue forever.
func handleSuccessTimeout(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry, pr *forge.PR) {
	if entry.State != pg.EntryStateSuccess || !timedOut(deps.now(), entry.CompletedAt, deps.SuccessTimeout) {
		return
	}

	if pr != nil && !timedOut(deps.now(), entry.CompletedAt, deps.CheckTimeout) {
		res, err := prCheckResult(ctx, deps, pr, pr.BaseBranch)
		if err != nil {
			slog.Warn("success timeout: could not evaluate PR checks", "pr", entry.PrNumber, "error", err)
		} else if res == monitor.CheckWaiting {
			slog.Info("success timeout deferred: PR checks still pending", "pr", entry.PrNumber)
			return
		}
	}

	removeTimedOut(ctx, deps, result, entry, timedOutRemoval{
		reason:            metrics.ReasonSuccessTimeout,
		statusDescription: "Merge did not complete in time",
		errorMessage:      "merge did not complete in time",
		comment:           "⚠️ Removed from merge queue: PR was marked as ready to merge but the forge did not merge it in time. This may indicate a branch protection issue.",
		logMsg:            "removed PR due to success-but-not-merged timeout",
	})
}

// handleTestingTimeout removes entries that have been in "testing" longer
// than CheckTimeout without reaching a terminal state. The webhook-driven
// timeout in monitor only fires when a check status arrives; if the CI never
// reports (e.g. it lost the build after a restart), the queue stalls.
func handleTestingTimeout(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry) {
	// Batch members time out via the batch's own clock (per-rebuild), not the
	// per-entry clock which is never reset across bisection.
	if entry.ActiveBatchID.Valid {
		return
	}
	if entry.State != pg.EntryStateTesting || !timedOut(deps.now(), entry.TestingStartedAt, deps.CheckTimeout) {
		return
	}

	merge.CleanupMergeBranch(ctx, deps.Forge, deps.Owner, deps.Repo, entry)
	removeTimedOut(ctx, deps, result, entry, timedOutRemoval{
		reason:            metrics.ReasonTimeout,
		statusDescription: "CI did not report within timeout",
		errorMessage:      "CI did not report within timeout",
		comment:           "⚠️ Removed from merge queue: CI did not report a status within the timeout. The CI server may have lost the build.",
		logMsg:            "removed PR due to testing timeout",
	})
}

// timedOut reports whether ts is set and lies more than timeout before now.
// A non-positive timeout disables the check.
func timedOut(now time.Time, ts pgtype.Timestamptz, timeout time.Duration) bool {
	return timeout > 0 && ts.Valid && now.Sub(ts.Time) > timeout
}

// timedOutRemoval describes how a timed-out entry is reported before removal.
type timedOutRemoval struct {
	reason            metrics.Reason
	statusDescription string // MQ commit status shown on the PR head
	errorMessage      string // stored on the queue entry
	comment           string // posted on the PR
	logMsg            string
}

// removeTimedOut marks the entry's MQ status and queue error, then dequeues it
// (cancelling automerge and advancing the queue).
func removeTimedOut(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry, opts timedOutRemoval) {
	targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, entry.PrNumber)
	logutil.WarnIfErr(deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, entry.PrHeadSha, forge.MQStatus{
		State: pg.CheckStateError, Description: opts.statusDescription, TargetURL: targetURL,
	}), "set mq status failed", "pr", entry.PrNumber)
	logutil.WarnIfErr(deps.Queue.SetError(ctx, deps.RepoID, entry.PrNumber, opts.errorMessage), "set queue error failed", "pr", entry.PrNumber)

	if err := removePR(ctx, deps, result, entry, removeOpts{
		reason:       opts.reason,
		cancelIntent: true,
		comment:      opts.comment,
		advance:      true,
		logMsg:       opts.logMsg,
	}); err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("dequeue timed-out PR #%d: %w", entry.PrNumber, err))
	}
}

// startQueuedHeads kicks off testing for any target branch whose head entry is
// still in the queued state.
func startQueuedHeads(ctx context.Context, deps *Deps, result *PollResult) {
	activeEntries, err := deps.Queue.ListActiveEntries(ctx, deps.RepoID)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("list active entries for testing: %w", err))
		return
	}

	seenBranches := make(map[string]bool)
	for _, entry := range activeEntries {
		if seenBranches[entry.TargetBranch] {
			continue
		}
		seenBranches[entry.TargetBranch] = true

		head, err := deps.Queue.Head(ctx, deps.RepoID, entry.TargetBranch)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("get head for branch %s: %w", entry.TargetBranch, err))
			continue
		}
		if head == nil || head.State != pg.EntryStateQueued {
			continue
		}

		// The batch engine handles up-to-date heads itself (SkipIfUpToDate).
		if deps.Batch.Enabled() {
			if _, err := deps.Batch.FormAndBuild(ctx, entry.TargetBranch); err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("form batch for %s: %w", entry.TargetBranch, err))
			}
			continue
		}

		if deps.SkipQueueIfUpToDate && tryFastForwardSuccess(ctx, deps, result, head) {
			continue
		}

		startResult, err := merge.StartTesting(ctx, deps.Forge, deps.Queue, deps.Owner, deps.Repo, deps.RepoID, head, deps.ExternalURL, deps.MergeLabel)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("start testing for PR #%d: %w", head.PrNumber, err))
			continue
		}
		if startResult.Removed {
			result.Dequeued = append(result.Dequeued, head.PrNumber)
			result.Errors = append(result.Errors, fmt.Errorf("removed PR #%d from queue during testing start", head.PrNumber))
			slog.Info("head-of-queue was removed, will retry next cycle", "pr", head.PrNumber)
		} else {
			slog.Info("started testing for head-of-queue", "pr", head.PrNumber, "branch", startResult.MergeBranchName)
		}
	}
}

// tryFastForwardSuccess promotes head straight to success when it already
// contains the target branch tip. Returns true when the entry was handled.
// Compare errors fall through to StartTesting so a flaky API never stalls
// the queue.
func tryFastForwardSuccess(ctx context.Context, deps *Deps, result *PollResult, head *pg.QueueEntry) bool {
	upToDate, err := deps.Forge.IsUpToDate(ctx, deps.Owner, deps.Repo, head.TargetBranch, head.PrHeadSha)
	if err != nil {
		slog.Warn("up-to-date check failed, falling back to merge branch", "pr", head.PrNumber, "error", err)
		return false
	}
	if !upToDate {
		return false
	}

	targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, head.PrNumber)
	logutil.WarnIfErr(deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, head.PrHeadSha, forge.MQStatus{
		State: pg.CheckStateSuccess, Description: "Already up to date with target branch", TargetURL: targetURL,
	}), "set mq status failed", "pr", head.PrNumber)
	if err := deps.Queue.UpdateState(ctx, deps.RepoID, head.PrNumber, pg.EntryStateSuccess); err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("update state to success for PR #%d: %w", head.PrNumber, err))
		return true
	}
	merge.SkipPendingMirroredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, head.PrHeadSha)
	slog.Info("skipped merge-branch testing: PR already up to date with target", "pr", head.PrNumber)
	return true
}

// hasActiveWork reports whether the repo has live queue state. It only reads
// the local DB, so idle repos can be skipped without spending forge API quota.
func hasActiveWork(ctx context.Context, deps *Deps) bool {
	entries, err := deps.Queue.ListActiveEntries(ctx, deps.RepoID)
	if err != nil {
		// Fail open: keep reconciling rather than stall on a transient DB error.
		slog.Warn("active-work check failed, polling anyway", "owner", deps.Owner, "repo", deps.Repo, "error", err)
		return true
	}
	return len(entries) > 0
}

func notifyTickDone(deps *Deps) {
	if deps.TickDone != nil {
		deps.TickDone <- struct{}{}
	}
}

// Run starts the polling loop. The first poll happens immediately. idleInterval
// throttles reconciles for idle repos only when deps.IdleGating is set.
func Run(ctx context.Context, deps *Deps, interval, idleInterval time.Duration) {
	slog.Info("poller started", "owner", deps.Owner, "repo", deps.Repo, "interval", interval, "idle_interval", idleInterval, "idle_gating", deps.IdleGating)

	// periodic ticks log paused/issue diagnostics; the initial and
	// webhook-triggered polls stay quiet to avoid log noise on bursts.
	doPoll := func(periodic bool) {
		result, err := PollOnce(ctx, deps)
		if err != nil {
			slog.Error("poll error", "owner", deps.Owner, "repo", deps.Repo, "error", err)
			return
		}
		if !periodic {
			return
		}
		if result.Paused {
			slog.Warn("forge unavailable, pausing", "owner", deps.Owner, "repo", deps.Repo)
		}
		for _, e := range result.Errors {
			slog.Warn("poll issue", "owner", deps.Owner, "repo", deps.Repo, "error", e)
		}
	}

	doPoll(false)

	// Idle repos reconcile at idleInterval instead of every tick, keeping
	// periodic forge traffic proportional to repos with live queue work.
	if idleInterval < interval {
		idleInterval = interval
	}
	ticks := deps.Ticks
	if ticks == nil {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	lastFull := time.Now()

	for {
		select {
		case <-ctx.Done():
			slog.Info("poller stopped", "owner", deps.Owner, "repo", deps.Repo)
			return
		case <-deps.Trigger:
			doPoll(false)
			lastFull = time.Now()
			notifyTickDone(deps)
		case <-ticks:
			skipIdle := deps.IdleGating && !hasActiveWork(ctx, deps) && time.Since(lastFull) < idleInterval
			if !skipIdle {
				doPoll(true)
				lastFull = time.Now()
			}
			notifyTickDone(deps)
		}
	}
}

// markBlocked posts the blocked status once per head SHA and description.
func markBlocked(ctx context.Context, deps *Deps, number int64, sha string, blockers []forge.Dependency) {
	markWaiting(ctx, deps, number, sha, forge.BlockedStatus(blockers, deps.Owner, deps.Repo))
}

// markMissingRequired makes a silent wait visible: when a required check was
// never reported on the PR head (a workflow added to branch protection after
// the branch was cut never runs there), it posts a waiting status naming the
// check. Reports whether it found a missing check.
func markMissingRequired(ctx context.Context, deps *Deps, pr *forge.PR, targetBranch string) bool {
	required, err := monitor.ResolveRequiredChecks(ctx, deps.Forge, deps.Owner, deps.Repo, targetBranch, deps.FallbackChecks)
	if err != nil || len(required) == 0 {
		return false
	}
	checks, err := deps.Forge.GetCheckStates(ctx, deps.Owner, deps.Repo, pr.HeadSHA)
	if err != nil {
		return false
	}
	var statuses []pg.CheckStatus
	for name, c := range checks {
		if !forge.IsOwnContext(name) {
			statuses = append(statuses, pg.CheckStatus{Context: name, State: c.State})
		}
	}
	missing := monitor.MissingRequired(statuses, required)
	if len(missing) == 0 {
		return false
	}
	markWaiting(ctx, deps, pr.Number, pr.HeadSHA,
		fmt.Sprintf("Waiting for required check %s (not reported on head)", strings.Join(missing, ", ")))
	return true
}

// markWaiting posts a pending status once per head SHA and description.
func markWaiting(ctx context.Context, deps *Deps, number int64, sha, desc string) {
	if deps.blockedStatus[sha] == desc {
		return
	}
	targetURL := forge.DashboardPRURL(deps.ExternalURL, deps.Forge.Kind(), deps.Owner, deps.Repo, number)
	if err := deps.Forge.SetMQStatus(ctx, deps.Owner, deps.Repo, sha, forge.MQStatus{
		State: pg.CheckStatePending, Description: desc, TargetURL: targetURL,
	}); err != nil {
		slog.Warn("set waiting status failed", "pr", number, "error", err)
		return
	}
	if deps.blockedStatus == nil {
		deps.blockedStatus = make(map[string]string)
	}
	deps.blockedStatus[sha] = desc
}

// holdIfBlocked dequeues an entry whose PR gained an open dependency, keeping
// its merge intent so enqueuePR re-adds it once the dependency closes.
func holdIfBlocked(ctx context.Context, deps *Deps, result *PollResult, entry *pg.QueueEntry) bool {
	blockers, err := forge.OpenDependencies(ctx, deps.Forge, deps.Owner, deps.Repo, entry.PrNumber)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("check dependencies of PR #%d: %w", entry.PrNumber, err))
		return false
	}
	if len(blockers) == 0 {
		return false
	}

	if err := removePR(ctx, deps, result, entry, removeOpts{
		reason:   metrics.ReasonBlocked,
		comment:  forge.BlockedComment(blockers, deps.Owner, deps.Repo),
		advance:  true,
		logMsg:   "removed PR blocked by an open dependency",
		logAttrs: []any{"dependencies", forge.DependencyRefs(blockers, deps.Owner, deps.Repo)},
	}); err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("dequeue blocked PR #%d: %w", entry.PrNumber, err))
	}
	// removePR overwrote the earlier blocked status.
	delete(deps.blockedStatus, entry.PrHeadSha)
	markBlocked(ctx, deps, entry.PrNumber, entry.PrHeadSha, blockers)

	if entry.ActiveBatchID.Valid && deps.Batch != nil {
		if err := deps.Batch.OnMemberRemoved(ctx, entry.TargetBranch, entry.ActiveBatchID.Int64, entry.ID); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("batch member removed PR #%d: %w", entry.PrNumber, err))
		}
	}
	return true
}
