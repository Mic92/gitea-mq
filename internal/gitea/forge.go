package gitea

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mic92/gitea-mq/internal/forge"
)

// giteaForge owns the Gitea-specific transforms (timeline → AutoMergeEnabled,
// MergeConflictError → conflict bool, self-status filtering) so the rest of
// the system stays forge-agnostic.
type giteaForge struct {
	client  Client
	baseURL string

	capsOnce sync.Once
	caps     forge.Capabilities

	labels sync.Map

	// autoMerge caches the timeline-derived auto-merge flag per PR, keyed by
	// "owner/repo#index". An entry is valid while the PR's updated_at is
	// unchanged: Gitea bumps it on every timeline event (comment, label,
	// scheduled/cancelled merge), so unchanged PRs cost no timeline request.
	autoMerge sync.Map
}

type autoMergeEntry struct {
	updatedAt time.Time
	enabled   bool
}

// autoMergeFor returns whether auto-merge is scheduled on pr, fetching the
// timeline only when the PR changed since the last lookup.
func (f *giteaForge) autoMergeFor(ctx context.Context, owner, name string, pr *PR) (bool, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, name, pr.Index)
	cacheable := !pr.UpdatedAt.IsZero()
	if cacheable {
		if v, ok := f.autoMerge.Load(key); ok {
			if e := v.(autoMergeEntry); e.updatedAt.Equal(pr.UpdatedAt) {
				return e.enabled, nil
			}
		}
	}
	timeline, err := f.client.GetPRTimeline(ctx, owner, name, pr.Index)
	if err != nil {
		return false, err
	}
	enabled := HasAutomergeScheduled(timeline)
	if cacheable {
		f.autoMerge.Store(key, autoMergeEntry{updatedAt: pr.UpdatedAt, enabled: enabled})
	}
	return enabled, nil
}

// NewForge wraps a Gitea Client as a forge.Forge. baseURL is the Gitea
// instance root (no trailing /api/v1), used for HTML URL construction.
func NewForge(client Client, baseURL string) forge.Forge {
	return &giteaForge{
		client:  client,
		baseURL: strings.TrimRight(baseURL, "/"),
	}
}

var (
	_ forge.Forge              = (*giteaForge)(nil)
	_ forge.MergeStacker       = (*giteaForge)(nil)
	_ forge.DependencyResolver = (*giteaForge)(nil)
)

// StackMerges builds the batch branch in one clone instead of one per member.
func (f *giteaForge) StackMerges(ctx context.Context, owner, repo, base string, heads []string, branch string) (string, []forge.MergeStep, error) {
	tip, steps, err := f.client.StackMerges(ctx, owner, repo, base, heads, branch)
	if err != nil {
		return "", nil, err
	}
	out := make([]forge.MergeStep, len(steps))
	for i, s := range steps {
		out[i] = forge.MergeStep{Conflict: s.Conflict, Err: s.Err}
	}
	return tip, out, nil
}

func (f *giteaForge) Kind() forge.Kind { return forge.KindGitea }

// Capabilities probes the server once: Forgejo (detected via its dedicated
// API root) never delivers commit-status webhooks; Gitea >= 1.24 does. On
// probe failure it stays at the polling default.
func (f *giteaForge) Capabilities() forge.Capabilities {
	f.capsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		isForgejo, err := f.client.IsForgejo(ctx)
		if err != nil {
			slog.Warn("gitea: forgejo probe failed, assuming no status webhook", "error", err)
			return
		}
		if isForgejo {
			slog.Info("gitea: server capabilities detected", "forgejo", true, "status_webhook", false)
			return
		}
		version, err := f.client.ServerVersion(ctx)
		if err != nil {
			slog.Warn("gitea: server version probe failed, assuming no status webhook", "error", err)
			return
		}
		f.caps.StatusWebhook = supportsStatusWebhook(version)
		slog.Info("gitea: server capabilities detected", "version", version, "status_webhook", f.caps.StatusWebhook)
	})
	return f.caps
}

func (f *giteaForge) RepoHTMLURL(owner, name string) string {
	return f.baseURL + "/" + owner + "/" + name
}

func (f *giteaForge) BranchHTMLURL(owner, name, branch string) string {
	return fmt.Sprintf("%s/%s/%s/src/branch/%s", f.baseURL, owner, name, branch)
}

