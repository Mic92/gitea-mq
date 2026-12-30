package integration_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Mic92/gitea-mq/internal/gitea"
	"github.com/Mic92/gitea-mq/internal/poller"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

// The test server sends at most 5 items per page, newest first, so PR #1 is on
// the second page.
func TestPROnSecondPageIsQueued(t *testing.T) {
	gs := testutil.GiteaInstance()
	if gs == nil {
		t.Skip("gitea server not available")
	}
	api := testutil.NewGiteaAPI(gs.URL)
	api.CreateToken(t)
	const repo = "/repos/testuser/paging-test"
	api.MustDo(t, "POST", "/user/repos", `{"name": "paging-test", "default_branch": "main"}`)
	if err := gs.PatchRepoHooks("testuser", "paging-test"); err != nil {
		t.Fatal(err)
	}
	api.MustDo(t, "POST", repo+"/contents/README.md", `{"content": "cmVhZG1l", "message": "init"}`)
	for i := range 6 {
		api.MustDo(t, "POST", repo+"/contents/f", fmt.Sprintf(`{"content": "eA==", "message": "x", "new_branch": "b%d"}`, i))
		api.MustDo(t, "POST", repo+"/pulls", fmt.Sprintf(`{"title": "x", "head": "b%d", "base": "main"}`, i))
	}
	api.MustDo(t, "POST", repo+"/labels", `{"name": "merge-queue", "color": "#00ff00"}`)
	api.MustDo(t, "POST", repo+"/issues/1/labels", `{"labels": ["merge-queue"]}`)

	svc := queue.NewService(testutil.TestDB(t))
	r, err := svc.GetOrCreateRepo(t.Context(), "gitea", "testuser", "paging-test")
	if err != nil {
		t.Fatal(err)
	}
	res, err := poller.PollOnce(t.Context(), &poller.Deps{
		Forge: gitea.NewForge(gitea.NewHTTPClient(gs.URL, api.Token), gs.URL), Queue: svc, RepoID: r.ID,
		Owner: "testuser", Repo: "paging-test", MergeLabel: "merge-queue", SkipQueueIfUpToDate: true,
	})
	if err != nil || !slices.Equal(res.Enqueued, []int64{1}) {
		t.Errorf("queued PRs %v, want [1]: %v %v", res.Enqueued, err, res.Errors)
	}
}
