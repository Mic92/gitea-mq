package web_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitea"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
	"github.com/Mic92/gitea-mq/internal/testutil"
	"github.com/Mic92/gitea-mq/internal/web"
)

// staticRepoLister implements web.RepoLister for tests.
type staticRepoLister struct {
	repos []forge.RepoRef
}

func (s *staticRepoLister) List() []forge.RepoRef {
	return s.repos
}

func (s *staticRepoLister) Contains(key string) bool {
	return slices.ContainsFunc(s.repos, func(r forge.RepoRef) bool {
		return r.String() == key
	})
}

func giteaRef(owner, name string) forge.RepoRef {
	return forge.RepoRef{Forge: forge.KindGitea, Owner: owner, Name: name}
}

func giteaForges(mock *gitea.MockClient) *forge.Set {
	s := forge.NewSet()
	s.Register(gitea.NewForge(mock, "https://gitea.example.com"))
	return s
}

// newDeps builds web.Deps with the given repos registered and a default
// refresh interval; tests tweak fields afterwards as needed.
func newDeps(svc *queue.Service, forges *forge.Set, repos ...forge.RepoRef) *web.Deps {
	return &web.Deps{
		Queue:           svc,
		Forges:          forges,
		Repos:           &staticRepoLister{repos: repos},
		RefreshInterval: 10,
	}
}

// getPage serves a GET request against a fresh mux and returns the body,
// failing the test unless the response is 200.
func getPage(t *testing.T, deps *web.Deps, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	web.NewMux(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: expected 200, got %d", path, rec.Code)
	}
	return rec.Body.String()
}

