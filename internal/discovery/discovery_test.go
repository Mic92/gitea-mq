package discovery_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mic92/gitea-mq/internal/discovery"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitea"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/registry"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

func newTestSetup(t *testing.T) (*registry.RepoRegistry, *gitea.MockClient, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pool := testutil.TestDB(t)
	mock := &gitea.MockClient{}
	forges := forge.NewSet()
	forges.Register(gitea.NewForge(mock, "https://gitea.example.com"))
	forges.Register(&forge.MockForge{KindVal: forge.KindGithub})
	reg := registry.New(ctx, &registry.Deps{
		Forges:         forges,
		Queue:          queue.NewService(pool),
		PollInterval:   time.Hour,
		CheckTimeout:   time.Hour,
		SuccessTimeout: 5 * time.Minute,
	})
	return reg, mock, ctx
}

func giteaSrc(mock *gitea.MockClient) discovery.Source {
	return discovery.Source{Kind: forge.KindGitea, List: gitea.TopicSource(mock, "merge-queue")}
}

func TestDiscoverOnce_TopicMatching_AdminFilter(t *testing.T) {
	reg, mock, ctx := newTestSetup(t)
	mock.SearchReposByTopicFn = func(_ context.Context, _ string) ([]gitea.Repo, error) {
		return []gitea.Repo{
			{FullName: "org/app", Owner: gitea.RepoOwner{Login: "org"}, Name: "app", Permissions: gitea.RepoPermissions{Admin: true}},
			{FullName: "org/ro", Owner: gitea.RepoOwner{Login: "org"}, Name: "ro", Permissions: gitea.RepoPermissions{Pull: true}},
		}, nil
	}

	discovery.DiscoverOnce(ctx, &discovery.Deps{Registry: reg, Sources: []discovery.Source{giteaSrc(mock)}})

	if !reg.Contains("gitea:org/app") {
		t.Error("admin repo not discovered")
	}
	if reg.Contains("gitea:org/ro") {
		t.Error("read-only repo should be skipped")
	}
}

func TestDiscoverOnce_RemovesAndKeepsExplicit(t *testing.T) {
	reg, mock, ctx := newTestSetup(t)
	mock.SearchReposByTopicFn = func(_ context.Context, _ string) ([]gitea.Repo, error) {
		return []gitea.Repo{
			{FullName: "org/app", Owner: gitea.RepoOwner{Login: "org"}, Name: "app", Permissions: gitea.RepoPermissions{Admin: true}},
		}, nil
	}
	deps := &discovery.Deps{
		Registry:      reg,
		Sources:       []discovery.Source{giteaSrc(mock)},
		ExplicitRepos: []forge.RepoRef{{Forge: forge.KindGitea, Owner: "org", Name: "legacy"}},
	}

	discovery.DiscoverOnce(ctx, deps)
	if !reg.Contains("gitea:org/app") || !reg.Contains("gitea:org/legacy") {
		t.Fatalf("first cycle: app=%v legacy=%v", reg.Contains("gitea:org/app"), reg.Contains("gitea:org/legacy"))
	}

	mock.SearchReposByTopicFn = func(_ context.Context, _ string) ([]gitea.Repo, error) { return nil, nil }
	discovery.DiscoverOnce(ctx, deps)

	if reg.Contains("gitea:org/app") {
		t.Error("topic-lost repo should be removed")
	}
	if !reg.Contains("gitea:org/legacy") {
		t.Error("explicit repo must never be removed")
	}
}

