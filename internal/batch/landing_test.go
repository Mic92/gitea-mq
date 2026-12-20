package batch_test

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/metrics"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

// noStats feeds the metrics handler an empty queue so only counters remain.
type noStats struct{}

func (noStats) List() []forge.RepoRef { return nil }

func (noStats) EntryStats(context.Context) ([]pg.QueueEntryStatsRow, error) { return nil, nil }

func (noStats) LiveBatchStats(context.Context) ([]pg.LiveBatchStatsRow, error) { return nil, nil }

// dequeued scrapes the prs_dequeued_total counter for org/app and reason.
func dequeued(t *testing.T, reason metrics.Reason) float64 {
	t.Helper()
	return scrapeCounter(t, `gitea_mq_prs_dequeued_total{forge="gitea",owner="org",reason="`+string(reason)+`",repo="app"} `)
}

// buildErrors scrapes the batch_build_errors_total counter for org/app.
func buildErrors(t *testing.T) float64 {
	t.Helper()
	return scrapeCounter(t, `gitea_mq_batch_build_errors_total{forge="gitea",owner="org",repo="app"} `)
}

func scrapeCounter(t *testing.T, want string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler(noStats{}, noStats{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	sc := bufio.NewScanner(strings.NewReader(rec.Body.String()))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), want); ok {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	return 0
}

func commentsTo(f *fakeForge, pr int64) []string {
	var out []string
	for _, c := range f.CallsTo("Comment") {
		if c.Args[2].(int64) == pr {
			out = append(out, c.Args[3].(string))
		}
	}
	return out
}

func countAdvance(e *batch.Engine) *int {
	n := 0
	e.Advance = func() { n++ }
	return &n
}

// GitHub can answer a ref update with 200 and still leave the branch where it
// was; the batch must not be reported as landed.
func TestHandlePass_FastForwardNotVisibleEjects(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)
	e.LandedPollInterval, e.LandedPollAttempts = 1, 2
	advanced := countAdvance(e)
	f.FastForwardFn = func(context.Context, string, string, string, string) error { return nil }
	f.IsUpToDateFn = func(context.Context, string, string, string, string) (bool, error) { return false, nil }
	before := dequeued(t, metrics.ReasonNotLanded)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	tested := b.BranchSha.String
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}

	if b.State != pg.BatchStateDone || len(b.LandedIds) != 0 || len(b.EjectedIds) != 2 {
		t.Fatalf("batch = %+v", b)
	}
	for _, n := range []int64{10, 20} {
		if ent, _ := svc.GetEntry(ctx, e.RepoID, n); ent != nil {
			t.Fatalf("PR #%d still queued after an unverified landing", n)
		}
		cs := commentsTo(f, n)
		if len(cs) != 1 || !strings.Contains(cs[0], tested) || !strings.Contains(cs[0], "main0") {
			t.Fatalf("PR #%d comments = %q, want the tested sha and the real tip", n, cs)
		}
	}
	if n := len(f.CallsTo("ClosePR")); n != 0 {
		t.Fatalf("ClosePR called %d times for PRs that did not land", n)
	}
	if *advanced != 1 {
		t.Fatalf("queue advanced %d times, want 1", *advanced)
	}
	if got := dequeued(t, metrics.ReasonNotLanded) - before; got != 2 {
		t.Fatalf("not_landed ejections = %v, want 2", got)
	}
}