func TestOverviewShowsRepoAndQueueData(t *testing.T) {
	svc, ctx, repoID := testutil.TestQueueService(t)
	if _, err := svc.Enqueue(ctx, repoID, 42, "abc123", "main", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Enqueue(ctx, repoID, 43, "def456", "main", false, "", ""); err != nil {
		t.Fatal(err)
	}

	deps := newDeps(svc, nil,
		giteaRef("org", "app"),
		giteaRef("org", "lib"),
		forge.RepoRef{Forge: forge.KindGithub, Owner: "ghorg", Name: "proj"})
	deps.RefreshInterval = 5

	body := getPage(t, deps, "/")

	// Both repos listed as links.
	if !strings.Contains(body, `href="/repo/gitea/org/app"`) {
		t.Error("expected forge-qualified link to org/app")
	}
	if !strings.Contains(body, `href="/repo/gitea/org/lib"`) {
		t.Error("expected forge-qualified link to org/lib")
	}
	if !strings.Contains(body, `href="/repo/github/ghorg/proj"`) || !strings.Contains(body, `forge-github`) {
		t.Error("expected github forge href and badge")
	}

	// Queue count badge for org/app should be 2.
	if !strings.Contains(body, ">2<") {
		t.Errorf("expected queue count 2 in body:\n%s", body)
	}

	// org/lib should show 0 badge.
	if !strings.Contains(body, ">0<") {
		t.Errorf("expected queue count 0 for org/lib in body:\n%s", body)
	}

	// Auto-refresh meta tag.
	if !strings.Contains(body, `content="5"`) {
		t.Error("expected meta refresh with interval 5")
	}

	// Breadcrumb: gitea-mq as plain text (current page).
	if !strings.Contains(body, "<nav") {
		t.Error("expected breadcrumb nav element")
	}
}

func TestOverviewNoReposShowsHelpMessage(t *testing.T) {
	svc, _, _ := testutil.TestQueueService(t)

	body := getPage(t, newDeps(svc, nil), "/")
	if !strings.Contains(body, "No repositories discovered yet") {
		t.Errorf("expected helpful setup message, got:\n%s", body)
	}
}

func TestRepoDetailShowsPRs(t *testing.T) {
	svc, ctx, repoID := testutil.TestQueueService(t)

	if _, err := svc.Enqueue(ctx, repoID, 42, "abc123", "main", false, "alice", `Fix "quotes" & <tags>`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Enqueue(ctx, repoID, 43, "def456", "main", false, "", ""); err != nil {
		t.Fatal(err)
	}

	// Put head into testing state.
	if err := svc.UpdateState(ctx, repoID, 42, pg.EntryStateTesting); err != nil {
		t.Fatal(err)
	}

	body := getPage(t, newDeps(svc, nil, giteaRef("org", "app")), "/repo/org/app")

	// Both PRs listed as links to PR detail pages.
	if !strings.Contains(body, `href="/repo/gitea/org/app/pr/42"`) {
		t.Errorf("expected link to PR #42 detail page, body:\n%s", body)
	}
	if !strings.Contains(body, `href="/repo/gitea/org/app/pr/43"`) {
		t.Errorf("expected link to PR #43 detail page, body:\n%s", body)
	}
	if !strings.Contains(body, "<td>alice</td>") {
		t.Errorf("expected author alice for PR #42, body:\n%s", body)
	}
	if !strings.Contains(body, `pr/42" title="Fix &#34;quotes&#34; &amp; &lt;tags&gt;">`) {
		t.Errorf("expected escaped title tooltip on PR #42 link, body:\n%s", body)
	}
	if !strings.Contains(body, `pr/43">PR #43</a>`) {
		t.Errorf("expected no title attribute on untitled PR #43, body:\n%s", body)
	}

	// Check statuses should NOT be on this page.
	if strings.Contains(body, "ci/build") || strings.Contains(body, "ci/lint") || strings.Contains(body, "ci/test") {
		t.Error("repo page should not show check statuses")
	}

	// Breadcrumb: gitea-mq (link) › org/app (plain text).
	if !strings.Contains(body, `<nav`) {
		t.Error("expected breadcrumb nav element")
	}
	if !strings.Contains(body, `href="/"`) {
		t.Error("expected breadcrumb link to overview")
	}
}

func TestPRDetailHeadOfQueueTesting(t *testing.T) {
	svc, ctx, repoID := testutil.TestQueueService(t)

	entry := testutil.EnqueueTesting(t, svc, repoID, 42, "abc123", "mergesha")
	// Only ci/build has reported — ci/lint and ci/test have not.
	if err := svc.SaveCheckStatus(ctx, entry.ID, "ci/build", pg.CheckStateSuccess, "https://ci.example.com/build/1"); err != nil {
		t.Fatal(err)
	}

	mock := &gitea.MockClient{}
	mock.GetPRFn = func(_ context.Context, _, _ string, _ int64) (*gitea.PR, error) {
		return &gitea.PR{
			Index:   42,
			Title:   "Fix login bug",
			User:    &gitea.User{Login: "alice"},
			HTMLURL: "https://gitea.example.com/org/app/pulls/42",
		}, nil
	}
	// Branch protection requires ci/build, ci/lint, ci/test.
	mock.GetBranchProtectionFn = func(_ context.Context, _, _, _ string) (*gitea.BranchProtection, error) {
		return &gitea.BranchProtection{
			EnableStatusCheck:   true,
			StatusCheckContexts: []string{"gitea-mq", "ci/build", "ci/lint", "ci/test"},
		}, nil
	}

	body := getPage(t, newDeps(svc, giteaForges(mock), giteaRef("org", "app")), "/repo/org/app/pr/42")
	if !strings.Contains(body, "Fix login bug") {
		t.Error("expected PR title")
	}
	// PR number in h1 should link to Gitea.
	if !strings.Contains(body, `<a href="https://gitea.example.com/org/app/pulls/42">PR #42</a>`) {
		t.Errorf("expected PR link in heading, got:\n%s", body)
	}
	if !strings.Contains(body, "alice") {
		t.Error("expected PR author")
	}
	if !strings.Contains(body, "testing") {
		t.Error("expected testing state")
	}
	// ci/build reported success.
	if !strings.Contains(body, "✅") {
		t.Error("expected success check icon for ci/build")
	}
	if !strings.Contains(body, "ci/build") {
		t.Error("expected ci/build check name")
	}
	// ci/lint and ci/test haven't reported yet — should appear as pending.
	if !strings.Contains(body, "ci/lint") {
		t.Error("expected ci/lint (unreported required check should show as pending)")
	}
	if !strings.Contains(body, "ci/test") {
		t.Error("expected ci/test (unreported required check should show as pending)")
	}
	if !strings.Contains(body, "⏳") {
		t.Error("expected pending check icon for unreported checks")
	}
	// Merge branch link derived from PR.HTMLURL.
	if !strings.Contains(body, `href="https://gitea.example.com/org/app/src/branch/gitea-mq/42"`) {
		t.Errorf("expected merge branch link, got:\n%s", body)
	}
	if !strings.Contains(body, "view on Gitea") {
		t.Error("expected 'view on Gitea' link text")
	}
	// ci/build has a target URL — should be a clickable link.
	if !strings.Contains(body, `href="https://ci.example.com/build/1"`) {
		t.Errorf("expected clickable check link for ci/build, got:\n%s", body)
	}
	// ci/lint has no target URL — should NOT be a link.
	if strings.Contains(body, `>ci/lint ↗</a>`) {
		t.Error("ci/lint should not be a link (no target_url)")
	}
}

func TestPRDetailNonHeadQueued(t *testing.T) {
	svc, ctx, repoID := testutil.TestQueueService(t)

	if _, err := svc.Enqueue(ctx, repoID, 42, "abc123", "main", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Enqueue(ctx, repoID, 43, "def456", "main", false, "", ""); err != nil {
		t.Fatal(err)
	}

	mock := &gitea.MockClient{}
	mock.GetPRFn = func(_ context.Context, _, _ string, index int64) (*gitea.PR, error) {
		return &gitea.PR{Index: index, Title: "Some PR", User: &gitea.User{Login: "bob"}}, nil
	}

	body := getPage(t, newDeps(svc, giteaForges(mock), giteaRef("org", "app")), "/repo/org/app/pr/43")
	if !strings.Contains(body, "queued") {
		t.Error("expected queued state")
	}
	if !strings.Contains(body, "#2") {
		t.Error("expected position #2")
	}
	// Non-head PR should NOT show check statuses.
	if strings.Contains(body, "ci/build") {
		t.Error("non-head PR should not show checks")
	}
}

func TestPRDetailGiteaAPIFailure(t *testing.T) {
	svc, ctx, repoID := testutil.TestQueueService(t)

	if _, err := svc.Enqueue(ctx, repoID, 42, "abc123", "main", false, "", ""); err != nil {
		t.Fatal(err)
	}

	mock := &gitea.MockClient{}
	mock.GetPRFn = func(_ context.Context, _, _ string, _ int64) (*gitea.PR, error) {
		return nil, fmt.Errorf("connection refused")
	}

	body := getPage(t, newDeps(svc, giteaForges(mock), giteaRef("org", "app")), "/repo/org/app/pr/42")
	// Should show placeholders.
	if !strings.Contains(body, "—") {
		t.Error("expected '—' placeholder for title/author on API failure")
	}
	// Should still show queue state.
	if !strings.Contains(body, "queued") {
		t.Error("expected queue state even on API failure")
	}
}

func TestRepoHandler_ForgeRouting(t *testing.T) {
	svc, _, _ := testutil.TestQueueService(t)
	mux := web.NewMux(newDeps(svc, giteaForges(&gitea.MockClient{}), giteaRef("org", "app")))

	for _, tc := range []struct {
		path     string
		code     int
		wantBody string
	}{
		{"/repo/gitea/org/app", 200, ""},
		{"/repo/org/app", 200, ""}, // legacy: missing forge segment defaults to gitea
		{"/repo/gitea/org/app/pr/99", 200, "not in the merge queue"},
		{"/repo/org/app/pr/99", 200, "not in the merge queue"}, // legacy PR path
		{"/repo/org/unknown", 404, ""},
		{"/repo/github/org/app", 404, ""}, // forge known but repo not registered for it
		{"/repo/gitlab/org/app", 404, ""}, // unknown forge segment
		{"/repo/gitea/org", 404, ""},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.code {
			t.Errorf("%s: code=%d want %d", tc.path, rec.Code, tc.code)
		}
		if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
			t.Errorf("%s: body missing %q", tc.path, tc.wantBody)
		}
	}
}
