package gitea_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitea"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

func newForge(mock *gitea.MockClient) forge.Forge {
	return gitea.NewForge(mock, "https://gitea.example.com")
}

func TestForge_ListOpenPRs_FoldsTimeline(t *testing.T) {
	// PR 1 scheduled → AutoMergeEnabled; PR 2 cancelled, PR 3 no events → not.
	mock := &gitea.MockClient{
		ListOpenPRsFn: func(_ context.Context, _, _ string) ([]gitea.PR, error) {
			return []gitea.PR{
				{Index: 1, Title: "one", State: "open", Head: &gitea.PRRef{Ref: "feat-1", Sha: "sha1"}, Base: &gitea.PRRef{Ref: "main"}, User: &gitea.User{Login: "alice"}},
				{Index: 2, Title: "two", State: "open", Head: &gitea.PRRef{Ref: "feat-2", Sha: "sha2"}, Base: &gitea.PRRef{Ref: "main"}},
				{Index: 3, Title: "three", State: "open", Head: &gitea.PRRef{Ref: "feat-3", Sha: "sha3"}, Base: &gitea.PRRef{Ref: "main"}},
			}, nil
		},
		GetPRTimelineFn: func(_ context.Context, _, _ string, index int64) ([]gitea.TimelineComment, error) {
			switch index {
			case 1:
				return []gitea.TimelineComment{
					{Type: "comment"},
					{Type: "pull_scheduled_merge"},
				}, nil
			case 2:
				return []gitea.TimelineComment{
					{Type: "pull_scheduled_merge"},
					{Type: "pull_cancel_scheduled_merge"},
				}, nil
			default:
				return nil, nil
			}
		},
	}

	f := newForge(mock)
	prs, err := f.ListOpenPRs(context.Background(), "org", "app")
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 3 {
		t.Fatalf("got %d PRs, want 3: %+v", len(prs), prs)
	}
	if !prs[0].AutoMergeEnabled || prs[1].AutoMergeEnabled || prs[2].AutoMergeEnabled {
		t.Errorf("AutoMergeEnabled mapping wrong: %+v", prs)
	}
	got := prs[0]
	if got.Number != 1 || got.HeadSHA != "sha1" || got.HeadBranch != "feat-1" || got.BaseBranch != "main" {
		t.Errorf("ref mapping wrong: %+v", got)
	}
	if got.AuthorLogin != "alice" {
		t.Errorf("AuthorLogin = %q, want alice", got.AuthorLogin)
	}
}

func TestForge_GetRequiredChecks_StripsSelf(t *testing.T) {
	for _, tc := range []struct {
		name string
		bp   *gitea.BranchProtection
		want []string
	}{
		{"strips-self", &gitea.BranchProtection{
			EnableStatusCheck:   true,
			StatusCheckContexts: []string{"ci/build", "gitea-mq", "ci/test"},
		}, []string{"ci/build", "ci/test"}},
		{"no-protection", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newForge(&gitea.MockClient{
				GetBranchProtectionFn: func(_ context.Context, _, _, _ string) (*gitea.BranchProtection, error) {
					return tc.bp, nil
				},
			})
			checks, err := f.GetRequiredChecks(context.Background(), "org", "app", "main")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(checks, tc.want) {
				t.Fatalf("got %v, want %v", checks, tc.want)
			}
		})
	}
}

func TestForge_CreateMergeBranch(t *testing.T) {
	for _, tc := range []struct {
		name         string
		res          *gitea.MergeResult
		err          error
		wantSHA      string
		wantConflict bool
	}{
		{"success", &gitea.MergeResult{SHA: "mergesha"}, nil, "mergesha", false},
		{"conflict", nil, &gitea.MergeConflictError{Base: "main", Head: "sha1", Message: "CONFLICT"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newForge(&gitea.MockClient{
				MergeBranchesFn: func(_ context.Context, _, _, _, _, _ string) (*gitea.MergeResult, error) {
					return tc.res, tc.err
				},
			})
			sha, conflict, err := f.CreateMergeBranch(context.Background(), "org", "app", "main", "sha1", "gitea-mq/1")
			if err != nil {
				t.Fatalf("err = %v, want nil (conflict is not an error)", err)
			}
			if sha != tc.wantSHA || conflict != tc.wantConflict {
				t.Fatalf("got (%q, %v), want (%q, %v)", sha, conflict, tc.wantSHA, tc.wantConflict)
			}
		})
	}
}