// Gitea sends no webhook for branch protection changes, so the loop must find
// rules added later, without any source, next to a repo that hangs and with more
// repos than are set up at once.
func TestRun_AddsCheckToLaterRules(t *testing.T) {
	reg, mock, ctx := newTestSetup(t)
	for i := range 17 {
		if err := reg.Add(ctx, forge.RepoRef{Forge: forge.KindGitea, Owner: "org", Name: fmt.Sprintf("app-%02d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	mock.ListBranchProtectionsFn = func(ctx context.Context, _, repo string) ([]gitea.BranchProtection, error) {
		if repo == "app-00" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []gitea.BranchProtection{{RuleName: "main"}}, nil
	}
	checks := make(chan []string, 1)
	mock.EditBranchProtectionFn = func(_ context.Context, _, repo, _ string, opts gitea.EditBranchProtectionOpts) error {
		if repo == "app-16" {
			checks <- opts.StatusCheckContexts
		}
		return nil
	}

	go discovery.Run(ctx, &discovery.Deps{Registry: reg}, time.Millisecond)

	select {
	case got := <-checks:
		if !slices.Equal(got, []string{"gitea-mq"}) {
			t.Errorf("required checks = %v, want [gitea-mq]", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rule added later never got the gitea-mq check")
	}
}

// Admins must see that a new repo is not gated, but not again on every run.
func TestRun_WarnsAboutMissingRulesOnce(t *testing.T) {
	reg, _, ctx := newTestSetup(t)
	logs, w := io.Pipe()
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		_ = logs.Close() // First, as it frees writers that still block.
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	})
	time.AfterFunc(5*time.Second, func() { _ = w.Close() })

	repo := forge.RepoRef{Forge: forge.KindGitea, Owner: "org", Name: "app"}
	go discovery.Run(ctx, &discovery.Deps{Registry: reg, ExplicitRepos: []forge.RepoRef{repo}}, time.Millisecond)

	var got []string
	for lines := bufio.NewScanner(logs); len(got) < 2 && lines.Scan(); {
		if strings.Contains(lines.Text(), "no branch protection rules") {
			got = append(got, strings.Fields(lines.Text())[1])
		}
	}
	if want := []string{"level=WARN", "level=DEBUG"}; !slices.Equal(got, want) {
		t.Errorf("missing rules logged at %v, want %v", got, want)
	}
}

// Nothing reports the check on a repo that just lost its topic, so putting it
// back would block its PRs for good. On GitHub each setup writes.
func TestRun_LeavesRemovedAndGithubReposAlone(t *testing.T) {
	reg, mock, ctx := newTestSetup(t)
	for _, kind := range []forge.Kind{forge.KindGitea, forge.KindGithub} {
		if err := reg.Add(ctx, forge.RepoRef{Forge: kind, Owner: "org", Name: "app"}); err != nil {
			t.Fatal(err)
		}
	}
	mock.ListBranchProtectionsFn = func(context.Context, string, string) ([]gitea.BranchProtection, error) {
		return []gitea.BranchProtection{{RuleName: "main"}}, nil
	}
	runs := make(chan struct{})
	mock.SearchReposByTopicFn = func(context.Context, string) ([]gitea.Repo, error) {
		runs <- struct{}{}
		return nil, nil
	}

	go discovery.Run(ctx, &discovery.Deps{Registry: reg, Sources: []discovery.Source{giteaSrc(mock)}}, time.Millisecond)
	<-runs
	<-runs // The first run is over once the second starts.

	if n := len(mock.CallsTo("EditBranchProtection")); n != 0 {
		t.Errorf("edited rules of the removed repo %d times, want 0", n)
	}
	gh, _ := reg.Lookup("github:org/app")
	if n := len(gh.Monitor.Deps.Forge.(*forge.MockForge).CallsTo("EnsureRepoSetup")); n != 1 {
		t.Errorf("set up the GitHub repo %d times, want 1", n)
	}
}

// One forge being down must not evict the other forge's repos.
func TestDiscoverOnce_SourceErrorIsolated(t *testing.T) {
	reg, mock, ctx := newTestSetup(t)
	mock.SearchReposByTopicFn = func(_ context.Context, _ string) ([]gitea.Repo, error) {
		return []gitea.Repo{
			{FullName: "org/app", Owner: gitea.RepoOwner{Login: "org"}, Name: "app", Permissions: gitea.RepoPermissions{Admin: true}},
		}, nil
	}
	ghRefs := []forge.RepoRef{{Forge: forge.KindGithub, Owner: "gh", Name: "proj"}}
	ghSrc := discovery.Source{Kind: forge.KindGithub, List: func(context.Context) ([]forge.RepoRef, error) { return ghRefs, nil }}
	deps := &discovery.Deps{Registry: reg, Sources: []discovery.Source{giteaSrc(mock), ghSrc}}

	discovery.DiscoverOnce(ctx, deps)
	if !reg.Contains("gitea:org/app") || !reg.Contains("github:gh/proj") {
		t.Fatal("seed failed")
	}

	// Gitea goes down; GitHub source now returns empty.
	mock.SearchReposByTopicFn = func(_ context.Context, _ string) ([]gitea.Repo, error) {
		return nil, fmt.Errorf("connection refused")
	}
	ghRefs = nil
	discovery.DiscoverOnce(ctx, deps)

	if !reg.Contains("gitea:org/app") {
		t.Error("gitea repo evicted while gitea source is down")
	}
	if reg.Contains("github:gh/proj") {
		t.Error("github repo not removed despite healthy empty source")
	}
}
