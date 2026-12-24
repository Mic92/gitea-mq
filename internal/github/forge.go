package github

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v84/github"

	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/gitcache"
)

var (
	_ forge.Forge         = (*githubForge)(nil)
	_ forge.StackResolver = (*githubForge)(nil)
	_ forge.LinearBuilder = (*githubForge)(nil)
)

type githubForge struct {
	app       *App
	htmlURL   string // https://github.com or GHES web root
	gitURL    string // clone URL root; defaults to htmlURL
	gitCache  *gitcache.Cache
	checkRuns checkRunCache

	labels sync.Map
}

// Option configures NewForge.
type Option func(*githubForge)

// WithGitCache lets the forge build linear batch branches in cache.
func WithGitCache(c *gitcache.Cache) Option {
	return func(f *githubForge) { f.gitCache = c }
}

// WithGitURL overrides the clone URL root (<root>/<owner>/<name>.git), which
// defaults to the web root. Tests point it at local bare repositories.
func WithGitURL(root string) Option {
	return func(f *githubForge) { f.gitURL = root }
}

// NewForge wraps a GitHub App as a forge. htmlURL is the user-facing web root
// (distinct from the API base URL); empty defaults to github.com.
func NewForge(app *App, htmlURL string, opts ...Option) forge.Forge {
	f := &githubForge{app: app, htmlURL: cmp.Or(htmlURL, "https://github.com")}
	for _, o := range opts {
		o(f)
	}
	f.gitURL = cmp.Or(f.gitURL, f.htmlURL)
	return f
}

// BuildLinear builds the batch branch in the git cache and pushes it once,
// authenticated as the App installation.
func (f *githubForge) BuildLinear(ctx context.Context, owner, name, base string, picks []forge.Pick, branch string) (string, []forge.MergeStep, error) {
	if f.gitCache == nil {
		return "", nil, errors.New("github: linear batches need a git cache (WithGitCache)")
	}
	token, err := f.app.RepoToken(ctx, owner, name)
	if err != nil {
		return "", nil, fmt.Errorf("installation token for %s/%s: %w", owner, name, err)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	auth := &gitcache.Auth{Prefix: f.gitURL + "/", Header: "Authorization: Basic " + basic, Secret: token}
	url := fmt.Sprintf("%s/%s/%s.git", f.gitURL, owner, name)
	return f.gitCache.BuildLinearBranch(ctx, url, auth, owner, name, base, picks, branch)
}

func (f *githubForge) Kind() forge.Kind { return forge.KindGithub }

func (f *githubForge) Capabilities() forge.Capabilities {
	return forge.Capabilities{StatusWebhook: true}
}

func (f *githubForge) RepoHTMLURL(owner, name string) string {
	return fmt.Sprintf("%s/%s/%s", f.htmlURL, owner, name)
}

func (f *githubForge) BranchHTMLURL(owner, name, branch string) string {
	return fmt.Sprintf("%s/%s/%s/tree/%s", f.htmlURL, owner, name, branch)
}

func toForgePR(p *gh.PullRequest) forge.PR {
	var labels []string
	for _, l := range p.Labels {
		labels = append(labels, l.GetName())
	}
	return forge.PR{
		Labels:           labels,
		Number:           int64(p.GetNumber()),
		Title:            p.GetTitle(),
		State:            p.GetState(),
		Merged:           p.GetMerged(),
		AuthorLogin:      p.GetUser().GetLogin(),
		HeadBranch:       p.GetHead().GetRef(),
		HeadSHA:          p.GetHead().GetSHA(),
		BaseBranch:       p.GetBase().GetRef(),
		HTMLURL:          p.GetHTMLURL(),
		AutoMergeEnabled: p.GetAutoMerge() != nil,
		Draft:            p.GetDraft(),
	}
}

func (f *githubForge) MergeLabelAdder(ctx context.Context, owner, name string, number int64, label string) (string, bool, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return "", false, err
	}
	var login string
	for ev, err := range c.Issues.ListIssueEventsIter(ctx, owner, name, int(number), &gh.ListOptions{PerPage: 100}) {
		if err != nil {
			return "", false, err
		}
		if ev.GetEvent() == "labeled" && strings.EqualFold(ev.GetLabel().GetName(), label) {
			login = ev.GetActor().GetLogin()
		}
	}
	if login == "" {
		return "", false, nil
	}
	perm, resp, err := c.Repositories.GetPermissionLevel(ctx, owner, name, login)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return login, false, nil
		}
		return login, false, err
	}
	// Maintain reports as "write" and triage as "read".
	p := perm.GetPermission()
	return login, p == "write" || p == "admin", nil
}

