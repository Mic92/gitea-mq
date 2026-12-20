// Package batch implements bors-style batch testing: build a single merge
// branch from N queued PRs, fast-forward the target on green, and bisect on
// red. All state lives on one pg.Batch row so the loop is restart-safe.
package batch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/logutil"
	"github.com/Mic92/gitea-mq/internal/merge"
	"github.com/Mic92/gitea-mq/internal/metrics"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
	"github.com/jackc/pgx/v5/pgtype"
)

// MaxFFRetries caps consecutive ErrNotFastForward rebuilds before the
// remaining current members are ejected with an actionable error.
const MaxFFRetries = 3

// ErrNoLinearBuilder is returned by Build when Linear is set but the forge
// cannot build linear batches.
var ErrNoLinearBuilder = errors.New("batch: forge cannot build linear batches")

// BranchPrefix is the namespace for batch merge branches.
const BranchPrefix = merge.BranchPrefix + "batch/"

// BranchName returns the canonical batch branch name.
func BranchName(id int64) string {
	return fmt.Sprintf("%s%d", BranchPrefix, id)
}

// Engine drives the batch lifecycle for one repository. The pg.Batch row is
// the source of truth; the mutex serialises every public entry point so the
// webhook handler and poller cannot mutate the same batch concurrently.
type Engine struct {
	Forge       forge.Forge
	Queue       *queue.Service
	Owner       string
	Repo        string
	RepoID      int64
	ExternalURL string

	BatchMax       int
	BisectMaxSteps int
	CheckTimeout   time.Duration
	FallbackChecks []string
	MergeLabel     string
	// SkipIfUpToDate lands a single up-to-date PR by fast-forwarding to its
	// head instead of building a batch branch. Ignored when Linear.
	SkipIfUpToDate bool
	// Linear builds the batch branch as one commit per PR on the target tip
	// (forge.LinearBuilder) instead of merge commits, so the target's history
	// stays linear. Stacks keep the merge build: they land via the forge.
	Linear bool

	// MergedPoll controls ensureMergedOrClose. Defaults: 200ms × 50 = 10s.
	MergedPollInterval time.Duration
	MergedPollAttempts int

	// StackMergedPoll controls the wait after a stack merge, which GitHub
	// finishes in the background. Defaults: 1s × (60 + 5 per member).
	StackMergedPollInterval time.Duration
	StackMergedPollAttempts int

	// LandedPoll controls how long a fast-forward is confirmed on the target
	// branch before the batch counts as landed. Defaults: 1s × 15.
	LandedPollInterval time.Duration
	LandedPollAttempts int

	// Advance is called whenever a batch finishes so the next root can be
	// formed without waiting for the poll tick. Optional.
	Advance func()

	mu    sync.Mutex // guards locks and landedStacks
	locks map[string]*sync.Mutex
	// landedStacks holds stack tops handed to the forge's async stack merge,
	// which stay open and labeled until it finishes.
	landedStacks map[int64]landedStack
}

type landedStack struct {
	headSHA string
	at      time.Time
}

const (
	// GitHub merges a stack member by member: 40 members took about 90s.
	// The wait is a deadline for verification, so it leaves ample headroom.
	stackMergedBaseAttempts      = 60
	stackMergedAttemptsPerMember = 5

	// A fast-forward is synchronous; the poll only covers read-after-write lag.
	landedPollAttempts = 15

	// After this long an unfinished stack merge has most likely failed, so
	// the PR may be enqueued again.
	landedStackTTL = 10 * time.Minute
)

// RecentlyLanded reports whether the PR's head was handed to the forge's
// stack merge within landedStackTTL.
func (e *Engine) RecentlyLanded(prNumber int64, headSHA string) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	l, ok := e.landedStacks[prNumber]
	if !ok {
		return false
	}
	if l.headSHA != headSHA || time.Since(l.at) > landedStackTTL {
		delete(e.landedStacks, prNumber)
		return false
	}
	return true
}

func (e *Engine) rememberLanded(prNumber int64, headSHA string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.landedStacks == nil {
		e.landedStacks = make(map[int64]landedStack)
	}
	e.landedStacks[prNumber] = landedStack{headSHA: headSHA, at: time.Now()}
}

