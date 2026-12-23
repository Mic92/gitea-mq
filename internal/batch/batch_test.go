package batch_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/monitor"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

// fakeForge is a MockForge wired so CreateMergeBranch/MergeInto/FastForward
// behave like ghfake.hMerge: each merge encodes its parents, and a
// fast-forward is accepted iff the new SHA contains the current target tip.
type fakeForge struct {
	*forge.MockForge
	target   string // current tip of main
	conflict map[string]bool
	merged   map[int64]bool // PR -> reported merged by GetPR
}

func newFakeForge() *fakeForge {
	f := &fakeForge{
		MockForge: &forge.MockForge{},
		target:    "main0",
		conflict:  map[string]bool{},
		merged:    map[int64]bool{},
	}
	var tip string
	f.CreateMergeBranchFn = func(_ context.Context, _, _, _, head, _ string) (string, bool, error) {
		if f.conflict[head] {
			return "", true, nil
		}
		// Seed from the live target tip so each rebuild reflects what
		// HandlePass already landed.
		tip = fmt.Sprintf("m(%s,%s)", f.target, head)
		return tip, false, nil
	}
	f.MergeIntoFn = func(_ context.Context, _, _, _, head string) (string, bool, error) {
		if f.conflict[head] {
			return "", true, nil
		}
		tip = fmt.Sprintf("m(%s,%s)", tip, head)
		return tip, false, nil
	}
	f.FastForwardFn = func(_ context.Context, _, _, _, sha string) error {
		if !strings.Contains(sha, f.target) {
			return forge.ErrNotFastForward
		}
		f.target = sha
		return nil
	}
	f.GetPRFn = func(_ context.Context, _, _ string, n int64) (*forge.PR, error) {
		return &forge.PR{Number: n, Merged: f.merged[n], State: "open"}, nil
	}
	return f
}