func (f *githubForge) ListOpenPRs(ctx context.Context, owner, name string) ([]forge.PR, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return nil, err
	}
	var out []forge.PR
	opts := &gh.PullRequestListOptions{State: "open", ListOptions: gh.ListOptions{PerPage: 100}}
	for p, err := range c.PullRequests.ListIter(ctx, owner, name, opts) {
		if err != nil {
			return nil, err
		}
		out = append(out, toForgePR(p))
	}
	return out, nil
}

func (f *githubForge) GetPR(ctx context.Context, owner, name string, number int64) (*forge.PR, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return nil, err
	}
	p, resp, err := c.PullRequests.Get(ctx, owner, name, int(number))
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %w", forge.ErrNotFound, err)
		}
		return nil, err
	}
	fp := toForgePR(p)
	return &fp, nil
}

func (f *githubForge) SetMQStatus(ctx context.Context, owner, name, sha string, st forge.MQStatus) error {
	status, concl := checkRunFields(string(st.State))
	return f.upsertCheckRun(ctx, owner, name, sha, forge.MQContext, status, concl, st.Description, st.TargetURL)
}

func (f *githubForge) MirrorCheck(ctx context.Context, owner, name, sha, checkContext string, c forge.Check) error {
	status, concl := checkRunFields(string(c.State))
	return f.upsertCheckRun(ctx, owner, name, sha, checkContext, status, concl, c.Description, c.TargetURL)
}

func (f *githubForge) GetRequiredChecks(ctx context.Context, owner, name, branch string) ([]string, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return nil, err
	}
	rules, _, err := c.Repositories.GetRulesForBranch(ctx, owner, name, branch, nil)
	if err != nil {
		return nil, err
	}
	var contexts []string
	for _, r := range rules.RequiredStatusChecks {
		for _, sc := range r.Parameters.RequiredStatusChecks {
			contexts = append(contexts, sc.Context)
		}
	}

	// Classic branch protection is separate from rulesets:
	// 404 means the branch is unprotected.
	rsc, resp, err := c.Repositories.GetRequiredStatusChecks(ctx, owner, name, branch)
	if err != nil && (resp == nil || resp.StatusCode != http.StatusNotFound) {
		return nil, fmt.Errorf("get branch protection checks for %s: %w", branch, err)
	}
	if err == nil && rsc.Contexts != nil {
		contexts = append(contexts, *rsc.Contexts...)
	}

	var out []string
	seen := map[string]bool{}
	for _, c := range contexts {
		if !forge.IsOwnContext(c) && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *githubForge) GetCheckStates(ctx context.Context, owner, name, sha string) (map[string]forge.Check, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return nil, err
	}
	out := map[string]forge.Check{}
	latestRunIDs := map[string]int64{}

	opts := &gh.ListCheckRunsOptions{ListOptions: gh.ListOptions{PerPage: 100}}
	for cr, err := range c.Checks.ListCheckRunsForRefIter(ctx, owner, name, sha, opts) {
		if err != nil {
			return nil, err
		}
		// gitea-mq/* mirrors are kept on purpose: stale-mirror cleanup needs them.
		if cr.GetName() == forge.MQContext {
			continue
		}
		// Retries and concurrency cancellation can leave multiple runs for one
		// context. GitHub evaluates the newest run, so do not let an older run
		// overwrite its state when API pages contain both.
		if latestID, ok := latestRunIDs[cr.GetName()]; ok && cr.GetID() < latestID {
			continue
		}
		latestRunIDs[cr.GetName()] = cr.GetID()
		out[cr.GetName()] = forge.Check{
			State:       CheckRunToState(cr.GetStatus(), cr.GetConclusion()),
			Description: cr.GetOutput().GetSummary(),
			TargetURL:   cr.GetDetailsURL(),
			RunID:       cr.GetID(),
		}
	}

	// Legacy commit statuses (third-party CI not on Checks API). Check runs
	// win on context collision because they are the App-native surface.
	for st, err := range c.Repositories.ListStatusesIter(ctx, owner, name, sha, &gh.ListOptions{PerPage: 100}) {
		if err != nil {
			return nil, err
		}
		if st.GetContext() == forge.MQContext {
			continue
		}
		if _, ok := out[st.GetContext()]; ok {
			continue
		}
		out[st.GetContext()] = forge.Check{
			State:       forge.ParseCheckState(st.GetState()),
			Description: st.GetDescription(),
			TargetURL:   st.GetTargetURL(),
		}
	}
	return out, nil
}

