package github_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	githubpkg "github.com/Mic92/gitea-mq/internal/github"
	"github.com/Mic92/gitea-mq/internal/github/ghfake"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

func newTestForge(t *testing.T) (*ghfake.Server, forge.Forge) {
	t.Helper()
	srv := ghfake.New()
	t.Cleanup(srv.Close)
	srv.AddRepo("org", "app")
	srv.AddInstallation(100, "org/app")
	// htmlURL irrelevant for API tests; use github.com so URL helpers are
	// asserted against the production shape.
	return srv, githubpkg.NewForge(newTestApp(t, srv), "")
}

func TestForge_URLHelpers(t *testing.T) {
	_, f := newTestForge(t)
	if got := f.RepoHTMLURL("o", "r"); got != "https://github.com/o/r" {
		t.Errorf("RepoHTMLURL = %q", got)
	}
	if got := f.BranchHTMLURL("o", "r", "gitea-mq/7"); got != "https://github.com/o/r/tree/gitea-mq/7" {
		t.Errorf("BranchHTMLURL = %q", got)
	}
}

func TestForge_ListAndGetPR(t *testing.T) {
	srv, f := newTestForge(t)
	srv.AddPR("org", "app", ghfake.PR{
		Number: 1, Title: "feat", User: "alice",
		HeadRef: "feature", HeadSHA: "sha1", BaseRef: "main",
		AutoMerge: true,
	})
	srv.AddPR("org", "app", ghfake.PR{
		Number: 2, Title: "wip", HeadSHA: "sha2", BaseRef: "main",
	})

	ctx := context.Background()

	prs, err := f.ListOpenPRs(ctx, "org", "app")
	if err != nil {
		t.Fatalf("ListOpenPRs: %v", err)
	}
	if len(prs) != 2 {
		t.Fatalf("len = %d, want 2", len(prs))
	}

	pr, err := f.GetPR(ctx, "org", "app", 1)
	if err != nil {
		t.Fatalf("GetPR: %v", err)
	}
	if !pr.AutoMergeEnabled || pr.HeadSHA != "sha1" || pr.AuthorLogin != "alice" {
		t.Errorf("GetPR mapping = %+v", pr)
	}
}