// lock returns the per-target-branch unlock func. Batches for different
// branches in the same repo are independent (ux_batches_live is per branch),
// so serialising them on one mutex would head-of-line block on forge I/O.
func (e *Engine) lock(targetBranch string) func() {
	e.mu.Lock()
	if e.locks == nil {
		e.locks = make(map[string]*sync.Mutex)
	}
	l, ok := e.locks[targetBranch]
	if !ok {
		l = &sync.Mutex{}
		e.locks[targetBranch] = l
	}
	e.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Enabled reports whether batching is active. BatchMax==1 keeps the legacy
// single-PR path byte-for-byte intact.
func (e *Engine) Enabled() bool { return e != nil && e.BatchMax != 1 }

// pendingStack is the JSONB stack of int64 slices stored on the batch row.
type pendingStack [][]int64

func loadPending(raw []byte) pendingStack {
	var p pendingStack
	if len(raw) == 0 {
		return p
	}
	_ = json.Unmarshal(raw, &p)
	return p
}

func (p pendingStack) bytes() []byte {
	if len(p) == 0 {
		return []byte("[]")
	}
	b, _ := json.Marshal(p)
	return b
}

func (p pendingStack) drop(id int64) pendingStack {
	eq := func(v int64) bool { return v == id }
	out := p[:0]
	for _, s := range p {
		if s = slices.DeleteFunc(s, eq); len(s) > 0 {
			out = append(out, s)
		}
	}
	return out
}

// FormAndBuild forms a new root batch from the queued head and builds its
// branch. Returns nil when there is nothing to do (queue empty or a live
// batch already exists). Safe to call on every poll tick.
func (e *Engine) FormAndBuild(ctx context.Context, targetBranch string) (*pg.Batch, error) {
	defer e.lock(targetBranch)()
	live, err := e.Queue.GetLiveBatch(ctx, e.RepoID, targetBranch)
	if err != nil {
		return nil, err
	}
	if live != nil {
		// A forming batch means a previous Build errored mid-run; retry it
		// so a transient forge failure does not stall the queue until restart.
		if live.State == pg.BatchStateForming {
			return live, e.Build(ctx, live)
		}
		return nil, nil
	}
	b, err := e.Queue.FormBatch(ctx, e.RepoID, targetBranch, e.BatchMax)
	if err != nil || b == nil {
		return nil, err
	}
	slog.Info("batch formed", "batch", b.ID, "branch", targetBranch, "members", len(b.MemberIds))
	return b, e.Build(ctx, b)
}

// Build constructs the batch branch by merging current_ids onto the target
// tip. Conflicting members are ejected and construction continues. On success
// the batch transitions to testing and every current entry's merge_branch_*
// is set to the batch branch so the existing SHA-routing keeps working.
func (e *Engine) Build(ctx context.Context, b *pg.Batch) error {
	if !b.BranchName.Valid {
		b.BranchName = pgtype.Text{String: BranchName(b.ID), Valid: true}
	}
	branch := b.BranchName.String
	_ = e.Forge.DeleteBranch(ctx, e.Owner, e.Repo, branch)

	entries, err := e.Queue.GetEntriesByIDs(ctx, b.CurrentIds)
	if err != nil {
		return fmt.Errorf("load batch members: %w", err)
	}
	entries, err = e.deferStackTops(ctx, b, entries)
	if err != nil {
		return fmt.Errorf("resolve stacks: %w", err)
	}
	isStack := false
	if len(entries) == 1 {
		members, err := e.stackMembers(ctx, &entries[0])
		if err != nil {
			return fmt.Errorf("resolve stacks: %w", err)
		}
		blocked, err := e.ejectBlockedStack(ctx, b, &entries[0], members)
		if err != nil {
			return fmt.Errorf("check stack mergeability: %w", err)
		}
		if blocked {
			b.CurrentIds = nil
			return e.next(ctx, b)
		}
		isStack = len(members) >= 2
	}

	var (
		tip   string
		steps []forge.MergeStep
	)
	if e.Linear && !isStack {
		tip, steps, err = e.buildLinear(ctx, b.TargetBranch, entries, branch)
	} else {
		heads := make([]string, len(entries))
		for i := range entries {
			heads[i] = entries[i].PrHeadSha
		}
		tip, steps = e.headIfUpToDate(ctx, b.TargetBranch, heads)
		if tip == "" {
			tip, steps, err = e.stack(ctx, b.TargetBranch, heads, branch)
		}
	}
	if denied := (*forge.PushDeniedError)(nil); errors.As(err, &denied) {
		return e.handlePushDenied(ctx, b, entries, denied)
	}
	if err != nil {
		// Whole-operation failure (clone/push). Row stays forming;
		// FormAndBuild retries on the next tick.
		metrics.BatchBuildFailed(e.Forge.Kind(), e.Owner, e.Repo)
		slog.Error("batch build failed", "batch", b.ID, "prs", prNumbers(entries), "error", err)
		return fmt.Errorf("build batch branch: %w", err)
	}

	var (
		surv []pg.QueueEntry
		prev int64 // previous PR number for conflict attribution
	)
	for i := range entries {
		ent, step := &entries[i], steps[i]
		switch {
		case step.Conflict:
			msg := "Merge conflict with target branch"
			if prev != 0 {
				msg = fmt.Sprintf("Merge conflict in batch (after #%d)", prev)
			}
			e.eject(ctx, b, ent, metrics.ReasonConflict, pg.CheckStateFailure, msg,
				"❌ Removed from merge queue: "+msg+". Please rebase and re-schedule automerge.")
		case step.Err != nil:
			e.eject(ctx, b, ent, metrics.ReasonError, pg.CheckStateError, "Failed to create merge branch",
				fmt.Sprintf("❌ Removed from merge queue: failed to create merge branch.\n\n```\n%v\n```", step.Err))
		default:
			surv = append(surv, *ent)
			prev = ent.PrNumber
		}
	}

	b.CurrentIds = ids(surv)
	if len(surv) == 0 {
		return e.next(ctx, b)
	}

	b.BranchSha = pgtype.Text{String: tip, Valid: true}
	b.State = pg.BatchStateTesting
	b.TestingStartedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	first := b.Builds == 0
	b.Builds++
	if err := e.Queue.SaveBatch(ctx, b, b.EjectedIds...); err != nil {
		return err
	}

	// Route check events: every current entry carries the batch branch/sha.
	// Clearing the check ledger comes last so a stale SaveCheckStatus that
	// raced in before SetMergeBranch (still keyed on the old SHA) is wiped.
	desc := fmt.Sprintf("Testing batch #%d (%d PRs)", b.ID, len(b.MemberIds))
	for _, ent := range surv {
		logutil.WarnIfErr(e.Queue.SetMergeBranch(ctx, e.RepoID, ent.PrNumber, branch, tip), "set merge branch failed", "pr", ent.PrNumber)
		if first {
			logutil.WarnIfErr(e.Forge.SetMQStatus(ctx, e.Owner, e.Repo, ent.PrHeadSha, forge.MQStatus{
				State: pg.CheckStatePending, Description: desc, TargetURL: e.prURL(ent.PrNumber),
			}), "set mq status failed", "pr", ent.PrNumber)
		}
	}
	logutil.WarnIfErr(e.Queue.ClearCheckStatuses(ctx, b.CurrentIds), "clear check statuses failed", "batch", b.ID)

	metrics.BatchBuilt(e.Forge.Kind(), e.Owner, e.Repo)
	slog.Info("batch built", "batch", b.ID, "build", b.Builds, "sha", tip,
		"current", len(surv), "pending", len(loadPending(b.Pending)))
	return nil
}

// isStackTop reports whether ent tops a stack with at least two unmerged
// members. A lone bottom PR targets the branch itself, so the forge marks it
// merged after a fast-forward.
func (e *Engine) isStackTop(ctx context.Context, ent *pg.QueueEntry) (bool, error) {
	members, err := e.stackMembers(ctx, ent)
	return len(members) >= 2, err
}

// stackMembers returns the unmerged members of ent's stack up to and
// including ent, bottom first, or none when ent is not in a stack.
func (e *Engine) stackMembers(ctx context.Context, ent *pg.QueueEntry) ([]forge.StackPR, error) {
	stack, err := forge.ResolveStack(ctx, e.Forge, e.Owner, e.Repo, ent.PrNumber)
	if err != nil || stack == nil {
		return nil, err
	}
	members, ok := stack.MembersUpTo(ent.PrNumber)
	if !ok {
		return nil, nil
	}
	return slices.DeleteFunc(slices.Clone(members), func(m forge.StackPR) bool { return m.Merged }), nil
}

// ejectBlockedStack ejects a stack top when the forge says a member cannot
// merge (unresolved threads, conflicts, missing review), so neither a CI run
// nor a doomed stack merge is spent on it. members are its unmerged members;
// fewer than two means ent lands by fast-forward and is not checked.
func (e *Engine) ejectBlockedStack(ctx context.Context, b *pg.Batch, ent *pg.QueueEntry, members []forge.StackPR) (bool, error) {
	if len(members) < 2 {
		return false, nil
	}
	blockers, err := forge.MergeBlockers(ctx, e.Forge, e.Owner, e.Repo, b.TargetBranch, stackNumbers(members))
	if err != nil || len(blockers) == 0 {
		return false, err
	}
	var list strings.Builder
	for _, m := range members {
		if bs := blockers[m.Number]; len(bs) > 0 {
			fmt.Fprintf(&list, "- #%d: %s\n", m.Number, strings.Join(bs, "; "))
		}
	}
	slog.Warn("batch stack not mergeable", "batch", b.ID, "pr", ent.PrNumber,
		"members", stackNumbers(members), "blockers", blockers)
	e.eject(ctx, b, ent, metrics.ReasonNotMergeable, pg.CheckStateFailure, "A stack member cannot be merged",
		"❌ Removed from merge queue: this stack cannot be merged into `"+b.TargetBranch+"` yet:\n\n"+list.String()+
			"\nFix these, then re-schedule.")
	return true, nil
}

func stackNumbers(members []forge.StackPR) []int64 {
	out := make([]int64, len(members))
	for i, m := range members {
		out[i] = m.Number
	}
	return out
}

// deferStackTops keeps stack tops out of shared batches, since a stack lands
// through the forge's merge and not by fast-forward to a batch SHA. Entries
// before the first stack top stay current, or the stack top alone when it
// comes first; the rest is pushed onto Pending in queue order.
func (e *Engine) deferStackTops(ctx context.Context, b *pg.Batch, entries []pg.QueueEntry) ([]pg.QueueEntry, error) {
	if len(entries) < 2 {
		return entries, nil
	}
	cut := len(entries)
	for i := range entries {
		top, err := e.isStackTop(ctx, &entries[i])
		if err != nil {
			return nil, err
		}
		if top {
			cut = max(i, 1)
			break
		}
	}
	if cut == len(entries) {
		return entries, nil
	}
	rest := ids(entries[cut:])
	b.Pending = append(loadPending(b.Pending), rest).bytes()
	b.CurrentIds = ids(entries[:cut])
	// Late check events for this build's SHA must not reach deferred entries.
	logutil.WarnIfErr(e.Queue.ClearMergeBranch(ctx, rest), "clear merge branch failed", "batch", b.ID)
	slog.Info("batch deferred stack tops", "batch", b.ID, "current", cut, "deferred", len(rest))
	return entries[:cut], nil
}

type landedStatusHead struct {
	sha      string
	prNumber int64
}

// landedStatusHeads expands queued stack tips before the target branch moves.
// GitHub no longer reliably resolves the stack after its members are merged.
func (e *Engine) landedStatusHeads(ctx context.Context, entries []pg.QueueEntry) ([]landedStatusHead, error) {
	var heads []landedStatusHead
	seen := make(map[string]bool)
	add := func(sha string, prNumber int64) {
		if sha == "" || seen[sha] {
			return
		}
		seen[sha] = true
		heads = append(heads, landedStatusHead{sha: sha, prNumber: prNumber})
	}

	for i := range entries {
		ent := &entries[i]
		stack, err := forge.ResolveStack(ctx, e.Forge, e.Owner, e.Repo, ent.PrNumber)
		if err != nil {
			return nil, fmt.Errorf("resolve landed stack for PR #%d: %w", ent.PrNumber, err)
		}
		if stack != nil {
			if members, ok := stack.MembersUpTo(ent.PrNumber); ok {
				for _, member := range members {
					add(member.HeadSHA, ent.PrNumber)
				}
			}
		}
		add(ent.PrHeadSha, ent.PrNumber)
	}
	return heads, nil
}

// HandlePass lands current_ids by fast-forwarding the target branch to the
// tested SHA, then pops the next pending slice.
func (e *Engine) HandlePass(ctx context.Context, b *pg.Batch) error {
	if b.State != pg.BatchStateTesting {
		return nil
	}
	entries, err := e.Queue.GetEntriesByIDs(ctx, b.CurrentIds)
	if err != nil {
		return err
	}
	// The fast-forward below skips the forge's dependency check.
	held, err := e.holdBlocked(ctx, b, entries)
	if err != nil {
		return err
	}
	if held {
		if len(b.CurrentIds) == 0 {
			return e.next(ctx, b)
		}
		return e.rebuild(ctx, b)
	}
	if len(entries) == 1 {
		top, err := e.isStackTop(ctx, &entries[0])
		if err != nil {
			return err
		}
		if top {
			return e.landStack(ctx, b, &entries[0])
		}
	}
	statusHeads, err := e.landedStatusHeads(ctx, entries)
	if err != nil {
		return err
	}

	sha := b.BranchSha.String
	if err := e.Forge.FastForward(ctx, e.Owner, e.Repo, b.TargetBranch, sha); err != nil {
		var denied *forge.PushDeniedError
		switch {
		case errors.Is(err, forge.ErrNotFastForward):
			if e.retryMoved(ctx, b, "during fast-forward") {
				return e.rebuild(ctx, b)
			}
		case errors.As(err, &denied):
			e.ejectCurrent(ctx, b, metrics.ReasonError, pg.CheckStateError, "gitea-mq cannot push to "+b.TargetBranch,
				fmt.Sprintf("⚠️ Removed from merge queue: gitea-mq is not allowed to push to `%s`.\n\n"+
					"Add the gitea-mq user/app to the branch's push whitelist (or ruleset bypass) and re-schedule.\n\n```\n%s\n```",
					b.TargetBranch, denied.Message))
		default:
			return fmt.Errorf("fast-forward %s: %w", b.TargetBranch, err)
		}
		return e.next(ctx, b)
	}
	tip, visible, err := e.awaitTarget(ctx, b.TargetBranch, sha)
	if err != nil {
		// Unknown outcome: keep the batch; the next check event lands it again.
		return fmt.Errorf("confirm %s landed on %s: %w", sha, b.TargetBranch, err)
	}
	if !visible {
		slog.Error("batch landing not verified", "batch", b.ID, "branch", b.TargetBranch,
			"sha", sha, "tip", tip, "prs", prNumbers(entries))
		e.ejectCurrent(ctx, b, metrics.ReasonNotLanded, pg.CheckStateError, "Landing not visible on "+b.TargetBranch,
			fmt.Sprintf("❌ Removed from merge queue: the forge accepted the fast-forward of `%s` to the tested commit `%s`, "+
				"but `%s` is at `%s`, which does not contain it. This PR did not land; re-schedule it once `%s` accepts pushes again.",
				b.TargetBranch, sha, b.TargetBranch, tip, b.TargetBranch))
		return e.next(ctx, b)
	}
	b.FfRetries = 0

	// Persist before the best-effort forge work: the target already moved.
	landed := b.CurrentIds
	b.LandedIds = append(b.LandedIds, landed...)
	b.CurrentIds = nil
	build := popNext(b)
	if err := e.Queue.SaveBatch(ctx, b, slices.Concat(landed, b.EjectedIds)...); err != nil {
		return err
	}
	slog.Info("batch landed", "batch", b.ID, "sha", sha, "prs", len(entries))
	for i := range entries {
		metrics.Dequeued(e.Forge.Kind(), e.Owner, e.Repo, &entries[i], metrics.ReasonMerged)
	}

	desc := fmt.Sprintf("Merged via batch #%d", b.ID)
	for _, head := range statusHeads {
		logutil.WarnIfErr(e.Forge.SetMQStatus(ctx, e.Owner, e.Repo, head.sha, forge.MQStatus{
			State: pg.CheckStateSuccess, Description: desc, TargetURL: e.prURL(head.prNumber),
		}), "set mq status failed", "pr", head.prNumber)
		merge.SkipPendingMirroredChecks(ctx, e.Forge, e.Owner, e.Repo, head.sha)
	}

	var wg sync.WaitGroup
	for i := range entries {
		ent := &entries[i]
		wg.Go(func() { e.ensureMergedOrClose(ctx, ent, sha, b.ID) })
	}
	wg.Wait()

	return e.finish(ctx, b, build)
}

// awaitTarget polls branch until it contains sha (it may already have moved
// past it). It returns the last tip seen; err is set only when the last read
// failed, i.e. the outcome is unknown.
func (e *Engine) awaitTarget(ctx context.Context, branch, sha string) (tip string, landed bool, err error) {
	interval := cmp.Or(e.LandedPollInterval, time.Second)
	for i := range cmp.Or(e.LandedPollAttempts, landedPollAttempts) {
		if i > 0 {
			select {
			case <-ctx.Done():
				return tip, false, ctx.Err()
			case <-time.After(interval):
			}
		}
		tip, err = e.Forge.BranchSHA(ctx, e.Owner, e.Repo, branch)
		if err != nil {
			continue
		}
		if tip == sha {
			return tip, true, nil
		}
		var contains bool
		if contains, err = e.Forge.IsUpToDate(ctx, e.Owner, e.Repo, sha, tip); err == nil && contains {
			return tip, true, nil
		}
	}
	return tip, false, err
}

func prNumbers(entries []pg.QueueEntry) []int64 {
	out := make([]int64, len(entries))
	for i := range entries {
		out[i] = entries[i].PrNumber
	}
	return out
}

// retryMoved counts a landing that found the target moved. It reports
// whether to rebuild; once retries run out the current members are ejected.
func (e *Engine) retryMoved(ctx context.Context, b *pg.Batch, when string) bool {
	b.FfRetries++
	if b.FfRetries < MaxFFRetries {
		slog.Info("batch landing raced; rebuilding", "batch", b.ID, "retry", b.FfRetries)
		return true
	}
	e.ejectCurrent(ctx, b, metrics.ReasonError, pg.CheckStateError, "Target branch moved repeatedly",
		fmt.Sprintf("⚠️ Removed from merge queue: the target branch moved %s "+
			"%d times in a row — is something else pushing to `%s`?", when, MaxFFRetries, b.TargetBranch))
	return false
}

// landStack lands a stack top through the forge's stack merge (GitHub
// merge-async). A fast-forward would land the commits but leave every member
// above the bottom open: their bases are stack branches, which never move.
// The forge re-checks gitea-mq on every member, so all are set first.
func (e *Engine) landStack(ctx context.Context, b *pg.Batch, ent *pg.QueueEntry) error {
	// The forge merges onto the current target tip, which must be the tested one.
	up, err := e.Forge.IsUpToDate(ctx, e.Owner, e.Repo, b.TargetBranch, b.BranchSha.String)
	if err != nil {
		return fmt.Errorf("check target tip of %s: %w", b.TargetBranch, err)
	}
	if !up {
		if e.retryMoved(ctx, b, "before the stack merge") {
			return e.rebuild(ctx, b)
		}
		return e.next(ctx, b)
	}
	// Threads or reviews can change while the stack sits in CI.
	members, err := e.stackMembers(ctx, ent)
	if err != nil {
		return fmt.Errorf("resolve stack of PR #%d: %w", ent.PrNumber, err)
	}
	blocked, err := e.ejectBlockedStack(ctx, b, ent, members)
	if err != nil {
		return fmt.Errorf("check stack mergeability: %w", err)
	}
	if blocked {
		b.CurrentIds = nil
		return e.next(ctx, b)
	}

	statusHeads, err := e.landedStatusHeads(ctx, []pg.QueueEntry{*ent})
	if err != nil {
		return err
	}
	setAll := func(st forge.MQStatus) {
		for _, head := range statusHeads {
			st.TargetURL = e.prURL(head.prNumber)
			logutil.WarnIfErr(e.Forge.SetMQStatus(ctx, e.Owner, e.Repo, head.sha, st),
				"set mq status failed", "pr", head.prNumber)
		}
	}
	setAll(forge.MQStatus{State: pg.CheckStateSuccess, Description: fmt.Sprintf("Merging stack via batch #%d", b.ID)})
	// Lower members were never queued, so only the top has mirrored checks.
	merge.SkipPendingMirroredChecks(ctx, e.Forge, e.Owner, e.Repo, ent.PrHeadSha)

	if err := e.Forge.MergePR(ctx, e.Owner, e.Repo, ent.PrNumber); err != nil {
		setAll(forge.MQStatus{State: pg.CheckStateError, Description: "Stack merge failed"})
		e.eject(ctx, b, ent, metrics.ReasonError, pg.CheckStateError, "Stack merge failed",
			fmt.Sprintf("❌ Removed from merge queue: the forge refused to merge the stack.\n\n```\n%v\n```\n\n"+
				"Check the required checks and rules of every PR in the stack, then re-schedule.", err))
		b.CurrentIds = nil
		return e.next(ctx, b)
	}
	// The forge merges in the background and can still refuse a member, so
	// the stack counts as landed only once every member reads as merged. The
	// wait also keeps the next batch from racing the merge on the target.
	w, err := e.awaitStackMerged(ctx, ent.PrNumber, members)
	if err != nil {
		return fmt.Errorf("await stack merge of PR #%d: %w", ent.PrNumber, err)
	}
	if len(w.open) > 0 {
		slog.Error("batch stack merge not verified", "batch", b.ID, "pr", ent.PrNumber,
			"open", stackNumbers(w.open), "waited", w.waited, "merge_result", w.result)
		// Only a definite failure with nothing merged may land another way;
		// a pending merge could still run and land every member twice.
		if w.result != nil && w.result.Status == forge.MergeFailed && len(w.open) == len(members) {
			return e.landStackByFastForward(ctx, b, ent, members, setAll, w.result.Message)
		}
		setAll(forge.MQStatus{State: pg.CheckStateError, Description: "Stack merge did not complete"})
		e.eject(ctx, b, ent, metrics.ReasonNotLanded, pg.CheckStateError, "Stack merge did not complete",
			e.stackNotMergedComment(ctx, b.TargetBranch, members, w))
		b.CurrentIds = nil
		return e.next(ctx, b)
	}
	b.FfRetries = 0
	e.rememberLanded(ent.PrNumber, ent.PrHeadSha)

	landed := b.CurrentIds
	b.LandedIds = append(b.LandedIds, landed...)
	b.CurrentIds = nil
	build := popNext(b)
	if err := e.Queue.SaveBatch(ctx, b, slices.Concat(landed, b.EjectedIds)...); err != nil {
		return err
	}
	slog.Info("batch landed", "batch", b.ID, "sha", b.BranchSha.String, "prs", 1, "via", "stack merge",
		"pr", ent.PrNumber, "members", stackNumbers(members))
	metrics.Dequeued(e.Forge.Kind(), e.Owner, e.Repo, ent, metrics.ReasonMerged)
	return e.finish(ctx, b, build)
}

// stackWait is how a stack merge ended: the members still open, how long
// the wait took, and the forge's own result of the merge when it reports one.
type stackWait struct {
	open   []forge.StackPR
	waited time.Duration
	result *forge.MergeResult
}

// awaitStackMerged polls until every member reads as merged. It stops early
// once the forge reports the merge of top failed.
func (e *Engine) awaitStackMerged(ctx context.Context, top int64, members []forge.StackPR) (stackWait, error) {
	interval := cmp.Or(e.StackMergedPollInterval, time.Second)
	attempts := cmp.Or(e.StackMergedPollAttempts, stackMergedBaseAttempts+stackMergedAttemptsPerMember*len(members))
	start := time.Now()
	w := stackWait{open: members}
	resulter, _ := e.Forge.(forge.MergeResulter)
	for i := range attempts {
		if i > 0 {
			select {
			case <-ctx.Done():
				w.waited = time.Since(start)
				return w, ctx.Err()
			case <-time.After(interval):
			}
		}
		w.open = slices.DeleteFunc(slices.Clone(w.open), func(m forge.StackPR) bool {
			pr, err := e.Forge.GetPR(ctx, e.Owner, e.Repo, m.Number)
			return err == nil && pr != nil && pr.Merged
		})
		if len(w.open) == 0 {
			break
		}
		if resulter != nil {
			res, err := resulter.LastMergeResult(ctx, e.Owner, e.Repo, top)
			if err != nil {
				slog.Warn("read stack merge result", "pr", top, "error", err)
			} else if res != nil {
				w.result = res
				if res.Status == forge.MergeFailed {
					break
				}
			}
		}
	}
	w.waited = time.Since(start)
	return w, nil
}

// landStackByFastForward lands a stack whose forge merge failed the way a
// batch lands: the target is fast-forwarded to the tested SHA, which holds
// every member's head, and the members are closed with that SHA. It refuses,
// ejecting the stack, unless the target is still the tested base and every
// member head is in the tested commit.
func (e *Engine) landStackByFastForward(ctx context.Context, b *pg.Batch, ent *pg.QueueEntry, members []forge.StackPR, setAll func(forge.MQStatus), mergeErr string) error {
	sha := b.BranchSha.String
	refuse := func(why string) error {
		setAll(forge.MQStatus{State: pg.CheckStateError, Description: "Stack merge failed"})
		slog.Error("batch stack fast-forward refused", "batch", b.ID, "pr", ent.PrNumber, "merge_error", mergeErr, "why", why)
		e.eject(ctx, b, ent, metrics.ReasonNotLanded, pg.CheckStateError, "Stack merge failed",
			fmt.Sprintf("❌ Removed from merge queue: the forge's stack merge failed:\n\n```\n%s\n```\n\n"+
				"gitea-mq could not land the tested commit `%s` instead: %s. Nothing from this stack landed; re-schedule once fixed.",
				mergeErr, sha, why))
		b.CurrentIds = nil
		return e.next(ctx, b)
	}

	up, err := e.Forge.IsUpToDate(ctx, e.Owner, e.Repo, b.TargetBranch, sha)
	if err != nil {
		return fmt.Errorf("check target tip of %s: %w", b.TargetBranch, err)
	}
	if !up {
		return refuse(fmt.Sprintf("`%s` moved since the stack was tested", b.TargetBranch))
	}
	for _, m := range members {
		in, err := e.Forge.IsUpToDate(ctx, e.Owner, e.Repo, m.HeadSHA, sha)
		if err != nil {
			return fmt.Errorf("check #%d is in the tested commit: %w", m.Number, err)
		}
		if !in {
			return refuse(fmt.Sprintf("#%d's head `%s` is not in the tested commit", m.Number, m.HeadSHA))
		}
	}
	if err := e.Forge.FastForward(ctx, e.Owner, e.Repo, b.TargetBranch, sha); err != nil {
		var denied *forge.PushDeniedError
		switch {
		case errors.Is(err, forge.ErrNotFastForward):
			return refuse(fmt.Sprintf("`%s` moved since the stack was tested", b.TargetBranch))
		case errors.As(err, &denied):
			return refuse("the push was denied: " + denied.Message)
		default:
			return fmt.Errorf("fast-forward %s: %w", b.TargetBranch, err)
		}
	}
	tip, visible, err := e.awaitTarget(ctx, b.TargetBranch, sha)
	if err != nil {
		return fmt.Errorf("confirm %s landed on %s: %w", sha, b.TargetBranch, err)
	}
	if !visible {
		return refuse(fmt.Sprintf("the fast-forward was accepted but `%s` is at `%s`", b.TargetBranch, tip))
	}

	b.FfRetries = 0
	landed := b.CurrentIds
	b.LandedIds = append(b.LandedIds, landed...)
	b.CurrentIds = nil
	build := popNext(b)
	if err := e.Queue.SaveBatch(ctx, b, slices.Concat(landed, b.EjectedIds)...); err != nil {
		return err
	}
	slog.Warn("batch landed", "batch", b.ID, "sha", sha, "prs", 1, "via", "fast-forward after failed stack merge",
		"pr", ent.PrNumber, "members", stackNumbers(members), "merge_error", mergeErr)
	metrics.Dequeued(e.Forge.Kind(), e.Owner, e.Repo, ent, metrics.ReasonMerged)
	for _, m := range members {
		logutil.WarnIfErr(e.Forge.Comment(ctx, e.Owner, e.Repo, m.Number, fmt.Sprintf(
			"✅ Merged as `%s` via batch #%d. The forge's stack merge failed (%s), so gitea-mq fast-forwarded `%s` "+
				"to the tested commit, which contains this PR.", sha, b.ID, mergeErr, b.TargetBranch)),
			"post comment failed", "pr", m.Number)
		logutil.WarnIfErr(e.Forge.ClosePR(ctx, e.Owner, e.Repo, m.Number), "close pr failed", "pr", m.Number)
	}
	return e.finish(ctx, b, build)
}

// stackNotMergedComment names every member still open after a stack merge,
// with the forge's merge result, mergeable state and blockers, and the
// members that merged.
func (e *Engine) stackNotMergedComment(ctx context.Context, base string, members []forge.StackPR, w stackWait) string {
	blockers, err := forge.MergeBlockers(ctx, e.Forge, e.Owner, e.Repo, base, stackNumbers(w.open))
	if err != nil {
		slog.Warn("diagnose stack merge: merge blockers", "error", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "❌ Removed from merge queue: the forge accepted the stack merge, but after %s these PRs are still not merged:\n\n",
		w.waited.Round(time.Second))
	open := w.open
	for _, m := range open {
		fmt.Fprintf(&b, "- #%d", m.Number)
		var why []string
		pr, err := e.Forge.GetPR(ctx, e.Owner, e.Repo, m.Number)
		switch {
		case err != nil:
			why = append(why, fmt.Sprintf("state unknown (%v)", err))
		case pr != nil && pr.MergeableState != "":
			why = append(why, fmt.Sprintf("mergeable state `%s`", pr.MergeableState))
		}
		why = append(why, blockers[m.Number]...)
		if len(why) > 0 {
			b.WriteString(": " + strings.Join(why, "; "))
		}
		b.WriteString("\n")
	}
	var merged []string
	for _, m := range members {
		if !slices.ContainsFunc(open, func(o forge.StackPR) bool { return o.Number == m.Number }) {
			merged = append(merged, fmt.Sprintf("#%d", m.Number))
		}
	}
	if len(merged) == 0 {
		merged = []string{"none"}
	}
	fmt.Fprintf(&b, "\nMerged: %s.\n\n", strings.Join(merged, ", "))
	if w.result != nil {
		fmt.Fprintf(&b, "The forge reports this merge as `%s`", w.result.Status)
		if w.result.Message != "" {
			fmt.Fprintf(&b, ": %s", w.result.Message)
		}
		b.WriteString(".\n\n")
	}
	b.WriteString("Fix what blocks them (review threads, reviews, required checks), then re-schedule.")
	return b.String()
}

// HandleFail bisects: split current, push the second half, rebuild the first.
// A failing singleton is ejected with the failed check attributed.
func (e *Engine) HandleFail(ctx context.Context, b *pg.Batch, failedCheck, targetURL string) error {
	if b.State != pg.BatchStateTesting {
		return nil
	}
	if len(b.CurrentIds) == 1 {
		entries, _ := e.Queue.GetEntriesByIDs(ctx, b.CurrentIds)
		if len(entries) == 1 {
			ref := failedCheck
			if targetURL != "" {
				ref = fmt.Sprintf("[%s](%s)", failedCheck, targetURL)
			}
			e.eject(ctx, b, &entries[0], metrics.ReasonCheckFailed, pg.CheckStateFailure,
				"Check failed: "+failedCheck,
				"❌ Removed from merge queue: Check failed: "+ref)
		}
		b.CurrentIds = nil
		return e.next(ctx, b)
	}

	if e.BisectMaxSteps > 0 && int(b.Builds) >= e.BisectMaxSteps {
		// Cap is on builds, not splits: drain pending too so next() finishes
		// instead of popping another slice and rebuilding past the cap.
		for _, s := range loadPending(b.Pending) {
			b.CurrentIds = append(b.CurrentIds, s...)
		}
		b.Pending = nil
		e.ejectCurrent(ctx, b, metrics.ReasonError, pg.CheckStateError,
			"Bisection limit reached",
			fmt.Sprintf("⚠️ Removed from merge queue: batch bisection reached the configured limit of %d builds.", e.BisectMaxSteps))
		return e.next(ctx, b)
	}

	mid := len(b.CurrentIds) / 2
	left := slices.Clone(b.CurrentIds[:mid])
	right := slices.Clone(b.CurrentIds[mid:])
	pending := append(loadPending(b.Pending), right)
	b.Pending = pending.bytes()
	b.CurrentIds = left
	// Right-half members leave the branch; clear their routing so late events
	// for this build's SHA cannot reach them.
	logutil.WarnIfErr(e.Queue.ClearMergeBranch(ctx, right), "clear merge branch failed", "batch", b.ID)
	slog.Info("batch bisecting", "batch", b.ID, "build", b.Builds,
		"failed_check", failedCheck, "left", len(left), "right", len(right))
	return e.rebuild(ctx, b)
}

// HandleTimeout treats a CI timeout as a batch failure. The batch is reloaded
// under the lock so a poller snapshot that raced a webhook-driven rebuild
// cannot bisect a stale view.
func (e *Engine) HandleTimeout(ctx context.Context, targetBranch string, batchID int64) error {
	defer e.lock(targetBranch)()
	b, err := e.Queue.GetBatch(ctx, batchID)
	if err != nil || b == nil || b.State != pg.BatchStateTesting || !TimedOut(b, e.CheckTimeout) {
		return err
	}
	return e.HandleFail(ctx, b, "timeout", "")
}

// OnMemberRemoved drops an entry from the live batch (push/close/retarget/
// cancel). The caller is responsible for cancelling automerge / commenting on
// the PR; this function only adjusts batch bookkeeping and rebuilds when the
// removed entry was on the branch under test.
func (e *Engine) OnMemberRemoved(ctx context.Context, targetBranch string, batchID, entryID int64) error {
	defer e.lock(targetBranch)()
	b, err := e.Queue.GetBatch(ctx, batchID)
	if err != nil || b == nil {
		return err
	}
	if b.State != pg.BatchStateForming && b.State != pg.BatchStateTesting {
		return nil
	}
	id := entryID
	wasCurrent := slices.Contains(b.CurrentIds, id)
	b.CurrentIds = slices.DeleteFunc(b.CurrentIds, func(v int64) bool { return v == id })
	b.Pending = loadPending(b.Pending).drop(id).bytes()
	b.EjectedIds = append(b.EjectedIds, id)
	if !wasCurrent {
		return e.Queue.SaveBatch(ctx, b, b.EjectedIds...)
	}
	if len(b.CurrentIds) == 0 {
		return e.next(ctx, b)
	}
	return e.rebuild(ctx, b)
}

// TimedOut reports whether the batch has been testing longer than timeout.
func TimedOut(b *pg.Batch, timeout time.Duration) bool {
	return timeout > 0 && b.TestingStartedAt.Valid &&
		time.Since(b.TestingStartedAt.Time) > timeout
}

// LiveBranchNames returns the branch name of every live batch for the repo so
// the orphan-branch reaper can spare them.
func (e *Engine) LiveBranchNames(ctx context.Context) ([]string, error) {
	bs, err := e.Queue.ListLiveBatches(ctx, e.RepoID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		if b.BranchName.Valid {
			out = append(out, b.BranchName.String)
		}
	}
	return out, nil
}

// ReconcileLive resumes batches found at startup: forming → rebuild;
// testing → re-sync each current entry's merge_branch_* from the batch row
// so a crash between Build's SaveBatch and SetMergeBranch cannot strand the
// batch with no entry routing the current SHA.
func (e *Engine) ReconcileLive(ctx context.Context) error {
	bs, err := e.Queue.ListLiveBatches(ctx, e.RepoID)
	if err != nil {
		return err
	}
	for i := range bs {
		b := &bs[i]
		unlock := e.lock(b.TargetBranch)
		switch b.State {
		case pg.BatchStateForming:
			slog.Info("batch reconcile: rebuilding forming batch", "batch", b.ID)
			if err := e.Build(ctx, b); err != nil {
				slog.Warn("batch reconcile build failed", "batch", b.ID, "err", err)
			}
		case pg.BatchStateTesting:
			entries, _ := e.Queue.GetEntriesByIDs(ctx, b.CurrentIds)
			for _, ent := range entries {
				logutil.WarnIfErr(e.Queue.SetMergeBranch(ctx, e.RepoID, ent.PrNumber,
					b.BranchName.String, b.BranchSha.String), "set merge branch failed", "pr", ent.PrNumber)
			}
		}
		unlock()
	}
	return nil
}

// headIfUpToDate returns the lone head as tip when it already contains base;
// empty tip means a batch branch must be built.
func (e *Engine) headIfUpToDate(ctx context.Context, base string, heads []string) (string, []forge.MergeStep) {
	if !e.SkipIfUpToDate || len(heads) != 1 {
		return "", nil
	}
	up, err := e.Forge.IsUpToDate(ctx, e.Owner, e.Repo, base, heads[0])
	if err != nil {
		slog.Warn("up-to-date check failed, building batch branch", "sha", heads[0], "error", err)
		return "", nil
	}
	if !up {
		return "", nil
	}
	return heads[0], []forge.MergeStep{{}}
}

// buildLinear builds the batch branch as one commit per entry, in queue order.
func (e *Engine) buildLinear(ctx context.Context, base string, entries []pg.QueueEntry, branch string) (string, []forge.MergeStep, error) {
	lb, ok := e.Forge.(forge.LinearBuilder)
	if !ok {
		return "", nil, fmt.Errorf("%w (%s)", ErrNoLinearBuilder, e.Forge.Kind())
	}
	picks := make([]forge.Pick, len(entries))
	for i := range entries {
		picks[i] = forge.Pick{Head: entries[i].PrHeadSha, Number: entries[i].PrNumber, Title: entries[i].PrTitle}
	}
	return lb.BuildLinear(ctx, e.Owner, e.Repo, base, picks, branch)
}

// handlePushDenied bisects a batch whose branch push the forge refused, as a
// red build is bisected, until the PR it refuses is alone and ejected. A
// refusal that is not about one PR thus ejects them one by one, loudly,
// instead of stalling the queue on retries.
func (e *Engine) handlePushDenied(ctx context.Context, b *pg.Batch, entries []pg.QueueEntry, denied *forge.PushDeniedError) error {
	if len(entries) == 1 {
		e.eject(ctx, b, &entries[0], metrics.ReasonPushRejected, pg.CheckStateError, "Forge refused the batch push",
			fmt.Sprintf("❌ Removed from merge queue: the forge refused the push of `%s` with this PR on it:\n\n```\n%s\n```\n\n"+
				"If it names a missing permission (for example `workflows` for a GitHub App), grant it to gitea-mq, then re-schedule.",
				denied.Branch, denied.Message))
		b.CurrentIds = nil
		return e.next(ctx, b)
	}
	mid := len(entries) / 2
	left, right := ids(entries[:mid]), ids(entries[mid:])
	b.Pending = append(loadPending(b.Pending), right).bytes()
	b.CurrentIds = left
	logutil.WarnIfErr(e.Queue.ClearMergeBranch(ctx, right), "clear merge branch failed", "batch", b.ID)
	slog.Warn("batch push refused; bisecting", "batch", b.ID, "prs", prNumbers(entries),
		"left", len(left), "right", len(right), "reason", denied.Message)
	return e.rebuild(ctx, b)
}

// stack builds the batch branch, preferring a forge-native MergeStacker when
// available so Gitea uses one clone for the whole stack.
func (e *Engine) stack(ctx context.Context, base string, heads []string, branch string) (string, []forge.MergeStep, error) {
	if s, ok := e.Forge.(forge.MergeStacker); ok {
		return s.StackMerges(ctx, e.Owner, e.Repo, base, heads, branch)
	}
	steps := make([]forge.MergeStep, len(heads))
	var tip string
	for i, head := range heads {
		var (
			sha      string
			conflict bool
			err      error
		)
		if tip == "" {
			sha, conflict, err = e.Forge.CreateMergeBranch(ctx, e.Owner, e.Repo, base, head, branch)
		} else {
			sha, conflict, err = e.Forge.MergeInto(ctx, e.Owner, e.Repo, branch, head)
		}
		steps[i] = forge.MergeStep{Conflict: conflict, Err: err}
		if !conflict && err == nil {
			tip = sha
		}
	}
	return tip, steps, nil
}

// rebuild persists the batch as forming (so a crash before Build's own save
// is picked up by ReconcileLive, and a concurrent HandleCheck drops on the
// state guard) and then runs Build.
func (e *Engine) rebuild(ctx context.Context, b *pg.Batch) error {
	b.State = pg.BatchStateForming
	if err := e.Queue.SaveBatch(ctx, b, b.EjectedIds...); err != nil {
		return err
	}
	return e.Build(ctx, b)
}

// popNext pops the pending stack into current or marks the batch done.
// Returns true when a build is needed.
func popNext(b *pg.Batch) bool {
	pending := loadPending(b.Pending)
	if n := len(pending); n > 0 {
		b.CurrentIds = pending[n-1]
		b.Pending = pending[:n-1].bytes()
		b.State = pg.BatchStateForming
		return true
	}
	// Root failed but every member eventually landed and nobody was ejected →
	// flaky CI or a cross-PR interaction across halves.
	b.Flaky = len(b.EjectedIds) == 0 && b.Builds > 1 &&
		len(b.LandedIds) == len(b.MemberIds)
	b.State = pg.BatchStateDone
	b.CurrentIds = nil
	return false
}

// finish builds the popped slice or cleans up the finished batch; forming
// rows are retried by FormAndBuild.
func (e *Engine) finish(ctx context.Context, b *pg.Batch, build bool) error {
	if build {
		return e.Build(ctx, b)
	}
	logutil.WarnIfErr(e.Forge.DeleteBranch(ctx, e.Owner, e.Repo, b.BranchName.String), "delete batch branch failed", "branch", b.BranchName.String)
	slog.Info("batch done", "batch", b.ID, "landed", len(b.LandedIds),
		"ejected", len(b.EjectedIds), "builds", b.Builds, "flaky", b.Flaky)
	if e.Advance != nil {
		e.Advance()
	}
	return nil
}

// next pops the pending stack and rebuilds, or finishes the batch.
func (e *Engine) next(ctx context.Context, b *pg.Batch) error {
	build := popNext(b)
	if err := e.Queue.SaveBatch(ctx, b, b.EjectedIds...); err != nil {
		return err
	}
	return e.finish(ctx, b, build)
}

// eject marks a single member for removal: status, cancel automerge, comment.
func (e *Engine) eject(ctx context.Context, b *pg.Batch, ent *pg.QueueEntry, reason metrics.Reason, state pg.CheckState, statusDesc, comment string) {
	logutil.WarnIfErr(e.Forge.SetMQStatus(ctx, e.Owner, e.Repo, ent.PrHeadSha, forge.MQStatus{
		State: state, Description: statusDesc, TargetURL: e.prURL(ent.PrNumber),
	}), "set mq status failed", "pr", ent.PrNumber)
	merge.SkipPendingMirroredChecks(ctx, e.Forge, e.Owner, e.Repo, ent.PrHeadSha)
	logutil.WarnIfErr(forge.CancelMergeIntent(ctx, e.Forge, e.Owner, e.Repo, ent.PrNumber, e.MergeLabel), "cancel merge intent failed", "pr", ent.PrNumber)
	logutil.WarnIfErr(e.Forge.Comment(ctx, e.Owner, e.Repo, ent.PrNumber, comment), "post comment failed", "pr", ent.PrNumber)
	// The next SaveBatch deletes EjectedIds from the queue.
	b.EjectedIds = append(b.EjectedIds, ent.ID)
	metrics.Dequeued(e.Forge.Kind(), e.Owner, e.Repo, ent, reason)
	slog.Warn("batch member ejected", "batch", b.ID, "pr", ent.PrNumber, "reason", reason, "status", statusDesc)
}

func (e *Engine) ejectCurrent(ctx context.Context, b *pg.Batch, reason metrics.Reason, state pg.CheckState, statusDesc, comment string) {
	entries, _ := e.Queue.GetEntriesByIDs(ctx, b.CurrentIds)
	for i := range entries {
		e.eject(ctx, b, &entries[i], reason, state, statusDesc, comment)
	}
	b.CurrentIds = nil
}

// ensureMergedOrClose waits briefly for the forge to notice the PR's head is
// reachable from the target branch. If it does not, the PR is closed with a
// comment carrying the landing SHA. The forge's merge endpoint is never
// called: that could mint a second merge commit on top of the tested SHA.
func (e *Engine) ensureMergedOrClose(ctx context.Context, ent *pg.QueueEntry, sha string, batchID int64) {
	// A linear batch replays each PR, so its head never reaches the target
	// and the forge never marks it merged.
	if !e.Linear && e.waitMerged(ctx, ent.PrNumber, cmp.Or(e.MergedPollInterval, 200*time.Millisecond), cmp.Or(e.MergedPollAttempts, 50)) {
		return
	}
	if ctx.Err() != nil {
		return
	}
	logutil.WarnIfErr(e.Forge.Comment(ctx, e.Owner, e.Repo, ent.PrNumber,
		fmt.Sprintf("✅ Merged as `%s` via batch #%d.", sha, batchID)), "post comment failed", "pr", ent.PrNumber)
	logutil.WarnIfErr(e.Forge.ClosePR(ctx, e.Owner, e.Repo, ent.PrNumber), "close pr failed", "pr", ent.PrNumber)
}

// waitMerged polls until the PR is merged or closed, and reports whether it was.
func (e *Engine) waitMerged(ctx context.Context, number int64, interval time.Duration, attempts int) bool {
	for range attempts {
		pr, err := e.Forge.GetPR(ctx, e.Owner, e.Repo, number)
		if err == nil && pr != nil && (pr.Merged || pr.State == "closed") {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
	return false
}

func (e *Engine) prURL(n int64) string {
	return forge.DashboardPRURL(e.ExternalURL, e.Forge.Kind(), e.Owner, e.Repo, n)
}

// MemberBucket is a member's position within a live batch for UI display.
type MemberBucket string

const (
	BucketCurrent MemberBucket = "current"
	BucketPending MemberBucket = "pending"
	BucketLanded  MemberBucket = "landed"
	BucketEjected MemberBucket = "ejected"
)

// Bucket reports which slice of b the entry id is in.
func Bucket(b *pg.Batch, id int64) MemberBucket {
	switch {
	case slices.Contains(b.CurrentIds, id):
		return BucketCurrent
	case slices.Contains(b.LandedIds, id):
		return BucketLanded
	case slices.Contains(b.EjectedIds, id):
		return BucketEjected
	default:
		for _, s := range loadPending(b.Pending) {
			if slices.Contains(s, id) {
				return BucketPending
			}
		}
	}
	return ""
}

func ids(entries []pg.QueueEntry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	return out
}

// holdBlocked drops members with an open dependency but keeps their merge
// intent; the poller re-enqueues them once it closes. All lookups happen before
// any change, so a forge error leaves the batch untouched.
func (e *Engine) holdBlocked(ctx context.Context, b *pg.Batch, entries []pg.QueueEntry) (bool, error) {
	blocked := make(map[int64][]forge.Dependency)
	for i := range entries {
		deps, err := forge.OpenDependencies(ctx, e.Forge, e.Owner, e.Repo, entries[i].PrNumber)
		if err != nil {
			return false, fmt.Errorf("check dependencies of PR #%d: %w", entries[i].PrNumber, err)
		}
		if len(deps) > 0 {
			blocked[entries[i].ID] = deps
		}
	}
	if len(blocked) == 0 {
		return false, nil
	}

	for i := range entries {
		ent := &entries[i]
		deps, ok := blocked[ent.ID]
		if !ok {
			continue
		}
		logutil.WarnIfErr(e.Forge.SetMQStatus(ctx, e.Owner, e.Repo, ent.PrHeadSha, forge.MQStatus{
			State: pg.CheckStatePending, Description: forge.BlockedStatus(deps, e.Owner, e.Repo), TargetURL: e.prURL(ent.PrNumber),
		}), "set mq status failed", "pr", ent.PrNumber)
		merge.SkipPendingMirroredChecks(ctx, e.Forge, e.Owner, e.Repo, ent.PrHeadSha)
		logutil.WarnIfErr(e.Forge.Comment(ctx, e.Owner, e.Repo, ent.PrNumber, forge.BlockedComment(deps, e.Owner, e.Repo)),
			"post comment failed", "pr", ent.PrNumber)
		// The next SaveBatch deletes EjectedIds from the queue.
		b.EjectedIds = append(b.EjectedIds, ent.ID)
	}
	b.CurrentIds = slices.DeleteFunc(b.CurrentIds, func(id int64) bool {
		_, ok := blocked[id]
		return ok
	})
	slog.Info("batch members held back by open dependencies", "batch", b.ID, "held", len(blocked), "current", len(b.CurrentIds))
	return true, nil
}