func (f *githubForge) CreateMergeBranch(ctx context.Context, owner, name, base, headSHA, branch string) (string, bool, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return "", false, err
	}

	baseRef, _, err := c.Git.GetRef(ctx, owner, name, "heads/"+base)
	if err != nil {
		return "", false, fmt.Errorf("resolve base %s: %w", base, err)
	}
	baseSHA := baseRef.GetObject().GetSHA()

	_, _, err = c.Git.CreateRef(ctx, owner, name, gh.CreateRef{
		Ref: "refs/heads/" + branch,
		SHA: baseSHA,
	})
	if err != nil {
		// 422 is overloaded (already exists, ruleset rejection, D/F ref
		// conflict). Only the first is recoverable; falling back to UpdateRef
		// for the rest would mask the real cause behind "does not exist".
		var ghErr *gh.ErrorResponse
		if !errors.As(err, &ghErr) || !strings.Contains(ghErr.Message, "already exists") {
			return "", false, fmt.Errorf("create ref %s: %w", branch, err)
		}
		// Ref already exists from a crashed previous attempt. Force it to the
		// current base tip so the merge result reflects a fresh base.
		if _, _, err := c.Git.UpdateRef(ctx, owner, name, "heads/"+branch,
			gh.UpdateRef{SHA: baseSHA, Force: gh.Ptr(true)}); err != nil {
			return "", false, fmt.Errorf("reset stale ref %s: %w", branch, err)
		}
	}

	sha, conflict, err := mergeHead(ctx, c, owner, name, branch, headSHA)
	if err != nil || conflict {
		return "", conflict, err
	}
	// 204: head already contained in base; the branch tip is the result.
	if sha == "" {
		return baseSHA, false, nil
	}
	return sha, false, nil
}

// mergeHead merges headSHA into branch via the repo merge API. It returns the
// merge commit SHA, or an empty SHA when GitHub answers 204 (head already
// contained in branch), or conflict=true on a 409.
func mergeHead(ctx context.Context, c *gh.Client, owner, name, branch, headSHA string) (string, bool, error) {
	commit, resp, err := c.Repositories.Merge(ctx, owner, name, &gh.RepositoryMergeRequest{
		Base: gh.Ptr(branch),
		Head: gh.Ptr(headSHA),
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusConflict {
			return "", true, nil
		}
		return "", false, fmt.Errorf("merge %s into %s: %w", headSHA, branch, err)
	}
	return commit.GetSHA(), false, nil
}

func (f *githubForge) MergeInto(ctx context.Context, owner, name, branch, headSHA string) (string, bool, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return "", false, err
	}
	sha, conflict, err := mergeHead(ctx, c, owner, name, branch, headSHA)
	if err != nil || conflict {
		return "", conflict, err
	}
	if sha == "" {
		// 204: head already in branch — ask the ref for the current tip.
		ref, _, err := c.Git.GetRef(ctx, owner, name, "heads/"+branch)
		if err != nil {
			return "", false, fmt.Errorf("resolve %s after no-op merge: %w", branch, err)
		}
		return ref.GetObject().GetSHA(), false, nil
	}
	return sha, false, nil
}

func (f *githubForge) FastForward(ctx context.Context, owner, name, branch, sha string) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	_, resp, err := c.Git.UpdateRef(ctx, owner, name, "heads/"+branch,
		gh.UpdateRef{SHA: sha, Force: gh.Ptr(false)})
	if err == nil {
		return nil
	}
	var ghErr *gh.ErrorResponse
	if errors.As(err, &ghErr) {
		msg := strings.ToLower(ghErr.Message)
		if strings.Contains(msg, "fast forward") || strings.Contains(msg, "fast-forward") {
			return forge.ErrNotFastForward
		}
		// Ruleset / branch-protection rejections come back as 422 or 403
		// with assorted phrasings, e.g. "Repository rule violations found".
		if resp != nil && (resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode == http.StatusUnprocessableEntity &&
				(strings.Contains(msg, "protected branch") || strings.Contains(msg, "rule")))) {
			return &forge.PushDeniedError{Branch: branch, Message: ghErr.Message}
		}
	}
	return fmt.Errorf("fast-forward %s to %s: %w", branch, sha, err)
}