// Repeated SetMQStatus calls on the same SHA must result in exactly one
// check run server-side, both with a warm cache (PATCH via cached ID) and
// after a process restart (cold cache forces lookup-by-name then PATCH).
func TestForge_SetMQStatus_Upsert(t *testing.T) {
	srv, f := newTestForge(t)
	ctx := context.Background()

	if err := f.SetMQStatus(ctx, "org", "app", "abc", forge.MQStatus{State: pg.CheckStatePending, Description: "queued"}); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := f.SetMQStatus(ctx, "org", "app", "abc", forge.MQStatus{State: pg.CheckStateSuccess, Description: "merged"}); err != nil {
		t.Fatalf("second: %v", err)
	}
	runs := srv.Repo("org", "app").CheckRuns["abc"]
	if len(runs) != 1 || runs[0].Name != forge.MQContext || runs[0].Status != "completed" || runs[0].Conclusion != "success" {
		t.Fatalf("warm cache: want 1 success run, got %+v", runs)
	}

	// Fresh forge instance, same server state: cold cache must find existing.
	f2 := githubpkg.NewForge(newTestApp(t, srv), "")
	if err := f2.SetMQStatus(ctx, "org", "app", "abc", forge.MQStatus{State: pg.CheckStateFailure}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	runs = srv.Repo("org", "app").CheckRuns["abc"]
	if len(runs) != 1 || runs[0].Conclusion != "failure" {
		t.Fatalf("cold cache: want 1 failure run, got %+v", runs)
	}
}

func TestForge_GetRequiredChecks_ExcludesSelf(t *testing.T) {
	srv, f := newTestForge(t)
	srv.Repo("org", "app").RequiredChecks["main"] = []string{"ci/build", forge.MQContext, "ci/test"}

	got, err := f.GetRequiredChecks(context.Background(), "org", "app", "main")
	if err != nil {
		t.Fatalf("GetRequiredChecks: %v", err)
	}
	if !slices.Equal(got, []string{"ci/build", "ci/test"}) {
		t.Errorf("got %v", got)
	}
}

// Required checks may live in classic branch protection instead of rulesets.
func TestForge_GetRequiredChecks_MergesClassicProtection(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.RequiredChecks["main"] = []string{forge.MQContext, "ci/build"}
	repo.ProtectionChecks["main"] = []string{"buildbot/nix-build", "ci/build", forge.MQContext}

	got, err := f.GetRequiredChecks(context.Background(), "org", "app", "main")
	if err != nil {
		t.Fatalf("GetRequiredChecks: %v", err)
	}
	if !slices.Equal(got, []string{"ci/build", "buildbot/nix-build"}) {
		t.Errorf("got %v", got)
	}
}

func TestForge_GetCheckStates_MapsRunsAndExcludesSelf(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.CheckRuns["abc"] = []*ghfake.CheckRun{
		{ID: 1, Name: "ci/build", Status: "completed", Conclusion: "success", DetailsURL: "https://ci/1"},
		{ID: 2, Name: "ci/test", Status: "in_progress"},
		{ID: 3, Name: forge.MQContext, Status: "completed", Conclusion: "success"},
	}

	got, err := f.GetCheckStates(context.Background(), "org", "app", "abc")
	if err != nil {
		t.Fatalf("GetCheckStates: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 contexts (self excluded), got %v", got)
	}
	if got["ci/build"].State != pg.CheckStateSuccess || got["ci/build"].TargetURL != "https://ci/1" {
		t.Errorf("ci/build = %+v", got["ci/build"])
	}
	if got["ci/test"].State != pg.CheckStatePending {
		t.Errorf("ci/test = %+v", got["ci/test"])
	}
}

func TestForge_GetCheckStates_PrefersLatestRunForContext(t *testing.T) {
	srv, f := newTestForge(t)
	srv.Repo("org", "app").CheckRuns["abc"] = []*ghfake.CheckRun{
		{ID: 2, Name: "ci/build", Status: "completed", Conclusion: "success", DetailsURL: "https://ci/latest"},
		{ID: 1, Name: "ci/build", Status: "completed", Conclusion: "cancelled", DetailsURL: "https://ci/old"},
	}

	got, err := f.GetCheckStates(context.Background(), "org", "app", "abc")
	if err != nil {
		t.Fatalf("GetCheckStates: %v", err)
	}
	if got["ci/build"].State != pg.CheckStateSuccess || got["ci/build"].TargetURL != "https://ci/latest" {
		t.Errorf("ci/build = %+v, want latest successful run", got["ci/build"])
	}
}

func TestForge_IsUpToDate(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.BehindBy["main...sha-behind"] = 2

	ctx := context.Background()
	if ok, err := f.IsUpToDate(ctx, "org", "app", "main", "sha-rebased"); err != nil || !ok {
		t.Fatalf("rebased: ok=%v err=%v, want true,nil", ok, err)
	}
	if ok, err := f.IsUpToDate(ctx, "org", "app", "main", "sha-behind"); err != nil || ok {
		t.Fatalf("behind: ok=%v err=%v, want false,nil", ok, err)
	}
}

func TestForge_MergeInto(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.Refs["gitea-mq/batch/1"] = "base"
	repo.ConflictOn["sha-conflict"] = true
	ctx := context.Background()

	sha, conflict, err := f.MergeInto(ctx, "org", "app", "gitea-mq/batch/1", "sha-a")
	if err != nil || conflict || sha != "merge(base,sha-a)" {
		t.Fatalf("clean: sha=%q conflict=%v err=%v", sha, conflict, err)
	}
	if repo.Refs["gitea-mq/batch/1"] != sha {
		t.Fatalf("branch not advanced to %q", sha)
	}

	_, conflict, err = f.MergeInto(ctx, "org", "app", "gitea-mq/batch/1", "sha-conflict")
	if err != nil || !conflict {
		t.Fatalf("conflict: conflict=%v err=%v", conflict, err)
	}
}

func TestForge_FastForward(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.Refs["main"] = "base"
	repo.Parents["merge(base,sha)"] = []string{"base", "sha"}
	ctx := context.Background()

	if err := f.FastForward(ctx, "org", "app", "main", "merge(base,sha)"); err != nil {
		t.Fatalf("descendant: %v", err)
	}
	if repo.Refs["main"] != "merge(base,sha)" {
		t.Fatalf("main not updated, got %q", repo.Refs["main"])
	}

	if err := f.FastForward(ctx, "org", "app", "main", "unrelated"); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("non-ff: err=%v, want ErrNotFastForward", err)
	}

	repo.ProtectedRefs["main"] = true
	err := f.FastForward(ctx, "org", "app", "main", "merge(merge(base,sha),sha2)")
	var denied *forge.PushDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("protected: err=%v, want PushDeniedError", err)
	}
}