func TestForge_MergeInto_DelegatesToMergeBranches(t *testing.T) {
	var gotBase, gotBranch string
	f := newForge(&gitea.MockClient{
		MergeBranchesFn: func(_ context.Context, _, _, base, _, branch string) (*gitea.MergeResult, error) {
			gotBase, gotBranch = base, branch
			return &gitea.MergeResult{SHA: "tip"}, nil
		},
	})
	sha, conflict, err := f.MergeInto(context.Background(), "o", "r", "gitea-mq/batch/1", "sha")
	if err != nil || conflict || sha != "tip" {
		t.Fatalf("got (%q,%v,%v)", sha, conflict, err)
	}
	// MergeInto on Gitea is MergeBranches with base==branchName so the existing
	// branch is cloned, merged into, and pushed back.
	if gotBase != "gitea-mq/batch/1" || gotBranch != "gitea-mq/batch/1" {
		t.Fatalf("base=%q branch=%q, want both gitea-mq/batch/1", gotBase, gotBranch)
	}
}

func TestForge_FastForward_MapsErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   error
		want func(error) bool
	}{
		{"ok", nil, func(e error) bool { return e == nil }},
		{
			"non-ff", &gitea.NotFastForwardError{Branch: "main", SHA: "x"},
			func(e error) bool { return errors.Is(e, forge.ErrNotFastForward) },
		},
		{
			"protected", &gitea.ProtectedBranchError{Branch: "main", Message: "denied"},
			func(e error) bool { var d *forge.PushDeniedError; return errors.As(e, &d) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newForge(&gitea.MockClient{
				FastForwardRefFn: func(_ context.Context, _, _, _, _ string) error { return tc.in },
			})
			if err := f.FastForward(context.Background(), "o", "r", "main", "sha"); !tc.want(err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestForge_GetCheckStates_MapsCombinedStatus(t *testing.T) {
	mock := &gitea.MockClient{
		GetCombinedCommitStatusFn: func(_ context.Context, _, _, _ string) (*gitea.CombinedStatus, error) {
			return &gitea.CombinedStatus{
				Statuses: []gitea.CommitStatusResult{
					{Context: "ci/build", Status: "success"},
					{Context: "ci/test", Status: "failure"},
					{Context: "gitea-mq", Status: "pending"},
				},
			}, nil
		},
	}
	f := newForge(mock)
	states, err := f.GetCheckStates(context.Background(), "org", "app", "abc")
	if err != nil {
		t.Fatal(err)
	}
	if states["ci/build"].State != pg.CheckStateSuccess {
		t.Errorf("ci/build = %q, want success", states["ci/build"].State)
	}
	if states["ci/test"].State != pg.CheckStateFailure {
		t.Errorf("ci/test = %q, want failure", states["ci/test"].State)
	}
	if _, ok := states["gitea-mq"]; ok {
		t.Error("gitea-mq should be excluded from check states")
	}
}

func TestForge_EnsureRepoSetup_BuildsWebhookURL(t *testing.T) {
	mock := &gitea.MockClient{
		ListBranchProtectionsFn: func(_ context.Context, _, _ string) ([]gitea.BranchProtection, error) {
			return []gitea.BranchProtection{{RuleName: "main", StatusCheckContexts: []string{"ci"}}}, nil
		},
	}
	f := newForge(mock)
	err := f.EnsureRepoSetup(context.Background(), "org", "app", forge.SetupConfig{
		ExternalURL:   "https://mq.example.com/",
		WebhookSecret: "s3cret",
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(mock.CallsTo("EditBranchProtection")) != 1 {
		t.Error("expected branch protection to be patched")
	}

	hooks := mock.CallsTo("CreateWebhook")
	if len(hooks) != 1 {
		t.Fatalf("got %d CreateWebhook calls, want 1", len(hooks))
	}
	opts := hooks[0].Args[2].(gitea.CreateWebhookOpts)
	if got := opts.Config["url"]; got != "https://mq.example.com/webhook/gitea" {
		t.Errorf("webhook url = %q, want https://mq.example.com/webhook/gitea", got)
	}
	if opts.Config["secret"] != "s3cret" {
		t.Error("webhook secret not passed through")
	}
}

func TestForge_EnsureRepoSetup_AddsMissingWebhookEvents(t *testing.T) {
	cases := []struct {
		name    string
		version string
		have    []string
		edits   int
	}{
		{"created before PR events", "1.24.0", []string{"status", "push"}, 1},
		{"created before the server had status webhooks", "1.24.0", []string{"pull_request"}, 1},
		{"server without status webhooks", "1.22.0", []string{"pull_request"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &gitea.MockClient{
				ServerVersionFn: func(context.Context) (string, error) { return tc.version, nil },
				ListWebhooksFn: func(context.Context, string, string) ([]gitea.Webhook, error) {
					return []gitea.Webhook{
						{ID: 1, Config: map[string]string{"url": "https://ci.example.com"}},
						{ID: 2, Config: map[string]string{"url": "https://mq.example.com/webhook/gitea"}, Events: tc.have, BranchFilter: "main", AuthorizationHeader: "Bearer x"},
					}, nil
				},
			}
			err := newForge(mock).EnsureRepoSetup(context.Background(), "org", "app",
				forge.SetupConfig{ExternalURL: "https://mq.example.com"})
			if err != nil {
				t.Fatal(err)
			}

			edits := mock.CallsTo("EditWebhook")
			if len(edits) != tc.edits {
				t.Fatalf("got %d EditWebhook calls, want %d", len(edits), tc.edits)
			}
			if tc.edits == 0 {
				return
			}
			if id := edits[0].Args[2].(int64); id != 2 {
				t.Errorf("edited webhook %d, want 2", id)
			}
			opts := edits[0].Args[3].(gitea.EditWebhookOpts)
			for _, want := range append(tc.have, "status", "pull_request") {
				if !slices.Contains(opts.Events, want) {
					t.Errorf("events %v missing %q", opts.Events, want)
				}
			}
			if opts.BranchFilter != "main" || opts.AuthorizationHeader != "Bearer x" {
				t.Errorf("branch filter or authorization header not kept: %+v", opts)
			}
		})
	}
}

func TestForge_EnsureRepoSetup_ReturnsWebhookEditError(t *testing.T) {
	errEdit := errors.New("boom")
	mock := &gitea.MockClient{
		ListWebhooksFn: func(context.Context, string, string) ([]gitea.Webhook, error) {
			return []gitea.Webhook{{Config: map[string]string{"url": "https://mq.example.com/webhook/gitea"}}}, nil
		},
		EditWebhookFn: func(context.Context, string, string, int64, gitea.EditWebhookOpts) error { return errEdit },
	}
	err := newForge(mock).EnsureRepoSetup(context.Background(), "org", "app",
		forge.SetupConfig{ExternalURL: "https://mq.example.com"})
	if !errors.Is(err, errEdit) {
		t.Errorf("err = %v, want %v", err, errEdit)
	}
}

func TestHTTPClient_EditWebhook_OmitsEmptyAuthorizationHeader(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
	}))
	defer srv.Close()

	err := gitea.NewHTTPClient(srv.URL, "").EditWebhook(context.Background(), "org", "app", 1,
		gitea.EditWebhookOpts{Events: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, sent := body["authorization_header"]; sent || body["events"] == nil {
		t.Errorf("request = %v, want events but no authorization_header", body)
	}
}

// A rule can still list gitea-mq while its status checks are off.
func TestForge_EnsureRepoSetup_TurnsOnStatusChecks(t *testing.T) {
	checks := []string{"ci/old", "gitea-mq"}
	mock := &gitea.MockClient{
		ListBranchProtectionsFn: func(_ context.Context, _, _ string) ([]gitea.BranchProtection, error) {
			return []gitea.BranchProtection{
				{RuleName: "on", EnableStatusCheck: true, StatusCheckContexts: checks},
				{RuleName: "off", StatusCheckContexts: checks},
			}, nil
		},
	}
	if err := newForge(mock).EnsureRepoSetup(t.Context(), "org", "app", forge.SetupConfig{}); err != nil {
		t.Fatal(err)
	}
	edits := mock.CallsTo("EditBranchProtection")
	if len(edits) != 1 {
		t.Fatalf("edited %d rules, want 1", len(edits))
	}
	name, opts := edits[0].Args[2], edits[0].Args[3].(gitea.EditBranchProtectionOpts)
	if name != "off" || !*opts.EnableStatusCheck || !slices.Equal(opts.StatusCheckContexts, checks) {
		t.Errorf("rule %v: enabled = %v, required checks = %v, want off, true and %v", name, *opts.EnableStatusCheck, opts.StatusCheckContexts, checks)
	}
}

func TestForge_EnsureRepoSetup_NoExternalURLSkipsWebhook(t *testing.T) {
	mock := &gitea.MockClient{}
	f := newForge(mock)
	err := f.EnsureRepoSetup(context.Background(), "org", "app", forge.SetupConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(mock.CallsTo("ListWebhooks")) != 0 || len(mock.CallsTo("CreateWebhook")) != 0 {
		t.Error("webhook ops should be skipped when ExternalURL is empty")
	}
	if len(mock.CallsTo("ListBranchProtections")) != 1 {
		t.Error("branch protection should still run")
	}
}

// A rule the server refuses to change stops neither the next one nor the
// webhook. Any other error would likely hit those too, so it stops the setup.
func TestForge_EnsureRepoSetup_FailingRule(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		stops bool
	}{
		{"refused", &gitea.APIError{StatusCode: http.StatusNotFound}, false},
		{"server error", &gitea.APIError{StatusCode: http.StatusBadGateway}, true},
		{"timeout", context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &gitea.MockClient{
				ListBranchProtectionsFn: func(context.Context, string, string) ([]gitea.BranchProtection, error) {
					return []gitea.BranchProtection{{RuleName: "failing"}, {RuleName: "main"}}, nil
				},
				EditBranchProtectionFn: func(_ context.Context, _, _, name string, _ gitea.EditBranchProtectionOpts) error {
					if name == "failing" {
						return fmt.Errorf("edit rule: %w", tc.err)
					}
					return nil
				},
			}
			err := newForge(mock).EnsureRepoSetup(t.Context(), "org", "app", forge.SetupConfig{ExternalURL: "https://mq.example.com"})
			if errors.Is(err, tc.err) != tc.stops {
				t.Errorf("err = %v, want error: %v", err, tc.stops)
			}
			wantEdits, wantHooks := 2, 1
			if tc.stops {
				wantEdits, wantHooks = 1, 0
			}
			if edits, hooks := len(mock.CallsTo("EditBranchProtection")), len(mock.CallsTo("CreateWebhook")); edits != wantEdits || hooks != wantHooks {
				t.Errorf("tried %d rules and created %d webhooks, want %d and %d", edits, hooks, wantEdits, wantHooks)
			}
		})
	}
}

// Forgejo and Gitea < 1.26 only route rule names without a slash.
func TestHTTPClient_BranchProtection_EscapesRuleName(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()

	c := gitea.NewHTTPClient(srv.URL, "tok")
	if err := c.EditBranchProtection(t.Context(), "org", "app", "release/1", gitea.EditBranchProtectionOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetBranchProtection(t.Context(), "org", "app", "release/1"); err != nil {
		t.Fatal(err)
	}
	const want = "/api/v1/repos/org/app/branch_protections/release%2F1"
	if !slices.Equal(paths, []string{want, want}) {
		t.Errorf("paths = %v, want %s twice", paths, want)
	}
}

func TestForge_URLHelpers(t *testing.T) {
	f := gitea.NewForge(&gitea.MockClient{}, "https://gitea.example.com/")
	if got := f.RepoHTMLURL("org", "app"); got != "https://gitea.example.com/org/app" {
		t.Errorf("RepoHTMLURL = %q", got)
	}
	if got := f.BranchHTMLURL("org", "app", "gitea-mq/1"); got != "https://gitea.example.com/org/app/src/branch/gitea-mq/1" {
		t.Errorf("BranchHTMLURL = %q", got)
	}
}

func TestForge_Capabilities(t *testing.T) {
	cases := []struct {
		name       string
		forgejo    bool
		forgejoErr error
		version    string
		err        error
		want       bool
	}{
		{name: "gitea 1.24", version: "1.24.2", want: true},
		{name: "gitea 1.23", version: "1.23.5", want: false},
		{name: "forgejo", forgejo: true, version: "15.0.3", want: false},
		{name: "forgejo probe failure", forgejoErr: errors.New("boom"), version: "1.24.2", want: false},
		{name: "version probe failure", err: errors.New("boom"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &gitea.MockClient{
				IsForgejoFn:     func(context.Context) (bool, error) { return tc.forgejo, tc.forgejoErr },
				ServerVersionFn: func(context.Context) (string, error) { return tc.version, tc.err },
			}
			f := newForge(mock)
			if got := f.Capabilities().StatusWebhook; got != tc.want {
				t.Fatalf("StatusWebhook = %v, want %v", got, tc.want)
			}
			// Result is cached; a second call must not probe again.
			f.Capabilities()
			if calls := len(mock.CallsTo("IsForgejo")); calls != 1 {
				t.Fatalf("IsForgejo calls = %d, want 1", calls)
			}
		})
	}
}