// A push to the target right after ours must not read as a failed landing.
func TestHandlePass_TargetMovedPastTestedSHAIsLanded(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	f.merged[10] = true
	e.LandedPollInterval, e.LandedPollAttempts = 1, 1
	ff := f.FastForwardFn
	f.FastForwardFn = func(ctx context.Context, o, r, br, sha string) error {
		if err := ff(ctx, o, r, br, sha); err != nil {
			return err
		}
		f.target = "later(" + sha + ")"
		return nil
	}
	f.IsUpToDateFn = func(_ context.Context, _, _, base, head string) (bool, error) {
		return strings.Contains(head, base), nil
	}

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 1 || len(b.EjectedIds) != 0 {
		t.Fatalf("batch = %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("landed PR still queued")
	}
}

// Without a readable target the outcome is unknown: keep the batch so the
// next check event retries instead of ejecting PRs that may have landed.
func TestHandlePass_TargetUnreadableKeepsBatch(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	e.LandedPollInterval, e.LandedPollAttempts = 1, 2
	f.BranchSHAFn = func(context.Context, string, string, string) (string, error) {
		return "", errors.New("502 bad gateway")
	}

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("HandlePass err = %v, want the read failure", err)
	}
	b = mustLive(t, svc, ctx, e.RepoID)
	if b.State != pg.BatchStateTesting || len(b.CurrentIds) != 1 {
		t.Fatalf("batch = %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent == nil {
		t.Fatal("entry dropped although the landing is unknown")
	}
}

// merge-async answers 202 and can fail later (here: a member with an
// unresolved thread under required_review_thread_resolution).
func TestHandlePass_StackMergeNeverCompletesEjects(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	stackFor(f, 10)
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 2
	advanced := countAdvance(e)
	f.merged[8] = true
	getPR := f.GetPRFn
	f.GetPRFn = func(ctx context.Context, o, r string, n int64) (*forge.PR, error) {
		pr, err := getPR(ctx, o, r, n)
		if err == nil && !pr.Merged {
			pr.MergeableState = "blocked"
		}
		return pr, err
	}
	merged := false
	f.MergePRFn = func(context.Context, string, string, int64) error {
		merged = true
		return nil
	}
	f.MergeBlockersFn = func(context.Context, string, string, string, []int64) (map[int64][]string, error) {
		if !merged {
			return nil, nil
		}
		return map[int64][]string{9: {"1 unresolved review thread"}}, nil
	}
	before := dequeued(t, metrics.ReasonNotLanded)

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}

	if b.State != pg.BatchStateDone || len(b.LandedIds) != 0 {
		t.Fatalf("batch = %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("unmerged stack top still queued")
	}
	cs := commentsTo(f, 10)
	if len(cs) != 1 {
		t.Fatalf("comments on #10 = %q", cs)
	}
	for _, want := range []string{"#9", "#10", "blocked", "1 unresolved review thread", "Merged: #8"} {
		if !strings.Contains(cs[0], want) {
			t.Fatalf("comment %q lacks %q", cs[0], want)
		}
	}
	if e.RecentlyLanded(10, "sha10") {
		t.Fatal("a stack merge that never completed must not block re-enqueue")
	}
	if *advanced != 1 {
		t.Fatalf("queue advanced %d times, want 1", *advanced)
	}
	if got := dequeued(t, metrics.ReasonNotLanded) - before; got != 1 {
		t.Fatalf("not_landed ejections = %v, want 1", got)
	}
}

// A blocked stack member is found before the batch branch is built, so no CI
// run is spent on it, and the queue moves on to the next PR.
func TestBuild_BlockedStackMemberSkipsCI(t *testing.T) {
	e, f, svc, ctx := setup(t, 10, 20)
	stackFor(f, 10)
	f.MergeBlockersFn = func(_ context.Context, _, _, base string, numbers []int64) (map[int64][]string, error) {
		if base != "main" || !slices.Equal(numbers, []int64{8, 9, 10}) {
			t.Errorf("MergeBlockers(%q, %v)", base, numbers)
		}
		return map[int64][]string{9: {"2 unresolved review threads"}}, nil
	}
	before := dequeued(t, metrics.ReasonNotMergeable)

	b, err := e.FormAndBuild(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range f.CallsTo("CreateMergeBranch") {
		if c.Args[3] == "sha10" {
			t.Fatal("blocked stack was built for CI")
		}
	}
	cs := commentsTo(f, 10)
	if len(cs) != 1 || !strings.Contains(cs[0], "#9") || !strings.Contains(cs[0], "2 unresolved review threads") {
		t.Fatalf("comments on #10 = %q", cs)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("blocked stack top still queued")
	}
	ent20, _ := svc.GetEntry(ctx, e.RepoID, 20)
	if b.State != pg.BatchStateTesting || !slices.Equal(b.CurrentIds, []int64{ent20.ID}) {
		t.Fatalf("queue did not move on to #20: %+v", b)
	}
	if got := dequeued(t, metrics.ReasonNotMergeable) - before; got != 1 {
		t.Fatalf("not_mergeable ejections = %v, want 1", got)
	}
}

// A thread opened while the stack was in CI is caught before merge-async.
func TestHandlePass_StackBlockedAfterCISkipsMerge(t *testing.T) {
	e, f, svc, ctx := setup(t, 10)
	stackFor(f, 10)
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 1
	blocked := false
	f.MergeBlockersFn = func(context.Context, string, string, string, []int64) (map[int64][]string, error) {
		if !blocked {
			return nil, nil
		}
		return map[int64][]string{8: {"has changes requested"}}, nil
	}

	b, _ := e.FormAndBuild(ctx, "main")
	blocked = true
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("MergePR")); n != 0 {
		t.Fatalf("MergePR called %d times on a blocked stack", n)
	}
	cs := commentsTo(f, 10)
	if len(cs) != 1 || !strings.Contains(cs[0], "#8") || !strings.Contains(cs[0], "has changes requested") {
		t.Fatalf("comments on #10 = %q", cs)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("blocked stack top still queued")
	}
	if b.State != pg.BatchStateDone {
		t.Fatalf("batch = %+v", b)
	}
}

// failedStackMerge makes #10 top a stack of #8..#10 whose tested build
// contains every member head, and whose async merge fails with msg (or stays
// pending when msg is "").
func failedStackMerge(t *testing.T, msg string) (*batch.Engine, *fakeForge, *queue.Service, context.Context) {
	t.Helper()
	e, f, svc, ctx := setup(t, 10)
	stackFor(f, 10)
	e.StackMergedPollInterval, e.StackMergedPollAttempts = 1, 50
	e.LandedPollInterval, e.LandedPollAttempts = 1, 1
	// The build merges the top, whose history holds the lower heads.
	f.IsUpToDateFn = func(_ context.Context, _, _, base, head string) (bool, error) {
		switch base {
		case "main":
			return strings.Contains(head, f.target), nil
		case "sha8", "sha9":
			return strings.Contains(head, "sha10"), nil
		}
		return strings.Contains(head, base), nil
	}
	f.LastMergeResultFn = func(context.Context, string, string, int64) (*forge.MergeResult, error) {
		if len(f.CallsTo("MergePR")) == 0 {
			return nil, nil
		}
		if msg == "" {
			return &forge.MergeResult{Status: forge.MergePending}, nil
		}
		return &forge.MergeResult{Status: forge.MergeFailed, Message: msg}, nil
	}
	return e, f, svc, ctx
}

// Production: merge-async answered 202 and then failed for an App-side
// reason while every member was mergeable. The tested SHA holds every
// member, so the stack lands like a batch.
func TestHandlePass_FailedStackMergeLandsByFastForward(t *testing.T) {
	e, f, svc, ctx := failedStackMerge(t, "Repository rule violations found")
	advanced := countAdvance(e)

	b, _ := e.FormAndBuild(ctx, "main")
	tested := b.BranchSha.String
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}

	if f.target != tested {
		t.Fatalf("target = %q, want fast-forward to %q", f.target, tested)
	}
	if b.State != pg.BatchStateDone || len(b.LandedIds) != 1 || len(b.EjectedIds) != 0 {
		t.Fatalf("batch = %+v", b)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("landed stack top still queued")
	}
	for _, n := range []int64{8, 9, 10} {
		cs := commentsTo(f, n)
		if len(cs) != 1 || !strings.Contains(cs[0], tested) || !strings.Contains(cs[0], "Repository rule violations found") {
			t.Fatalf("PR #%d comments = %q", n, cs)
		}
		if !slices.ContainsFunc(f.CallsTo("ClosePR"), func(c forge.MockCall) bool { return c.Args[2].(int64) == n }) {
			t.Fatalf("PR #%d not closed after landing", n)
		}
	}
	if *advanced != 1 {
		t.Fatalf("queue advanced %d times, want 1", *advanced)
	}
	// The failure is read as soon as it is reported, not after the full wait.
	if n := len(f.CallsTo("LastMergeResult")); n > 3 {
		t.Fatalf("LastMergeResult polled %d times after it reported failed", n)
	}
}

