package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitea"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

// Gitea must accept the event names we subscribe to.
func TestGiteaEnsureWebhookSubscribesPREvents(t *testing.T) {
	giteaServer := testutil.GiteaInstance()
	if giteaServer == nil {
		t.Skip("gitea server not available")
	}
	ctx := t.Context()

	api := testutil.NewGiteaAPI(giteaServer.URL)
	api.CreateToken(t)
	const repoName = "webhook-events"
	// Webhook setup needs no commits; avoid running generated hooks in the Nix sandbox.
	api.MustDo(t, "POST", "/user/repos", `{"name": "`+repoName+`", "auto_init": false, "default_branch": "main"}`)

	client := gitea.NewHTTPClient(giteaServer.URL, api.Token)
	const url = "https://mq.example.com/webhook/gitea"
	if err := gitea.EnsureWebhook(ctx, client, "testuser", repoName, url, "s3cret", true); err != nil {
		t.Fatalf("EnsureWebhook: %v", err)
	}

	var hooks []struct {
		Events []string          `json:"events"`
		Config map[string]string `json:"config"`
	}
	if err := json.Unmarshal(api.MustDo(t, "GET", "/repos/testuser/"+repoName+"/hooks", ""), &hooks); err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 {
		t.Fatalf("got %d hooks, want 1", len(hooks))
	}
	for _, want := range []string{"status", "pull_request", "pull_request_label", "pull_request_sync"} {
		if !slices.Contains(hooks[0].Events, want) {
			t.Errorf("hook events %v missing %q", hooks[0].Events, want)
		}
	}
}

func TestGiteaEnsureWebhookAddsMissingEventsOnce(t *testing.T) {
	giteaServer := testutil.GiteaInstance()
	if giteaServer == nil {
		t.Skip("gitea server not available")
	}
	ctx := t.Context()

	api := testutil.NewGiteaAPI(giteaServer.URL)
	api.CreateToken(t)
	const repoName = "webhook-missing-events"
	api.MustDo(t, "POST", "/user/repos", `{"name": "`+repoName+`", "auto_init": false, "default_branch": "main"}`)
	api.MustDo(t, "POST", "/repos/testuser/"+repoName+"/hooks",
		`{"type": "gitea", "events": ["status"], "branch_filter": "main", "active": false, "config": {"url": "https://mq.example.com/webhook/gitea", "content_type": "json"}}`)

	client := gitea.NewHTTPClient(giteaServer.URL, api.Token)
	cfg := forge.SetupConfig{ExternalURL: "https://mq.example.com", WebhookSecret: "s3cret"}
	if err := gitea.NewForge(client, giteaServer.URL).EnsureRepoSetup(ctx, "testuser", repoName, cfg); err != nil {
		t.Fatalf("EnsureRepoSetup: %v", err)
	}

	var hooks []struct {
		Events       []string `json:"events"`
		Active       bool     `json:"active"`
		BranchFilter string   `json:"branch_filter"`
	}
	if err := json.Unmarshal(api.MustDo(t, "GET", "/repos/testuser/"+repoName+"/hooks", ""), &hooks); err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || !slices.Contains(hooks[0].Events, "pull_request") {
		t.Fatalf("got hooks %+v, want one with pull_request", hooks)
	}
	if hooks[0].Active || hooks[0].BranchFilter != "main" {
		t.Errorf("got hook %+v, want it still inactive with branch filter main", hooks[0])
	}

	// What Gitea reports after the edit must count as complete.
	mock := &gitea.MockClient{
		ListWebhooksFn:  client.ListWebhooks,
		ServerVersionFn: client.ServerVersion,
		IsForgejoFn:     client.IsForgejo,
	}
	if err := gitea.NewForge(mock, giteaServer.URL).EnsureRepoSetup(ctx, "testuser", repoName, cfg); err != nil {
		t.Fatal(err)
	}
	if edits := mock.CallsTo("EditWebhook"); len(edits) != 0 {
		t.Errorf("second run edited the webhook again: %+v", edits)
	}
}