func (f *githubForge) ClosePR(ctx context.Context, owner, name string, number int64) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	_, _, err = c.PullRequests.Edit(ctx, owner, name, int(number), &gh.PullRequest{State: gh.Ptr("closed")})
	if err != nil {
		var ghErr *gh.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response != nil &&
			ghErr.Response.StatusCode == http.StatusUnprocessableEntity {
			// Already closed/merged.
			return nil
		}
		return err
	}
	return nil
}

func (f *githubForge) IsUpToDate(ctx context.Context, owner, name, base, headSHA string) (bool, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return false, err
	}
	// per_page=1: we only need behind_by, not the commit list.
	cmp, _, err := c.Repositories.CompareCommits(ctx, owner, name, base, headSHA, &gh.ListOptions{PerPage: 1})
	if err != nil {
		return false, fmt.Errorf("compare %s...%s: %w", base, headSHA, err)
	}
	return cmp.GetBehindBy() == 0, nil
}

func (f *githubForge) DeleteBranch(ctx context.Context, owner, name, branch string) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	resp, err := c.Git.DeleteRef(ctx, owner, name, "heads/"+branch)
	// Idempotent: callers delete defensively after success/failure. GitHub
	// returns 422 for a missing ref on an existing repo, 404 otherwise.
	if resp != nil && (resp.StatusCode == http.StatusUnprocessableEntity || resp.StatusCode == http.StatusNotFound) {
		return nil
	}
	return err
}

func (f *githubForge) ListBranches(ctx context.Context, owner, name string) ([]string, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return nil, err
	}
	var out []string
	opts := &gh.BranchListOptions{ListOptions: gh.ListOptions{PerPage: 100}}
	for b, err := range c.Repositories.ListBranchesIter(ctx, owner, name, opts) {
		if err != nil {
			return nil, err
		}
		out = append(out, b.GetName())
	}
	return out, nil
}

const disableAutoMergeMutation = `mutation($id:ID!){disablePullRequestAutoMerge(input:{pullRequestId:$id}){clientMutationId}}`

func (f *githubForge) CancelAutoMerge(ctx context.Context, owner, name string, number int64) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	pr, _, err := c.PullRequests.Get(ctx, owner, name, int(number))
	if err != nil {
		return err
	}

	err = f.graphql(ctx, c, disableAutoMergeMutation, map[string]any{"id": pr.GetNodeID()}, nil)
	var gqlErr *graphqlError
	// Already disabled is success for the queue's purposes.
	if errors.As(err, &gqlErr) && strings.Contains(strings.ToLower(gqlErr.Message), "not enabled") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("disablePullRequestAutoMerge: %w", err)
	}
	return nil
}

const reviewDecisionQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){pullRequest(number:$number){reviewDecision}}}`

// MergeHold reads reviewDecision, which folds classic branch protection
// and rulesets into one verdict; null means no review is required. base is
// implied by the PR.
func (f *githubForge) MergeHold(ctx context.Context, owner, name string, number int64, _ string) (string, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return "", err
	}
	var data struct {
		Repository struct {
			PullRequest struct {
				ReviewDecision *string `json:"reviewDecision"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	vars := map[string]any{"owner": owner, "name": name, "number": number}
	if err := f.graphql(ctx, c, reviewDecisionQuery, vars, &data); err != nil {
		return "", fmt.Errorf("read reviewDecision: %w", err)
	}
	switch d := data.Repository.PullRequest.ReviewDecision; {
	case d == nil, *d == "APPROVED":
		return "", nil
	case *d == "CHANGES_REQUESTED":
		return "Changes requested", nil
	default: // REVIEW_REQUIRED
		return "Waiting for approval", nil
	}
}

// graphqlError is the first error of a GraphQL response.
type graphqlError struct{ Message string }

func (e *graphqlError) Error() string { return "graphql: " + e.Message }