func TestForge_ClosePR(t *testing.T) {
	srv, f := newTestForge(t)
	srv.AddPR("org", "app", ghfake.PR{Number: 5, BaseRef: "main"})
	if err := f.ClosePR(context.Background(), "org", "app", 5); err != nil {
		t.Fatal(err)
	}
	if srv.Repo("org", "app").PRs[5].State != "closed" {
		t.Fatalf("state = %q, want closed", srv.Repo("org", "app").PRs[5].State)
	}
}

// 409 from the merge endpoint must surface as (conflict=true, err=nil).
func TestForge_CreateMergeBranch_Conflict(t *testing.T) {
	srv, f := newTestForge(t)
	srv.Repo("org", "app").ConflictOn["sha-conflict"] = true
	_, conflict, err := f.CreateMergeBranch(context.Background(), "org", "app", "main", "sha-conflict", "gitea-mq/2")
	if err != nil {
		t.Fatalf("conflict path err: %v", err)
	}
	if !conflict {
		t.Error("expected conflict=true on 409")
	}
}

// A leftover merge branch from a crashed attempt must be reset to the current
// base tip before merging, otherwise the result misses newer base commits.
func TestForge_CreateMergeBranch_ResetsStaleRef(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.Refs["gitea-mq/5"] = "stale-base"
	repo.Refs["main"] = "fresh-base"

	sha, conflict, err := f.CreateMergeBranch(context.Background(), "org", "app", "main", "sha-head", "gitea-mq/5")
	if err != nil || conflict {
		t.Fatalf("err=%v conflict=%v", err, conflict)
	}
	if sha != "merge(fresh-base,sha-head)" {
		t.Errorf("sha=%q, want merge from fresh-base (stale ref not reset)", sha)
	}
}

// CreateRef 422s for more than just "already exists" (ruleset rejection, D/F
// ref conflict). The UpdateRef fallback must not run for those or it masks the
// real cause behind a secondary "does not exist" error.
func TestForge_CreateMergeBranch_SurfacesNonExistsCreateError(t *testing.T) {
	srv, f := newTestForge(t)
	srv.Repo("org", "app").Refs["gitea-mq"] = "x" // D/F conflict with gitea-mq/1

	_, _, err := f.CreateMergeBranch(context.Background(), "org", "app", "main", "sha", "gitea-mq/1")
	if err == nil || !strings.Contains(err.Error(), "Reference update failed") {
		t.Fatalf("err=%v, want original CreateRef 422 surfaced", err)
	}
}