func TestHandlePass_FailedStackMergeTargetMovedEjects(t *testing.T) {
	e, f, svc, ctx := failedStackMerge(t, "rule violations")
	f.MergePRFn = func(context.Context, string, string, int64) error {
		f.target = "main1" // someone pushed while GitHub was merging
		return nil
	}

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("FastForward")); n != 0 {
		t.Fatalf("FastForward called %d times onto a moved target", n)
	}
	if n := len(f.CallsTo("ClosePR")); n != 0 {
		t.Fatalf("ClosePR called %d times though nothing landed", n)
	}
	cs := commentsTo(f, 10)
	if len(cs) != 1 || !strings.Contains(cs[0], "rule violations") || !strings.Contains(cs[0], "moved") {
		t.Fatalf("comments = %q", cs)
	}
	if ent, _ := svc.GetEntry(ctx, e.RepoID, 10); ent != nil {
		t.Fatal("stack top still queued")
	}
}

func TestHandlePass_FailedStackMergeMemberNotInBuildEjects(t *testing.T) {
	e, f, _, ctx := failedStackMerge(t, "rule violations")
	isUp := f.IsUpToDateFn
	f.IsUpToDateFn = func(ctx context.Context, o, r, base, head string) (bool, error) {
		if base == "sha8" {
			return false, nil
		}
		return isUp(ctx, o, r, base, head)
	}

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("FastForward")); n != 0 {
		t.Fatalf("FastForward called %d times with a member missing from the build", n)
	}
	if cs := commentsTo(f, 10); len(cs) != 1 || !strings.Contains(cs[0], "#8") || !strings.Contains(cs[0], "not in the tested commit") {
		t.Fatalf("comments = %q", cs)
	}
}

// A merge GitHub still reports pending may yet run; landing it a second way
// could put every member on the target twice.
func TestHandlePass_PendingStackMergeIsNotFastForwarded(t *testing.T) {
	e, f, _, ctx := failedStackMerge(t, "")
	e.StackMergedPollAttempts = 3

	b, _ := e.FormAndBuild(ctx, "main")
	if err := e.HandlePass(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n := len(f.CallsTo("FastForward")); n != 0 {
		t.Fatalf("FastForward called %d times while the forge merge is pending", n)
	}
	if cs := commentsTo(f, 10); len(cs) != 1 || !strings.Contains(cs[0], "pending") {
		t.Fatalf("comments = %q", cs)
	}
}