func toForgePR(pr *PR, autoMerge bool) forge.PR {
	out := forge.PR{
		Number:           pr.Index,
		Title:            pr.Title,
		State:            pr.State,
		Merged:           pr.HasMerged,
		HTMLURL:          pr.HTMLURL,
		AutoMergeEnabled: autoMerge,
		Draft:            pr.Draft,
	}
	if pr.User != nil {
		out.AuthorLogin = pr.User.Login
	}
	if pr.Head != nil {
		out.HeadBranch = pr.Head.Ref
		out.HeadSHA = pr.Head.Sha
	}
	if pr.Base != nil {
		out.BaseBranch = pr.Base.Ref
	}
	for _, l := range pr.Labels {
		if l != nil {
			out.Labels = append(out.Labels, l.Name)
		}
	}
	return out
}

// ListOpenPRs populates AutoMergeEnabled per PR by inspecting timelines so
// the poller can stay forge-agnostic. This costs one extra request per open
// PR whose updated_at changed since the last poll (cached otherwise).
func (f *giteaForge) ListOpenPRs(ctx context.Context, owner, name string) ([]forge.PR, error) {
	prs, err := f.client.ListOpenPRs(ctx, owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]forge.PR, 0, len(prs))
	for i := range prs {
		autoMerge, err := f.autoMergeFor(ctx, owner, name, &prs[i])
		if err != nil {
			return nil, fmt.Errorf("get timeline for PR #%d: %w", prs[i].Index, err)
		}
		out = append(out, toForgePR(&prs[i], autoMerge))
	}
	return out, nil
}

func (f *giteaForge) GetPR(ctx context.Context, owner, name string, number int64) (*forge.PR, error) {
	pr, err := f.client.GetPR(ctx, owner, name, number)
	if err != nil {
		return nil, err
	}
	autoMerge, err := f.autoMergeFor(ctx, owner, name, pr)
	if err != nil {
		return nil, err
	}
	fp := toForgePR(pr, autoMerge)
	return &fp, nil
}

func (f *giteaForge) SetMQStatus(ctx context.Context, owner, name, sha string, st forge.MQStatus) error {
	return f.client.CreateCommitStatus(ctx, owner, name, sha,
		MQStatus(string(st.State), st.Description, st.TargetURL))
}

func (f *giteaForge) MirrorCheck(ctx context.Context, owner, name, sha, checkContext string, c forge.Check) error {
	return f.client.CreateCommitStatus(ctx, owner, name, sha, CommitStatus{
		Context:     checkContext,
		State:       string(c.State),
		Description: c.Description,
		TargetURL:   c.TargetURL,
	})
}

