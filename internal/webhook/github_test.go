package webhook_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/monitor"
	"github.com/Mic92/gitea-mq/internal/store/pg"
	"github.com/Mic92/gitea-mq/internal/testutil"
	"github.com/Mic92/gitea-mq/internal/webhook"
)

func ghPost(t *testing.T, h http.Handler, event, body string, sign bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook/github", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", event)
	if sign {
		req.Header.Set("X-Hub-Signature-256", "sha256="+webhook.ComputeSignature([]byte(body), testSecret))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func ghHandler(repos webhook.MapRepoLookup, disc func()) http.Handler {
	return webhook.GithubHandler([]byte(testSecret), repos, nil, disc)
}

func TestGithubHandler_PRTriggersPoll(t *testing.T) {
	var polled int
	rm := &webhook.RepoMonitor{TriggerPoll: func() { polled++ }}
	h := ghHandler(webhook.MapRepoLookup{"github:org/app": rm}, nil)

	for _, tc := range []struct {
		event, action string
		want          int
	}{
		{"pull_request", "auto_merge_enabled", 1},
		{"pull_request", "auto_merge_disabled", 1},
		{"pull_request", "closed", 1},
		{"pull_request", "synchronize", 1},
		{"pull_request", "labeled", 1},
		{"pull_request", "unlabeled", 1},
		{"pull_request", "assigned", 0}, // irrelevant action must not poke the poller
		// Approvals and dismissals change whether a PR may be queued.
		{"pull_request_review", "submitted", 1},
		{"pull_request_review", "dismissed", 1},
	} {
		polled = 0
		body := `{"action":"` + tc.action + `","pull_request":{"number":1},"repository":{"name":"app","owner":{"login":"org"}}}`
		if w := ghPost(t, h, tc.event, body, true); w.Code != http.StatusOK {
			t.Errorf("%s %s: code=%d", tc.event, tc.action, w.Code)
		}
		if polled != tc.want {
			t.Errorf("%s %s: polled=%d want %d", tc.event, tc.action, polled, tc.want)
		}
	}
}

// check_run events for our own context (gitea-mq, gitea-mq/*) must be dropped
// before any monitor work to avoid feedback loops. The handler is constructed
// with a nil queue: if routing were attempted the test would panic.
func TestGithubHandler_CheckRunIgnoresOwn(t *testing.T) {
	rm := &webhook.RepoMonitor{Deps: &monitor.Deps{Owner: "org", Repo: "app"}}
	h := ghHandler(webhook.MapRepoLookup{"github:org/app": rm}, nil)

	for _, name := range []string{"gitea-mq", "gitea-mq/ci"} {
		body := `{"action":"completed","check_run":{"name":"` + name + `","status":"completed","conclusion":"success","head_sha":"abc"},"repository":{"name":"app","owner":{"login":"org"}}}`
		if w := ghPost(t, h, "check_run", body, true); w.Code != http.StatusOK {
			t.Errorf("%s: code=%d", name, w.Code)
		}
	}
}

func TestGithubHandler_InstallationTriggersDiscovery(t *testing.T) {
	var fired int
	h := ghHandler(webhook.MapRepoLookup{}, func() { fired++ })

	ghPost(t, h, "installation", `{"action":"created"}`, true)
	ghPost(t, h, "installation_repositories", `{"action":"added"}`, true)
	if fired != 2 {
		t.Errorf("discovery fired=%d want 2", fired)
	}
}

// Workflow concurrency cancels the older run; GitHub judges the PR by the newer one.
func TestGithubHandler_CheckRunIgnoresSupersededRun(t *testing.T) {
	svc, _, repoID := testutil.TestQueueService(t)
	testutil.EnqueueTesting(t, svc, repoID, 7, "pr-head", "merge-sha")
	f := &forge.MockForge{
		GetCheckStatesFn: func(context.Context, string, string, string) (map[string]forge.Check, error) {
			return map[string]forge.Check{"ci": {State: pg.CheckStatePending, RunID: 2}}, nil
		},
	}
	rm := &webhook.RepoMonitor{Deps: &monitor.Deps{
		Forge: f, Queue: svc, Owner: "org", Repo: "app", RepoID: repoID, CheckTimeout: time.Hour,
	}}
	h := webhook.GithubHandler([]byte(testSecret), webhook.MapRepoLookup{"github:org/app": rm}, svc, nil)

	post := func(id int, conclusion string) {
		body := fmt.Sprintf(`{"action":"completed","check_run":{"id":%d,"name":"ci","status":"completed","conclusion":%q,"head_sha":"merge-sha"},"repository":{"name":"app","owner":{"login":"org"}}}`, id, conclusion)
		if w := ghPost(t, h, "check_run", body, true); w.Code != http.StatusOK {
			t.Fatalf("run %d: code=%d", id, w.Code)
		}
	}

	post(1, "cancelled")
	if calls := f.CallsTo("MirrorCheck"); len(calls) != 0 {
		t.Fatalf("superseded run mirrored: %+v", calls)
	}
	if e, err := svc.GetEntry(t.Context(), repoID, 7); err != nil || e == nil {
		t.Fatalf("superseded run dequeued PR: entry=%v err=%v", e, err)
	}

	post(2, "success")
	calls := f.CallsTo("MirrorCheck")
	if len(calls) != 1 {
		t.Fatalf("latest run mirrored %d times, want 1", len(calls))
	}
	if got := calls[0].Args[4].(forge.Check).State; got != pg.CheckStateSuccess {
		t.Errorf("mirrored state = %q, want success", got)
	}
}
