package github_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Mic92/gitea-mq/internal/forge"
	githubpkg "github.com/Mic92/gitea-mq/internal/github"
	"github.com/Mic92/gitea-mq/internal/github/ghfake"
	"github.com/Mic92/gitea-mq/internal/testutil"
)

func newTestApp(t *testing.T, srv *ghfake.Server) *githubpkg.App {
	t.Helper()
	app, err := githubpkg.NewApp(1, testutil.GithubAppKey(), srv.URL+"/api/v3")
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	if err := app.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	return app
}

func TestApp_RefreshRoutesByInstallation(t *testing.T) {
	srv := ghfake.New()
	defer srv.Close()

	srv.AddRepo("orgA", "app")
	srv.AddRepo("orgB", "lib")
	srv.AddInstallation(100, "orgA/app")
	srv.AddInstallation(200, "orgB/lib")

	app := newTestApp(t, srv)

	repos := app.Repos()
	slices.SortFunc(repos, func(a, b forge.RepoRef) int { return strings.Compare(a.String(), b.String()) })
	want := []forge.RepoRef{
		{Forge: forge.KindGithub, Owner: "orgA", Name: "app"},
		{Forge: forge.KindGithub, Owner: "orgB", Name: "lib"},
	}
	if !slices.Equal(repos, want) {
		t.Fatalf("Repos() = %v", repos)
	}

	// Distinct installations must yield distinct clients (different tokens).
	cA, err := app.ClientForRepo("orgA", "app")
	if err != nil {
		t.Fatalf("ClientForRepo orgA: %v", err)
	}
	cB, err := app.ClientForRepo("orgB", "lib")
	if err != nil {
		t.Fatalf("ClientForRepo orgB: %v", err)
	}
	if cA == cB {
		t.Error("expected distinct clients for distinct installations")
	}

	if _, err := app.ClientForRepo("orgC", "nope"); err == nil {
		t.Error("expected error for repo without installation")
	}
}

// A public App can be installed by anyone. Only allowed owners are managed.
func TestApp_RefreshSkipsOwnersNotAllowed(t *testing.T) {
	srv := ghfake.New()
	defer srv.Close()

	srv.AddRepo("orgA", "app")
	srv.AddRepo("stranger", "repo")
	srv.AddInstallation(100, "orgA/app")
	srv.AddInstallation(200, "stranger/repo")

	app, err := githubpkg.NewApp(1, testutil.GithubAppKey(), srv.URL+"/api/v3")
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	app.AllowOwners([]string{"ORGa"})
	if err := app.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	want := []forge.RepoRef{{Forge: forge.KindGithub, Owner: "orgA", Name: "app"}}
	if repos := app.Repos(); !slices.Equal(repos, want) {
		t.Fatalf("Repos() = %v", repos)
	}
	if _, err := app.ClientForRepo("stranger", "repo"); err == nil {
		t.Error("expected error for an owner that is not allowed")
	}
}

func TestApp_SyncHookConfig(t *testing.T) {
	srv := ghfake.New()
	defer srv.Close()
	app := newTestApp(t, srv)

	if err := app.SyncHookConfig(context.Background(), "https://mq.example.com/", "s3cr3t"); err != nil {
		t.Fatalf("SyncHookConfig: %v", err)
	}
	want := ghfake.HookConfig{
		URL:         "https://mq.example.com/webhook/github",
		Secret:      "s3cr3t",
		ContentType: "json", // form-encoded payloads are not parsed by the handler
	}
	if got := srv.HookConfig(); got != want {
		t.Errorf("hook config = %+v, want %+v", got, want)
	}
}

func TestApp_Ping(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				scheme, credential, _ := strings.Cut(req.Header.Get("Authorization"), " ")
				if req.Method != http.MethodGet || req.URL.Path != "/api/v3/app" || !strings.EqualFold(scheme, "Bearer") || credential == "" {
					t.Errorf("expected an authenticated GET /app")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte("{}"))
			}))
			defer srv.Close()
			app, err := githubpkg.NewApp(1, testutil.GithubAppKey(), srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			if err := app.Ping(t.Context()); (err == nil) != (status == http.StatusOK) {
				t.Errorf("Ping with status %d returned %v", status, err)
			}
		})
	}
}