// graphql posts query with vars and decodes the response's data into out
// (skipped when nil).
func (f *githubForge) graphql(ctx context.Context, c *gh.Client, query string, vars map[string]any, out any) error {
	payload, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, "POST", f.app.graphqlURL(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.Client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	var body struct {
		Data   json.RawMessage            `json:"data"`
		Errors []struct{ Message string } `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fmt.Errorf("decode graphql response (HTTP %d): %w", resp.StatusCode, err)
	}
	if len(body.Errors) > 0 {
		return &graphqlError{Message: body.Errors[0].Message}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body.Data, out)
}

func (f *githubForge) RemoveLabel(ctx context.Context, owner, name string, number int64, label string) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	resp, err := c.Issues.RemoveLabelForIssue(ctx, owner, name, int(number), url.PathEscape(label))
	// Idempotent: the label may already be gone.
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

func stackAPIPath(owner, name string) string {
	return fmt.Sprintf("repos/%s/%s/stacks", owner, name)
}

type remoteStack struct {
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	PullRequests []struct {
		Number   int     `json:"number"`
		MergedAt *string `json:"merged_at"`
		Head     struct {
			Sha string `json:"sha"`
		} `json:"head"`
	} `json:"pull_requests"`
}

// ResolveStack returns nil when the PR is not stacked or the repo has
// stacked PRs disabled (404).
func (f *githubForge) ResolveStack(ctx context.Context, owner, name string, number int64) (*forge.Stack, error) {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return nil, err
	}
	req, err := c.NewRequest("GET", fmt.Sprintf("%s?pull_request=%d", stackAPIPath(owner, name), number), nil)
	if err != nil {
		return nil, err
	}
	var stacks []remoteStack
	resp, err := c.Do(ctx, req, &stacks)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve stack for PR #%d: %w", number, err)
	}
	if len(stacks) == 0 {
		return nil, nil
	}
	s := &forge.Stack{BaseBranch: stacks[0].Base.Ref}
	for _, p := range stacks[0].PullRequests {
		s.PRs = append(s.PRs, forge.StackPR{
			Number:  int64(p.Number),
			HeadSHA: p.Head.Sha,
			Merged:  p.MergedAt != nil && *p.MergedAt != "",
		})
	}
	return s, nil
}

type asyncMergeResult struct {
	Status  string `json:"status"` // pending, merged, enqueued, failed
	Details struct {
		Message string `json:"message"`
		UUID    string `json:"uuid"`
	} `json:"details"`
}

// asyncMergeWait bounds how long MergePR follows a merge: 40 stack members
// took about 90s.
const asyncMergeWait = 2 * time.Minute

// asyncMerge calls a merge-async endpoint. go-github reports 202 as an error.
func asyncMerge(ctx context.Context, c *gh.Client, method, url string, body any) (res asyncMergeResult, resp *gh.Response, err error) {
	req, err := c.NewRequest(method, url, body)
	if err != nil {
		return res, nil, err
	}
	resp, err = c.Do(ctx, req, &res)
	var accepted *gh.AcceptedError
	if errors.As(err, &accepted) {
		err = json.Unmarshal(accepted.Raw, &res)
	}
	return res, resp, err
}

// MergePR uses the async merge API (atomic for stacks). 409 means a merge
// request is already in flight; 404 falls back to the classic endpoint.
// GitHub checks repository rules only after accepting the request, so MergePR
// follows it to return the reason when it fails.
func (f *githubForge) MergePR(ctx context.Context, owner, name string, number int64) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("repos/%s/%s/pulls/%d/merge-async", owner, name, number)
	result, resp, err := asyncMerge(ctx, c, http.MethodPut, url, map[string]string{"merge_action": "default"})
	switch {
	case err == nil:
	case resp != nil && resp.StatusCode == http.StatusConflict:
		return nil
	case resp != nil && resp.StatusCode == http.StatusNotFound:
		_, _, err := c.PullRequests.Merge(ctx, owner, name, int(number), "", nil)
		return err
	default:
		return fmt.Errorf("async merge PR #%d: %w", number, err)
	}

	uuid := result.Details.UUID
	for start := time.Now(); uuid != "" && result.Status == "pending" && time.Since(start) < asyncMergeWait; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		result, _, err = asyncMerge(ctx, c, http.MethodGet, url+"/"+uuid, nil)
		if err != nil {
			// The merge itself may still succeed; callers watch the PR.
			slog.Warn("read async merge result", "pr", number, "error", err)
			return nil
		}
	}
	if result.Status == "failed" {
		return fmt.Errorf("async merge PR #%d failed: %s", number, result.Details.Message)
	}
	return nil
}

func (f *githubForge) Comment(ctx context.Context, owner, name string, number int64, body string) error {
	c, err := f.app.ClientForRepo(owner, name)
	if err != nil {
		return err
	}
	_, _, err = c.Issues.CreateComment(ctx, owner, name, int(number), &gh.IssueComment{Body: gh.Ptr(body)})
	return err
}
