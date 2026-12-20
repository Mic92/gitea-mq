// Package github implements forge.Forge for GitHub via a GitHub App.
package github

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/bradleyfalzon/ghinstallation/v2"
	gh "github.com/google/go-github/v84/github"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/httpx"
)

// DefaultBaseURL is github.com's REST root. Tests inject a ghfake URL.
const DefaultBaseURL = "https://api.github.com"

// App holds a GitHub App identity and vends per-installation API clients.
//
// GitHub Apps cannot act on a repository without an installation that covers
// it, so the repo→installation map is the routing table for every API call.
type App struct {
	appID   int64
	baseURL string // REST root, no trailing slash
	atr     *ghinstallation.AppsTransport

	// appClient is JWT-authenticated and may only call /app/* endpoints.
	appClient *gh.Client

	mu          sync.Mutex
	instClients map[int64]*gh.Client
	instTokens  map[int64]*ghinstallation.Transport
	repoInstall map[string]int64 // owner/name -> installation ID
	// Lower-cased. Empty allows every owner.
	allowedOwners map[string]bool
}

// NewApp constructs an App. baseURL must be the REST root (e.g.
// https://api.github.com or http://127.0.0.1:PORT/api/v3 for ghfake).
func NewApp(appID int64, privateKey []byte, baseURL string) (*App, error) {
	baseURL = cmp.Or(baseURL, DefaultBaseURL)
	// Wrap the base transport in an ETag cache so unchanged GETs revalidate
	// with a 304, which GitHub does not charge against the rate limit. Both
	// the app client and every installation client derive from this transport
	// (installation clients reuse atr.tr), so all reads are covered.
	caching := newETagCache(httpx.NewRetryTransport(http.DefaultTransport), 4096)
	atr, err := ghinstallation.NewAppsTransport(caching, appID, privateKey)
	if err != nil {
		return nil, fmt.Errorf("github app transport: %w", err)
	}
	atr.BaseURL = baseURL

	appClient, err := newClient(&http.Client{Transport: atr}, baseURL)
	if err != nil {
		return nil, err
	}
	return &App{
		appID:       appID,
		baseURL:     baseURL,
		atr:         atr,
		appClient:   appClient,
		instClients: map[int64]*gh.Client{},
		instTokens:  map[int64]*ghinstallation.Transport{},
		repoInstall: map[string]int64{},
	}, nil
}

// newClient builds a go-github client rooted at baseURL. For github.com the
// enterprise-URL helper would mangle the path, so it is special-cased.
func newClient(hc *http.Client, baseURL string) (*gh.Client, error) {
	hc.Timeout = httpx.DefaultTimeout
	if baseURL == DefaultBaseURL {
		return gh.NewClient(hc), nil
	}
	return gh.NewClient(hc).WithEnterpriseURLs(baseURL, baseURL)
}

func (a *App) AppID() int64 { return a.appID }

// AllowOwners restricts the App to repos of these users and orgs. A public
// App can be installed by anyone, so installation alone authorizes nothing
// then. Call before the first Refresh.
func (a *App) AllowOwners(owners []string) {
	a.allowedOwners = map[string]bool{}
	for _, o := range owners {
		a.allowedOwners[strings.ToLower(o)] = true
	}
}

// graphqlURL derives the GraphQL endpoint from the REST base. github.com and
// GHES place it differently relative to the REST root.
func (a *App) graphqlURL() string {
	if a.baseURL == DefaultBaseURL {
		return "https://api.github.com/graphql"
	}
	return strings.TrimSuffix(a.baseURL, "/api/v3") + "/api/graphql"
}

func (a *App) installationClient(id int64) (*gh.Client, error) {
	a.mu.Lock()
	if c, ok := a.instClients[id]; ok {
		a.mu.Unlock()
		return c, nil
	}
	a.mu.Unlock()

	itr := ghinstallation.NewFromAppsTransport(a.atr, id)
	itr.BaseURL = a.baseURL
	c, err := newClient(&http.Client{Transport: itr}, a.baseURL)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	a.instClients[id] = c
	a.instTokens[id] = itr
	a.mu.Unlock()
	return c, nil
}

// RepoToken returns a current installation token for the repository, for git
// over HTTPS. ghinstallation refreshes it before it expires.
func (a *App) RepoToken(ctx context.Context, owner, name string) (string, error) {
	a.mu.Lock()
	id, ok := a.repoInstall[owner+"/"+name]
	a.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("github: no installation covers %s/%s", owner, name)
	}
	if _, err := a.installationClient(id); err != nil {
		return "", err
	}
	a.mu.Lock()
	itr := a.instTokens[id]
	a.mu.Unlock()
	return itr.Token(ctx)
}

// Refresh repopulates the repo→installation map from the App's current
// installations. Called at startup and on installation* webhooks so newly
// installed repos become routable without restart.
func (a *App) Refresh(ctx context.Context) error {
	repoInstall := map[string]int64{}

	for inst, err := range a.appClient.Apps.ListInstallationsIter(ctx, &gh.ListOptions{PerPage: 100}) {
		if err != nil {
			return fmt.Errorf("list installations: %w", err)
		}
		ic, err := a.installationClient(inst.GetID())
		if err != nil {
			return err
		}
		for repo, err := range ic.Apps.ListReposIter(ctx, &gh.ListOptions{PerPage: 100}) {
			if err != nil {
				return fmt.Errorf("list repos for installation %d: %w", inst.GetID(), err)
			}
			owner := strings.ToLower(repo.GetOwner().GetLogin())
			if len(a.allowedOwners) > 0 && !a.allowedOwners[owner] {
				continue
			}
			repoInstall[repo.GetFullName()] = inst.GetID()
		}
	}

	a.mu.Lock()
	a.repoInstall = repoInstall
	a.mu.Unlock()
	return nil
}

// Ping verifies GitHub is reachable and accepts the App's JWT (GET /app).
func (a *App) Ping(ctx context.Context) error {
	if _, _, err := a.appClient.Apps.Get(ctx, ""); err != nil {
		return fmt.Errorf("get app: %w", err)
	}
	return nil
}

// SyncHookConfig points the App's single global webhook at this instance so
// the secret never has to be entered in the GitHub UI by hand.
func (a *App) SyncHookConfig(ctx context.Context, externalURL, secret string) error {
	if externalURL == "" || secret == "" {
		return nil
	}
	url := strings.TrimRight(externalURL, "/") + "/webhook/github"
	_, _, err := a.appClient.Apps.UpdateHookConfig(ctx, &gh.HookConfig{
		URL:         gh.Ptr(url),
		Secret:      gh.Ptr(secret),
		ContentType: gh.Ptr("json"),
	})
	if err != nil {
		return fmt.Errorf("update app hook config: %w", err)
	}
	return nil
}

func (a *App) Repos() []forge.RepoRef {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]forge.RepoRef, 0, len(a.repoInstall))
	for full := range a.repoInstall {
		owner, name, ok := strings.Cut(full, "/")
		if !ok {
			continue
		}
		out = append(out, forge.RepoRef{Forge: forge.KindGithub, Owner: owner, Name: name})
	}
	return out
}

func (a *App) ClientForRepo(owner, name string) (*gh.Client, error) {
	a.mu.Lock()
	id, ok := a.repoInstall[owner+"/"+name]
	a.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("github: no installation covers %s/%s", owner, name)
	}
	return a.installationClient(id)
}