func (f *giteaForge) GetRequiredChecks(ctx context.Context, owner, name, branch string) ([]string, error) {
	bp, err := f.client.GetBranchProtection(ctx, owner, name, branch)
	if err != nil {
		return nil, err
	}
	if bp == nil || !bp.EnableStatusCheck {
		return nil, nil
	}
	// Never report ourselves as a required external check.
	var out []string
	for _, c := range bp.StatusCheckContexts {
		if forge.IsOwnContext(c) {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *giteaForge) GetCheckStates(ctx context.Context, owner, name, sha string) (map[string]forge.Check, error) {
	cs, err := f.client.GetCombinedCommitStatus(ctx, owner, name, sha)
	if err != nil {
		return nil, err
	}
	// gitea-mq/* mirrors are kept on purpose: stale-mirror cleanup needs them.
	out := make(map[string]forge.Check, len(cs.Statuses))
	for _, s := range cs.Statuses {
		if s.Context == forge.MQContext {
			continue
		}
		out[s.Context] = forge.Check{
			State:       forge.ParseCheckState(s.Status),
			Description: s.Description,
			TargetURL:   s.TargetURL,
		}
	}
	return out, nil
}

func (f *giteaForge) CreateMergeBranch(ctx context.Context, owner, name, base, headSHA, branch string) (string, bool, error) {
	res, err := f.client.MergeBranches(ctx, owner, name, base, headSHA, branch)
	if err != nil {
		if IsMergeConflict(err) {
			return "", true, nil
		}
		return "", false, err
	}
	return res.SHA, false, nil
}

func (f *giteaForge) MergeInto(ctx context.Context, owner, name, branch, headSHA string) (string, bool, error) {
	// MergeBranches with base==branchName clones the existing branch,
	// merges headSHA, and pushes back to the same ref.
	res, err := f.client.MergeBranches(ctx, owner, name, branch, headSHA, branch)
	if err != nil {
		if IsMergeConflict(err) {
			return "", true, nil
		}
		return "", false, err
	}
	return res.SHA, false, nil
}

func (f *giteaForge) FastForward(ctx context.Context, owner, name, branch, sha string) error {
	err := f.client.FastForwardRef(ctx, owner, name, branch, sha)
	if err == nil {
		return nil
	}
	var nff *NotFastForwardError
	if errors.As(err, &nff) {
		return forge.ErrNotFastForward
	}
	var pbe *ProtectedBranchError
	if errors.As(err, &pbe) {
		return &forge.PushDeniedError{Branch: branch, Message: pbe.Message}
	}
	return err
}

func (f *giteaForge) ClosePR(ctx context.Context, owner, name string, number int64) error {
	if err := f.client.EditIssueState(ctx, owner, name, number, "closed"); err != nil {
		// Gitea returns 404 for PRs already merged via the pulls endpoint;
		// either way the PR is no longer open.
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

func (f *giteaForge) IsUpToDate(ctx context.Context, owner, name, base, headSHA string) (bool, error) {
	// Gitea's compare only reports commits on the right side; swap so it
	// counts commits on base that head is missing.
	cmp, err := f.client.CompareCommits(ctx, owner, name, headSHA, base)
	if err != nil {
		return false, err
	}
	return cmp.TotalCommits == 0, nil
}

func (f *giteaForge) DeleteBranch(ctx context.Context, owner, name, branch string) error {
	return f.client.DeleteBranch(ctx, owner, name, branch)
}

func (f *giteaForge) ListBranches(ctx context.Context, owner, name string) ([]string, error) {
	bs, err := f.client.ListBranches(ctx, owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.Name
	}
	return out, nil
}

func (f *giteaForge) CancelAutoMerge(ctx context.Context, owner, name string, number int64) error {
	return f.client.CancelAutoMerge(ctx, owner, name, number)
}

func (f *giteaForge) MergePR(ctx context.Context, owner, name string, number int64) error {
	return f.client.MergePR(ctx, owner, name, number)
}

// RemoveLabel resolves the label name to its id (Gitea's delete endpoint is
// id-based).
func (f *giteaForge) RemoveLabel(ctx context.Context, owner, name string, number int64, label string) error {
	pr, err := f.client.GetPR(ctx, owner, name, number)
	if err != nil {
		return err
	}
	for _, l := range pr.Labels {
		if l != nil && strings.EqualFold(l.Name, label) {
			return f.client.RemoveIssueLabel(ctx, owner, name, number, l.ID)
		}
	}
	return nil
}

// The timeline also records labels set at PR creation, by the PR author.
func (f *giteaForge) MergeLabelAdder(ctx context.Context, owner, name string, number int64, label string) (string, bool, error) {
	timeline, err := f.client.GetPRTimeline(ctx, owner, name, number)
	if err != nil {
		return "", false, err
	}
	login := lastLabelAdder(timeline, label)
	if login == "" {
		return "", false, nil
	}
	perm, err := f.client.GetCollaboratorPermission(ctx, owner, name, login)
	if err != nil {
		return login, false, err
	}
	return login, perm == "write" || perm == "admin" || perm == "owner", nil
}

func lastLabelAdder(timeline []TimelineComment, label string) string {
	for _, c := range slices.Backward(timeline) {
		// Body "1" marks an addition.
		if c.Type == "label" && c.Body == "1" && c.Label != nil && c.User != nil && strings.EqualFold(c.Label.Name, label) {
			return c.User.Login
		}
	}
	return ""
}

func (f *giteaForge) Comment(ctx context.Context, owner, name string, number int64, body string) error {
	return f.client.CreateComment(ctx, owner, name, number, body)
}

func (f *giteaForge) EnsureRepoSetup(ctx context.Context, owner, name string, cfg forge.SetupConfig) error {
	if err := EnsureBranchProtection(ctx, f.client, owner, name); err != nil {
		return err
	}
	if cfg.ExternalURL == "" {
		// No public URL → Gitea has nowhere to deliver webhooks; the
		// reconcile poll covers us.
		return nil
	}
	webhookURL := strings.TrimRight(cfg.ExternalURL, "/") + "/webhook/gitea"
	return EnsureWebhook(ctx, f.client, owner, name, webhookURL, cfg.WebhookSecret)
}

// OpenDependencies returns the PR's open dependencies. 404 means the repository
// has dependencies disabled, i.e. none.
func (f *giteaForge) OpenDependencies(ctx context.Context, owner, name string, number int64) ([]forge.Dependency, error) {
	issues, err := f.client.ListIssueDependencies(ctx, owner, name, number)
	if err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var open []forge.Dependency
	for _, is := range issues {
		if is.State != "open" {
			continue
		}
		d := forge.Dependency{Number: is.Index}
		if is.Repository != nil {
			d.Repo = is.Repository.FullName
		}
		open = append(open, d)
	}
	return open, nil
}