func TestForge_DeleteAndListBranches(t *testing.T) {
	srv, f := newTestForge(t)
	srv.Repo("org", "app").Refs["gitea-mq/9"] = "x"
	ctx := context.Background()

	if err := f.DeleteBranch(ctx, "org", "app", "gitea-mq/9"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := srv.Repo("org", "app").Refs["gitea-mq/9"]; ok {
		t.Error("branch still present")
	}
	// Idempotent.
	if err := f.DeleteBranch(ctx, "org", "app", "gitea-mq/9"); err != nil {
		t.Fatalf("second delete: %v", err)
	}

	bs, err := f.ListBranches(ctx, "org", "app")
	if err != nil || !slices.Contains(bs, "main") {
		t.Fatalf("ListBranches = %v, %v", bs, err)
	}
}

func TestForge_CancelAutoMerge(t *testing.T) {
	srv, f := newTestForge(t)
	p := srv.AddPR("org", "app", ghfake.PR{Number: 1, AutoMerge: true, BaseRef: "main"})
	ctx := context.Background()

	if err := f.CancelAutoMerge(ctx, "org", "app", 1); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if p.AutoMerge {
		t.Error("AutoMerge still set")
	}

	// Second call hits "not enabled" — must be a no-op success.
	if err := f.CancelAutoMerge(ctx, "org", "app", 1); err != nil {
		t.Fatalf("second cancel: %v", err)
	}
}

func TestForge_MergeLabelAdder(t *testing.T) {
	srv, f := newTestForge(t)
	rp := srv.Repo("org", "app")
	rp.Permissions = map[string]string{"maint": "write", "triager": "read"}
	rp.LabelEvents = map[int64][]ghfake.LabelEvent{
		1: {{Actor: "maint", Label: "merge-queue"}},
		2: {
			{Actor: "maint", Label: "merge-queue"},
			{Actor: "maint", Label: "merge-queue", Removed: true},
			{Actor: "triager", Label: "Merge-Queue"},
			{Actor: "maint", Label: "bug"},
		},
		3: {{Actor: "stranger", Label: "merge-queue"}},
	}
	for _, tc := range []struct {
		number    int64
		wantLogin string
		wantOK    bool
	}{
		{1, "maint", true},
		{2, "triager", false},
		{3, "stranger", false},
		{4, "", false},
	} {
		login, ok, err := f.MergeLabelAdder(context.Background(), "org", "app", tc.number, "merge-queue")
		if err != nil {
			t.Fatalf("#%d: %v", tc.number, err)
		}
		if login != tc.wantLogin || ok != tc.wantOK {
			t.Errorf("#%d: got (%q, %v), want (%q, %v)", tc.number, login, ok, tc.wantLogin, tc.wantOK)
		}
	}
}

func TestForge_BranchSHAAndMergeableState(t *testing.T) {
	srv, f := newTestForge(t)
	srv.Repo("org", "app").Refs["main"] = "tip1"
	srv.AddPR("org", "app", ghfake.PR{Number: 1, HeadSHA: "sha1", BaseRef: "main", MergeableState: "blocked"})
	ctx := context.Background()

	if sha, err := f.BranchSHA(ctx, "org", "app", "main"); err != nil || sha != "tip1" {
		t.Fatalf("BranchSHA = %q, %v", sha, err)
	}
	if _, err := f.BranchSHA(ctx, "org", "app", "gone"); err == nil {
		t.Fatal("BranchSHA of a missing branch must fail")
	}
	pr, err := f.GetPR(ctx, "org", "app", 1)
	if err != nil || pr.MergeableState != "blocked" {
		t.Fatalf("GetPR = %+v, %v", pr, err)
	}
}

// The blockers mirror why a stack merge failed in production: unresolved
// threads count only where the base's rules require them resolved.
func TestForge_MergeBlockers(t *testing.T) {
	srv, f := newTestForge(t)
	repo := srv.Repo("org", "app")
	repo.ThreadResolution = map[string]bool{"main": true}
	// 150 threads spans two GraphQL pages.
	srv.AddPR("org", "app", ghfake.PR{Number: 1, BaseRef: "main", ResolvedThreads: 60, UnresolvedThreads: 90})
	srv.AddPR("org", "app", ghfake.PR{Number: 2, BaseRef: "main", Draft: true, Mergeable: "CONFLICTING", ReviewDecision: "CHANGES_REQUESTED"})
	srv.AddPR("org", "app", ghfake.PR{Number: 3, BaseRef: "main", ResolvedThreads: 4, ReviewDecision: "APPROVED"})
	srv.AddPR("org", "app", ghfake.PR{Number: 4, BaseRef: "main", UnresolvedThreads: 1, ReviewDecision: "REVIEW_REQUIRED"})
	mb, ok := f.(forge.MergeBlockerFinder)
	if !ok {
		t.Fatal("github forge does not report merge blockers")
	}
	ctx := context.Background()

	got, err := mb.MergeBlockers(ctx, "org", "app", "main", []int64{1, 2, 3, 4})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64][]string{
		1: {"90 unresolved review threads"},
		2: {"is a draft", "has merge conflicts", "has changes requested"},
		4: {"needs an approving review", "1 unresolved review thread"},
	}
	if len(got) != len(want) {
		t.Fatalf("blockers = %v, want %v", got, want)
	}
	for n, w := range want {
		if !slices.Equal(got[n], w) {
			t.Fatalf("PR #%d blockers = %q, want %q", n, got[n], w)
		}
	}

	// Without the rule, open threads do not block.
	got, err = mb.MergeBlockers(ctx, "org", "app", "release", []int64{1})
	if err != nil || len(got) != 0 {
		t.Fatalf("blockers without thread rule = %v, %v", got, err)
	}
}