func setup(t *testing.T, prs ...int64) (*batch.Engine, *fakeForge, *queue.Service, context.Context) {
	t.Helper()
	svc, ctx, repoID := testutil.TestQueueService(t)
	for _, n := range prs {
		if _, err := svc.Enqueue(ctx, repoID, n, fmt.Sprintf("sha%d", n), "main", false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f := newFakeForge()
	e := &batch.Engine{
		Forge:              f.MockForge,
		Queue:              svc,
		Owner:              "org",
		Repo:               "app",
		RepoID:             repoID,
		ExternalURL:        "http://mq",
		BatchMax:           0,
		MergedPollInterval: 1,
		MergedPollAttempts: 1,
	}
	return e, f, svc, ctx
}

func mustLive(t *testing.T, svc *queue.Service, ctx context.Context, repoID int64) *pg.Batch {
	t.Helper()
	b, err := svc.GetLiveBatch(ctx, repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if b == nil {
		t.Fatal("expected live batch")
	}
	return b
}

func TestFormAndBuild_Green(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20, 30)
	f.merged[10], f.merged[20], f.merged[30] = true, true, true

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateTesting || len(b.CurrentIds) != 3 || b.Builds != 1 {
		t.Fatalf("unexpected batch after build: %+v", b)
	}
	wantSHA := "m(m(m(main0,sha10),sha20),sha30)"
	if b.BranchSha.String != wantSHA {
		t.Fatalf("branch sha = %q, want %q", b.BranchSha.String, wantSHA)
	}
	// All current entries route check events via the batch SHA.
	for _, n := range []int64{10, 20, 30} {
		ent, _ := svc.GetEntry(ctx, e.RepoID, n)
		if ent.MergeBranchSha.String != wantSHA || !ent.ActiveBatchID.Valid {
			t.Fatalf("PR #%d not wired to batch: %+v", n, ent)
		}
	}
	// Exactly one pending status per member, on the first build only.
	if got := len(f.CallsTo("SetMQStatus")); got != 3 {
		t.Fatalf("SetMQStatus calls = %d, want 3", got)
	}

	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if f.target != wantSHA {
		t.Fatalf("target = %q, want fast-forward to %q", f.target, wantSHA)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 3 || b.Flaky {
		t.Fatalf("unexpected batch after pass: %+v", b)
	}
	for _, n := range []int64{10, 20, 30} {
		if ent, _ := svc.GetEntry(ctx, e.RepoID, n); ent != nil {
			t.Fatalf("PR #%d still queued after landing", n)
		}
	}
	if len(f.CallsTo("ClosePR")) != 0 {
		t.Fatalf("ClosePR called despite forge reporting merged")
	}

	// FormAndBuild is a no-op on an empty queue.
	if b2, err := e.FormAndBuild(ctx, "main"); err != nil || b2 != nil {
		t.Fatalf("FormAndBuild on empty queue: b=%v err=%v", b2, err)
	}
}

func TestBuild_ConflictEjectsAndContinues(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20, 30)
	f.conflict["sha20"] = true

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(b.CurrentIds); got != 2 {
		t.Fatalf("current after conflict = %d, want 2", got)
	}
	if !slices.Contains(b.EjectedIds, b.MemberIds[1]) {
		t.Fatalf("member #20 not ejected: %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 20); ent != nil {
		t.Fatal("ejected PR #20 still queued")
	}
	if b.BranchSha.String != "m(m(main0,sha10),sha30)" {
		t.Fatalf("branch sha = %q", b.BranchSha.String)
	}
}

// TestBisect_CulpritAt2 walks the canonical 4-PR scenario: [10,20,30,40] with
// #20 failing. Expected: [10,20]f → [10]p land → [20]f eject → [30,40]p land.
func TestBisect_CulpritAt2(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20, 30, 40)
	for _, n := range []int64{10, 30, 40} {
		f.merged[n] = true
	}

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}

	// Build 1: [10,20,30,40] fails.
	if err := e.HandleFail(ctx, b, "ci/test", "http://ci/1"); err != nil {
		t.Fatal(err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if b.Builds != 2 || len(b.CurrentIds) != 2 {
		t.Fatalf("after first split: builds=%d current=%d", b.Builds, len(b.CurrentIds))
	}
	// #30,#40 are off the branch; their routing SHA must be cleared so a late
	// event for build-1's SHA cannot reach them.
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 30); ent.MergeBranchSha.Valid {
		t.Fatal("pending member #30 still has merge_branch_sha")
	}

	// Build 2: [10,20] fails.
	if err := e.HandleFail(ctx, b, "ci/test", ""); err != nil {
		t.Fatal(err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if b.Builds != 3 || len(b.CurrentIds) != 1 {
		t.Fatalf("after second split: builds=%d current=%d", b.Builds, len(b.CurrentIds))
	}

	// Build 3: [10] passes → lands; pop [20].
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if !strings.Contains(f.target, "sha10") {
		t.Fatalf("target after landing #10 = %q", f.target)
	}

	// Build 4: [20] fails → eject; pop [30,40].
	if err := e.HandleFail(ctx, b, "ci/test", "http://ci/4"); err != nil {
		t.Fatal(err)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 20); ent != nil {
		t.Fatal("culprit #20 still queued")
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if len(b.CurrentIds) != 2 || b.Builds != 5 {
		t.Fatalf("after culprit eject: current=%d builds=%d", len(b.CurrentIds), b.Builds)
	}
	// Build 5 must start from the tip that already contains #10.
	if !strings.Contains(b.BranchSha.String, "sha10") {
		t.Fatalf("rebuild not on top of landed #10: %q", b.BranchSha.String)
	}

	// Build 5: [30,40] passes → done.
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 3 || len(b.EjectedIds) != 1 || b.Flaky {
		t.Fatalf("final: %+v", b)
	}
	if !strings.Contains(f.target, "sha40") {
		t.Fatalf("final target = %q", f.target)
	}
	// Status discipline: 4 pending (build 1) + 4 terminal = 8.
	if got := len(f.CallsTo("SetMQStatus")); got != 8 {
		t.Fatalf("SetMQStatus calls = %d, want 8", got)
	}
}

func TestBisect_BothHalvesPass_Flaky(t *testing.T) {
	e, f, _, ctx := setup(t, 10, 20)
	f.merged[10], f.merged[20] = true, true

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandleFail(ctx, b, "ci/flaky", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.HandlePass(ctx, b); err != nil { // [10]
		t.Fatal(err)
	}
	if err := e.HandlePass(ctx, b); err != nil { // [20]
		t.Fatal(err)
	}
	if !b.Flaky || b.State != pg.BatchStateDone || len(b.LandedIds) != 2 {
		t.Fatalf("expected flaky done with 2 landed: %+v", b)
	}
}

// TestHandleCheck_EvaluatesAndDispatches drives the engine via the public
// monitor entry point so the lock + guard + save + evaluate path is covered.
// HandlePass keeps the landing when the caller's context gets cancelled.
func TestHandlePass_ContextCanceledAfterFastForward(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}

	cctx, cancel := context.WithCancel(ctx)
	f.GetPRFn = func(_ context.Context, _, _ string, n int64) (*forge.PR, error) {
		cancel()
		return &forge.PR{Number: n, State: "open"}, nil
	}

	if err := e.HandlePass(cctx, b); err != nil {
		t.Fatalf("HandlePass: %v", err)
	}
	b, err = svc.GetBatch(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 2 || len(b.CurrentIds) != 0 {
		t.Fatalf("batch not landed: %+v", b)
	}
	for _, n := range []int64{10, 20} {
		if ent, _ := svc.GetEntry(ctx, e.RepoID, n); ent != nil {
			t.Fatalf("PR #%d still queued", n)
		}
	}
}

// A single up-to-date PR is landed by fast-forwarding to its head; no batch
// branch is built.
func TestBuild_UpToDateSingletonLandsHead(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	e.SkipIfUpToDate = true
	f.merged[10] = true
	f.FastForwardFn = func(_ context.Context, _, _, _, sha string) error {
		f.target = sha
		return nil
	}
	f.IsUpToDateFn = func(_ context.Context, _, _, base, head string) (bool, error) {
		return base == "main" && head == "sha10", nil
	}
	f.GetRequiredChecksFn = func(context.Context, string, string, string) ([]string, error) {
		return []string{"ci"}, nil
	}

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if b.BranchSha.String != "sha10" {
		t.Fatalf("branch sha = %q, want PR head", b.BranchSha.String)
	}
	if n := len(f.CallsTo("CreateMergeBranch")); n != 0 {
		t.Fatalf("CreateMergeBranch called %d times", n)
	}

	rep, _ := svc.GetEntry(ctx, e.RepoID, 10)
	if err := e.HandleCheck(ctx, rep, "ci", forge.Check{State: pg.CheckStateSuccess}); err != nil {
		t.Fatal(err)
	}
	if f.target != "sha10" {
		t.Fatalf("target = %q, want sha10", f.target)
	}
	if b, _ := svc.GetLiveBatch(ctx, e.RepoID, "main"); b != nil {
		t.Fatalf("batch still live: %+v", b)
	}
}

func TestHandleCheck_EvaluatesAndDispatches(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)
	f.merged[10], f.merged[20] = true, true
	f.GetRequiredChecksFn = func(_ context.Context, _, _, _ string) ([]string, error) {
		return []string{"ci"}, nil
	}

	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	rep, _ := svc.GetEntry(ctx, e.RepoID, 10)

	if err := e.HandleCheck(ctx, rep, "ci", forge.Check{State: pg.CheckStateSuccess}); err != nil {
		t.Fatal(err)
	}
	if b, _ := svc.GetLiveBatch(ctx, e.RepoID, "main"); b != nil {
		t.Fatalf("batch still live: %+v", b)
	}
	if !strings.Contains(f.target, "sha20") {
		t.Fatalf("target = %q", f.target)
	}
}

func TestHandlePass_NotFastForward_RetryThenCap(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	f.FastForwardFn = func(_ context.Context, _, _, _, _ string) error {
		return forge.ErrNotFastForward
	}

	b, _ := e.FormAndBuild(ctx, "main")
	for range batch.MaxFFRetries - 1 {
		if err := e.HandlePass(ctx, b); err != nil {
			t.Fatal(err)
		}
		b = mustLive(t, svc, ctx, e.RepoID)
		if b.State != pg.BatchStateTesting {
			t.Fatalf("expected rebuild, state=%s retries=%d", b.State, b.FfRetries)
		}
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone || len(b.EjectedIds) != 1 {
		t.Fatalf("expected eject after cap: %+v", b)
	}
}

func TestHandlePass_PushDenied(t *testing.T) {
	e, f, _, ctx := setup(t, 10, 20)
	f.FastForwardFn = func(_ context.Context, _, _, branch, _ string) error {
		return &forge.PushDeniedError{Branch: branch, Message: "user not in whitelist"}
	}

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone || len(b.EjectedIds) != 2 {
		t.Fatalf("expected both ejected: %+v", b)
	}
	var found bool
	for _, c := range f.CallsTo("Comment") {
		if strings.Contains(c.Args[3].(string), "push whitelist") {
			found = true
		}
	}
	if !found {
		t.Fatal("expected actionable whitelist hint in comment")
	}
}

func TestEnsureMergedOrClose_FallsBackToClose(t *testing.T) {
	e, f, _, ctx := setup(t, 10)
	// merged[10] left false → poll never sees it merged.

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if got := len(f.CallsTo("ClosePR")); got != 1 {
		t.Fatalf("ClosePR calls = %d, want 1", got)
	}
}

func TestOnMemberRemoved(t *testing.T) {
	e, _, svc, ctx := setup(t, 10, 20, 30, 40)
	b, _ := e.FormAndBuild(ctx, "main")

	// Split so #30,#40 are pending.
	if err := e.HandleFail(ctx, b, "ci", ""); err != nil {
		t.Fatal(err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	shaBefore := b.BranchSha.String

	// Remove #40 (pending only) → no rebuild.
	ent40, _ := svc.GetEntry(ctx, e.RepoID, 40)
	if err := e.OnMemberRemoved(ctx, "main", b.ID, ent40.ID); err != nil {
		t.Fatal(err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if b.BranchSha.String != shaBefore || b.Builds != 2 {
		t.Fatalf("pending removal triggered rebuild: %+v", b)
	}

	// Remove #10 (current) → rebuild trimmed.
	ent10, _ := svc.GetEntry(ctx, e.RepoID, 10)
	if err := e.OnMemberRemoved(ctx, "main", b.ID, ent10.ID); err != nil {
		t.Fatal(err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if b.Builds != 3 || len(b.CurrentIds) != 1 {
		t.Fatalf("current removal did not rebuild: builds=%d current=%v", b.Builds, b.CurrentIds)
	}
}

// At the cap only a PR that fails on its own is ejected; the rest still land.
func TestBisectMaxSteps(t *testing.T) {
	prs := []int64{10, 20, 30, 40, 50, 60, 70, 80}
	e, f, svc, ctx := setup(t, prs...)
	e.BisectMaxSteps = 3
	for _, n := range prs {
		f.merged[n] = true
	}
	culprit, _ := svc.GetEntry(ctx, e.RepoID, 30)

	b, _ := e.FormAndBuild(ctx, "main")
	for range 3 { // builds of 8, 4 and 2 PRs; the third hits the cap
		if err := e.HandleFail(ctx, b, "ci", ""); err != nil {
			t.Fatal(err)
		}
	}

	var tested []int64
	for b.State != pg.BatchStateDone {
		if len(b.CurrentIds) != 1 {
			t.Fatalf("after the cap %d members are tested together", len(b.CurrentIds))
		}
		id := b.CurrentIds[0]
		tested = append(tested, id)
		var err error
		if id == culprit.ID {
			err = e.HandleFail(ctx, b, "ci", "")
		} else {
			err = e.HandlePass(ctx, b)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(tested) != len(prs) || !slices.IsSorted(tested) {
		t.Fatalf("tested %v, want all %d members in queue order", tested, len(prs))
	}
	if len(b.LandedIds) != len(prs)-1 || !slices.Equal(b.EjectedIds, []int64{culprit.ID}) {
		t.Fatalf("landed=%v ejected=%v, want only the culprit ejected", b.LandedIds, b.EjectedIds)
	}
}

func TestFormAndBuild_RespectsLive(t *testing.T) {
	e, _, _, ctx := setup(t, 10, 20)
	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if b, err := e.FormAndBuild(ctx, "main"); err != nil || b != nil {
		t.Fatalf("second FormAndBuild should be a no-op: b=%v err=%v", b, err)
	}
}

// A transient Build error leaves the row forming; the next FormAndBuild must
// retry it instead of no-oping until restart.
func TestFormAndBuild_RetriesForming(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)

	want := errors.New("boom")
	var calls int
	e.Forge = stackerForge{Forge: f, fn: func() (string, []forge.MergeStep, error) {
		calls++
		if calls == 1 {
			return "", nil, want
		}
		return "tip", make([]forge.MergeStep, 2), nil
	}}
	if _, err := e.FormAndBuild(ctx, "main"); !errors.Is(err, want) {
		t.Fatalf("first build: err=%v", err)
	}
	live := mustLive(t, svc, ctx, e.RepoID)
	if live.State != pg.BatchStateForming {
		t.Fatalf("want forming after error, got %s", live.State)
	}
	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	live = mustLive(t, svc, ctx, e.RepoID)
	if live.State != pg.BatchStateTesting || calls != 2 {
		t.Fatalf("retry did not rebuild: state=%s calls=%d", live.State, calls)
	}
}

type stackerForge struct {
	forge.Forge
	fn func() (string, []forge.MergeStep, error)
}

func (s stackerForge) StackMerges(context.Context, string, string, string, []string, string) (string, []forge.MergeStep, error) {
	return s.fn()
}

func TestHandleCheck_DropsStaleSHA(t *testing.T) {
	// A late failure for a superseded build SHA must neither bisect the new
	// build nor pollute its check ledger.
	e, f, svc, ctx := setup(t, 10, 20)
	b, _ := e.FormAndBuild(ctx, "main")

	stale, _ := svc.GetEntry(ctx, e.RepoID, 10)

	// Simulate a target-branch move so the rebuild yields a different SHA.
	f.target = "main1"
	if err := e.Build(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.BranchSha.String == stale.MergeBranchSha.String {
		t.Fatalf("rebuild produced same sha %q", b.BranchSha.String)
	}

	if err := e.HandleCheck(ctx, stale, "ci", forge.Check{State: pg.CheckStateFailure}); err != nil {
		t.Fatal(err)
	}
	got := mustLive(t, svc, ctx, e.RepoID)
	if got.Builds != b.Builds {
		t.Fatalf("stale event mutated batch: builds %d → %d", b.Builds, got.Builds)
	}
	if cs, _ := svc.GetCheckStatuses(ctx, stale.ID); len(cs) != 0 {
		t.Fatalf("stale check persisted: %+v", cs)
	}
}

func TestPendingDrop(t *testing.T) {
	e, _, svc, ctx := setup(t, 10, 20, 30)
	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandleFail(ctx, b, "ci", ""); err != nil {
		t.Fatal(err)
	}
	// pending now [[id20,id30]]; drop both → next() finishes the batch.
	for _, n := range []int64{20, 30} {
		ent, _ := svc.GetEntry(ctx, e.RepoID, n)
		if err := e.OnMemberRemoved(ctx, "main", b.ID, ent.ID); err != nil {
			t.Fatal(err)
		}
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if err := e.HandleFail(ctx, b, "ci", ""); err != nil { // singleton [10] fails
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone {
		t.Fatalf("expected done, got %+v", b)
	}
}

// stackFor makes PR top the head of a stack whose lower members are
// numbered top-2, top-1 with heads "sha<N>".
func stackFor(f *fakeForge, top int64) {
	prev := f.ResolveStackFn
	f.ResolveStackFn = func(ctx context.Context, o, r string, n int64) (*forge.Stack, error) {
		if n != top {
			if prev != nil {
				return prev(ctx, o, r, n)
			}
			return nil, nil
		}
		return &forge.Stack{BaseBranch: "main", PRs: []forge.StackPR{
			{Number: top - 2, HeadSHA: fmt.Sprintf("sha%d", top-2)},
			{Number: top - 1, HeadSHA: fmt.Sprintf("sha%d", top-1)},
			{Number: top, HeadSHA: fmt.Sprintf("sha%d", top)},
		}}, nil
	}
	f.IsUpToDateFn = func(_ context.Context, _, _, _, head string) (bool, error) {
		return strings.Contains(head, f.target), nil
	}
}

func callIndex(f *fakeForge, pred func(forge.MockCall) bool) int {
	return slices.IndexFunc(f.Calls, pred)
}

func isMQSuccess(sha string) func(forge.MockCall) bool {
	return func(c forge.MockCall) bool {
		return c.Method == "SetMQStatus" && c.Args[2] == sha && c.Args[3].(forge.MQStatus).State == pg.CheckStateSuccess
	}
}

// After a fast-forward GitHub marks only the bottom PR merged, so a stack
// lands through the forge's stack merge with every member head green first.
func TestHandlePass_StackEntryLandsViaMergePR(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	stackFor(f, 10)
	f.merged[10] = true
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 1

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}

	if n := len(f.CallsTo("FastForward")); n != 0 {
		t.Fatalf("FastForward called %d times for a stack", n)
	}
	merges := f.CallsTo("MergePR")
	if len(merges) != 1 || merges[0].Args[2].(int64) != 10 {
		t.Fatalf("MergePR calls = %+v", merges)
	}
	mergeAt := callIndex(f, func(c forge.MockCall) bool { return c.Method == "MergePR" })
	for _, sha := range []string{"sha8", "sha9", "sha10"} {
		if i := callIndex(f, isMQSuccess(sha)); i < 0 || i > mergeAt {
			t.Fatalf("success status on %s at call %d, MergePR at %d", sha, i, mergeAt)
		}
	}
	if n := len(f.CallsTo("ClosePR")) + len(f.CallsTo("Comment")); n != 0 {
		t.Fatalf("ClosePR/Comment called %d times for a stack landing", n)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 1 {
		t.Fatalf("batch = %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("landed stack entry still queued")
	}
	if !e.RecentlyLanded(10, "sha10") {
		t.Fatal("landed stack top not remembered")
	}
	if e.RecentlyLanded(10, "other") {
		t.Fatal("different head must not count as landed")
	}
}

// A stack never shares a batch: [plain, stack, plain] lands as FF, merge-PR,
// FF in queue order.
func TestFormAndBuild_StackEntryIsNotBatched(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20, 30)
	stackFor(f, 20)
	for _, n := range []int64{10, 20, 30} {
		f.merged[n] = true
	}
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 1

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	ent10, _ := svc.GetEntry(ctx, e.RepoID, 10)
	if len(b.CurrentIds) != 1 || b.CurrentIds[0] != ent10.ID {
		t.Fatalf("first batch current = %v, want only #10", b.CurrentIds)
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	ent20, _ := svc.GetEntry(ctx, e.RepoID, 20)
	if b.State != pg.BatchStateTesting || len(b.CurrentIds) != 1 || b.CurrentIds[0] != ent20.ID {
		t.Fatalf("after #10: %+v", b)
	}
	if n := len(f.CallsTo("MergePR")); n != 0 {
		t.Fatalf("MergePR called before the stack's turn")
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	ent30, _ := svc.GetEntry(ctx, e.RepoID, 30)
	if len(b.CurrentIds) != 1 || b.CurrentIds[0] != ent30.ID {
		t.Fatalf("after stack: %+v", b)
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}

	var seq []string
	for _, c := range f.Calls {
		switch c.Method {
		case "FastForward":
			seq = append(seq, "ff")
		case "MergePR":
			seq = append(seq, fmt.Sprintf("merge#%d", c.Args[2]))
		}
	}
	if got := strings.Join(seq, ","); got != "ff,merge#20,ff" {
		t.Fatalf("landing order = %s", got)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 3 {
		t.Fatalf("batch = %+v", b)
	}
}

// GitHub answers 202 to a stack merge and can still drop it, e.g. for an
// unresolved review thread.
func TestHandlePass_UnfinishedStackMergeEjects(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	stackFor(f, 10)
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 2

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 0 || len(b.EjectedIds) != 1 {
		t.Fatalf("batch = %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("unmerged stack still queued")
	}
	if n := len(f.CallsTo("Comment")); n != 1 {
		t.Fatalf("got %d comments, want 1", n)
	}
	if e.RecentlyLanded(10, "sha10") {
		t.Fatal("dropped merge must not block re-scheduling")
	}
}

func TestHandlePass_StackMergeErrorEjects(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	stackFor(f, 10)
	e.MergeLabel = "merge-queue"
	f.MergePRFn = func(context.Context, string, string, int64) error {
		return errors.New("required check lint is failing on #9")
	}

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("FastForward")); n != 0 {
		t.Fatalf("FastForward called after MergePR failed")
	}
	comments := f.CallsTo("Comment")
	if len(comments) != 1 || !strings.Contains(comments[0].Args[3].(string), "required check lint is failing on #9") {
		t.Fatalf("comments = %+v", comments)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("entry not ejected")
	}
	if len(f.CallsTo("RemoveLabel")) == 0 {
		t.Fatal("merge intent not withdrawn")
	}
	if e.RecentlyLanded(10, "sha10") {
		t.Fatal("failed merge must not be remembered as landed")
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 0 {
		t.Fatalf("batch = %+v", b)
	}
}

// If the target moved after the batch was built, the stack merge would land
// untested content: rebuild instead of calling the forge.
func TestHandlePass_StackTargetMovedRebuilds(t *testing.T) {
	e, f, _, ctx := setup(t, 10)
	stackFor(f, 10)
	f.merged[10] = true
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 1

	b, _ := e.FormAndBuild(ctx, "main")
	f.target = "main1"
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("MergePR")); n != 0 {
		t.Fatalf("MergePR called on a stale build")
	}
	if b.State != pg.BatchStateTesting || b.FfRetries != 1 || b.Builds != 2 || !strings.Contains(b.BranchSha.String, "main1") {
		t.Fatalf("batch not rebuilt on the new tip: %+v", b)
	}
}

// A poll that fetched check states before the batch landed applies them
// afterwards, once landing has already closed the pending mirrors.
func TestApplyCheck_LateCheckAfterLandingAddsNoMirror(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	f.merged[10] = true
	f.GetRequiredChecksFn = func(_ context.Context, _, _, _ string) ([]string, error) {
		return []string{"ci"}, nil
	}
	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	rep, _ := svc.GetEntry(ctx, e.RepoID, 10)
	deps := &monitor.Deps{Forge: f.MockForge, Queue: svc, Owner: "org", Repo: "app", RepoID: e.RepoID, Batch: e}

	if err := monitor.ApplyCheck(ctx, deps, rep, "ci", forge.Check{State: pg.CheckStateSuccess}); err != nil {
		t.Fatal(err)
	}
	if b, _ := svc.GetLiveBatch(ctx, e.RepoID, "main"); b != nil {
		t.Fatalf("batch still live: %+v", b)
	}
	if !slices.ContainsFunc(f.CallsTo("MirrorCheck"), func(c forge.MockCall) bool {
		return c.Args[3] == forge.MirrorContextPrefix+"ci"
	}) {
		t.Fatal("check for the testing batch was not mirrored")
	}

	if err := monitor.ApplyCheck(ctx, deps, rep, "lint", forge.Check{State: pg.CheckStatePending}); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.CallsTo("MirrorCheck") {
		if c.Args[3] == forge.MirrorContextPrefix+"lint" {
			t.Fatalf("mirrored a check for a landed batch: %+v", c)
		}
	}
}

func refKeeper(f *fakeForge) map[string]string {
	refs := map[string]string{}
	f.SetRefFn = func(_ context.Context, _, _, ref, sha string) error {
		refs[ref] = sha
		return nil
	}
	f.DeleteRefFn = func(_ context.Context, _, _, ref string) error {
		delete(refs, ref)
		return nil
	}
	f.ListRefsFn = func(_ context.Context, _, _, prefix string) (map[string]string, error) {
		out := map[string]string{}
		for ref, sha := range refs {
			if strings.HasPrefix(ref, prefix) {
				out[ref] = sha
			}
		}
		return out, nil
	}
	return refs
}

// The run of an earlier build may not have started yet.
func TestRunRef_KeptUntilBatchDone(t *testing.T) {
	e, f, _, ctx := setup(t, 10, 20)
	refs := refKeeper(f)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	first := b.BranchSha.String
	if refs[batch.RunRef(b.ID, first)] != first {
		t.Fatalf("build did not pin %q: %v", first, refs)
	}
	if len(refs) != 1 {
		t.Fatalf("build pinned %d refs, want 1: %v", len(refs), refs)
	}

	if err := e.HandleFail(ctx, b, "ci", ""); err != nil {
		t.Fatal(err)
	}
	second := b.BranchSha.String
	if second == first {
		t.Fatal("rebuild produced the same tip")
	}
	if refs[batch.RunRef(b.ID, first)] != first {
		t.Fatalf("rebuild dropped the previous pin: %v", refs)
	}
	if refs[batch.RunRef(b.ID, second)] != second {
		t.Fatalf("rebuild did not pin %q: %v", second, refs)
	}

	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	third := b.BranchSha.String
	if _, ok := refs[batch.RunRef(b.ID, third)]; !ok {
		t.Fatalf("next build did not pin %q: %v", third, refs)
	}
	if _, ok := refs[batch.RunRef(b.ID, first)]; !ok {
		t.Fatalf("previous pin dropped before the batch ended: %v", refs)
	}
	if _, ok := refs[batch.RunRef(b.ID, second)]; !ok {
		t.Fatalf("previous pin dropped before the batch ended: %v", refs)
	}

	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone {
		t.Fatalf("expected done, got %+v", b)
	}
	if len(refs) != 0 {
		t.Fatalf("pins left after the batch ended: %v", refs)
	}
}

func TestRunRef_StartupDropsOnlyFinished(t *testing.T) {
	e, f, _, ctx := setup(t, 10)
	refs := refKeeper(f)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	live := batch.RunRef(b.ID, b.BranchSha.String)
	dead := batch.RunRef(b.ID+100, "0123456789abcdef0123456789abcdef01234567")
	refs[dead] = "0123456789abcdef0123456789abcdef01234567"

	if err := e.ReconcileLive(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := refs[live]; !ok {
		t.Fatalf("live batch's pin dropped: %v", refs)
	}
	if _, ok := refs[dead]; ok {
		t.Fatalf("stale pin kept across restart: %v", refs)
	}
}

func enqueue(t *testing.T, e *batch.Engine, prs ...int64) {
	t.Helper()
	for _, n := range prs {
		if _, err := e.Queue.Enqueue(t.Context(), e.RepoID, n, fmt.Sprintf("sha%d", n), "main", false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJoinLate(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)
	e.JoinWindow, e.BatchMax = time.Hour, 3
	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	enqueue(t, e, 30, 40)
	if err := e.JoinLate(ctx, "main"); err != nil {
		t.Fatal(err)
	}

	b := mustLive(t, svc, ctx, e.RepoID)
	wantSHA := "m(m(m(main0,sha10),sha20),sha30)"
	if b.State != pg.BatchStateTesting || b.BranchSha.String != wantSHA {
		t.Fatalf("batch not rebuilt with #30: %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 30); ent.MergeBranchSha.String != wantSHA || ent.ActiveBatchID.Int64 != b.ID {
		t.Fatalf("#30 not routed to the batch: %+v", ent)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 40); ent.State != pg.EntryStateQueued {
		t.Fatalf("#40 exceeds BatchMax: %+v", ent)
	}

	f.merged[10], f.merged[20], f.merged[30] = true, true, true
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if len(b.LandedIds) != 3 || b.Flaky {
		t.Fatalf("want 3 landed and not flaky: %+v", b)
	}
}

// The old build does not contain the joiners, so it must not land once they
// are members, even if the rebuild fails.
func TestJoinLate_FailedRebuildDoesNotLandOldBuild(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)
	e.JoinWindow = time.Hour
	if _, err := e.FormAndBuild(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	enqueue(t, e, 30)
	b := mustLive(t, svc, ctx, e.RepoID)
	ent, _ := svc.GetEntry(ctx, e.RepoID, 30)
	if err := svc.JoinBatch(ctx, b, []int64{ent.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.HandlePass(ctx, mustLive(t, svc, ctx, e.RepoID)); err != nil {
		t.Fatal(err)
	}
	if f.target != "main0" {
		t.Fatalf("landed %s without #30", f.target)
	}
}

func TestJoinLate_StaysOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members []int64
		prepare func(*testing.T, *batch.Engine, *fakeForge, *pg.Batch)
	}{
		{"window over", []int64{10, 20}, func(_ *testing.T, e *batch.Engine, _ *fakeForge, _ *pg.Batch) { e.JoinWindow = 1 }},
		{"batch full", []int64{10, 20}, func(_ *testing.T, e *batch.Engine, _ *fakeForge, _ *pg.Batch) { e.BatchMax = 2 }},
		{"joiner is a stack top", []int64{10, 20}, func(_ *testing.T, _ *batch.Engine, f *fakeForge, _ *pg.Batch) { stackFor(f, 30) }},
		{"batch is a stack top", []int64{20}, func(_ *testing.T, _ *batch.Engine, f *fakeForge, _ *pg.Batch) { stackFor(f, 20) }},
		{"bisecting", []int64{10, 20}, func(t *testing.T, e *batch.Engine, _ *fakeForge, b *pg.Batch) {
			if err := e.HandleFail(t.Context(), b, "ci", ""); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, svc, ctx := setup(t, tc.members...)
			e.JoinWindow = time.Hour
			b, err := e.FormAndBuild(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			tc.prepare(t, e, f, b)
			enqueue(t, e, 30)
			before := mustLive(t, svc, ctx, e.RepoID).BranchSha
			if err := e.JoinLate(ctx, "main"); err != nil {
				t.Fatal(err)
			}
			ent, _ := svc.GetEntry(ctx, e.RepoID, 30)
			if after := mustLive(t, svc, ctx, e.RepoID).BranchSha; after != before || ent.State != pg.EntryStateQueued {
				t.Fatalf("batch %v -> %v, #30 %s", before, after, ent.State)
			}
		})
	}
}
