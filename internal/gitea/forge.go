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

	// autoMerge caches the timeline lookup, prKey → autoMergeEntry.
	autoMerge sync.Map
}

// updatedAtSettle must exceed the one-second resolution of updated_at.
const updatedAtSettle = 2 * time.Second

type prKey struct {
	owner, name string
	index       int64
}

type autoMergeEntry struct {
	updatedAt time.Time
	firstSeen time.Time // local clock, so skew to the forge does not matter
	settled   bool
	enabled   bool
}

// autoMergeFor skips the timeline request while updated_at is unchanged:
// scheduling and cancelling auto-merge both bump it. Another event may still
// land in the same second, so a result is only reused if it was read after
// that second had passed.
func (f *giteaForge) autoMergeFor(ctx context.Context, owner, name string, pr *PR) (bool, error) {
	key := prKey{owner, name, pr.Index}
	now := time.Now()
	entry := autoMergeEntry{updatedAt: pr.UpdatedAt, firstSeen: now}
	if v, ok := f.autoMerge.Load(key); ok {
		if e := v.(autoMergeEntry); e.updatedAt.Equal(pr.UpdatedAt) {
			if e.settled {
				return e.enabled, nil
			}
			entry.firstSeen = e.firstSeen
		}
	}
	timeline, err := f.client.GetPRTimeline(ctx, owner, name, pr.Index)
	if err != nil {
		return false, err
	}
	entry.enabled = HasAutomergeScheduled(timeline)
	entry.settled = !pr.UpdatedAt.IsZero() && now.Sub(entry.firstSeen) >= updatedAtSettle
	f.autoMerge.Store(key, entry)
	return entry.enabled, nil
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
	_ forge.Forge         = (*giteaForge)(nil)
	_ forge.MergeStacker  = (*giteaForge)(nil)
	_ forge.LinearBuilder = (*giteaForge)(nil)
	_ forge.RefKeeper     = (*giteaForge)(nil)
)

// BuildLinear builds a linear batch branch in one clone.
func (f *giteaForge) BuildLinear(ctx context.Context, owner, repo, base string, picks []forge.Pick, branch string) (string, []forge.MergeStep, error) {
	return f.client.BuildLinear(ctx, owner, repo, base, picks, branch)
}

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
// PR whose updated_at changed recently (cached otherwise).
func (f *giteaForge) ListOpenPRs(ctx context.Context, owner, name string) ([]forge.PR, error) {
	prs, err := f.client.ListOpenPRs(ctx, owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]forge.PR, 0, len(prs))
	open := make(map[int64]bool, len(prs))
	for i := range prs {
		open[prs[i].Index] = true
		autoMerge, err := f.autoMergeFor(ctx, owner, name, &prs[i])
		if err != nil {
			return nil, fmt.Errorf("get timeline for PR #%d: %w", prs[i].Index, err)
		}
		out = append(out, toForgePR(&prs[i], autoMerge))
	}
	f.autoMerge.Range(func(k, _ any) bool {
		if key := k.(prKey); key.owner == owner && key.name == name && !open[key.index] {
			f.autoMerge.Delete(key)
		}
		return true
	})
	return out, nil
}

func (f *giteaForge) GetPR(ctx context.Context, owner, name string, number int64) (*forge.PR, error) {
	pr, err := f.client.GetPR(ctx, owner, name, number)
	if err != nil {
		if IsNotFound(err) {
			return nil, fmt.Errorf("%w: %w", forge.ErrNotFound, err)
		}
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

func (f *giteaForge) SetRef(ctx context.Context, owner, name, ref, sha string) error {
	return f.client.SetRef(ctx, owner, name, ref, sha)
}

func (f *giteaForge) DeleteRef(ctx context.Context, owner, name, ref string) error {
	return f.client.DeleteRef(ctx, owner, name, ref)
}

func (f *giteaForge) ListRefs(ctx context.Context, owner, name, prefix string) (map[string]string, error) {
	return f.client.ListRefs(ctx, owner, name, prefix)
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

func (f *giteaForge) MergeHold(ctx context.Context, owner, name string, number int64, base string) (string, error) {
	deps, err := f.openDependencies(ctx, owner, name, number)
	if err != nil {
		return "", fmt.Errorf("list dependencies: %w", err)
	}
	if len(deps) > 0 {
		return "Blocked by open dependency " + strings.Join(deps, ", "), nil
	}
	return f.reviewHold(ctx, owner, name, number, base)
}

// reviewHold mirrors the review part of Gitea's merge check
// (CheckPullBranchProtections): official, non-dismissed reviews count, stale
// approvals only when the rule keeps them. Reviews are not fetched when the
// branch's rule has no review requirement.
func (f *giteaForge) reviewHold(ctx context.Context, owner, name string, number int64, base string) (string, error) {
	bp, err := f.client.GetBranchProtection(ctx, owner, name, base)
	if err != nil || bp == nil {
		return "", err
	}
	if bp.RequiredApprovals <= 0 && !bp.BlockOnRejectedReviews && !bp.BlockOnOfficialReviewRequests {
		return "", nil
	}
	reviews, err := f.client.ListPRReviews(ctx, owner, name, number)
	if err != nil {
		return "", err
	}
	var approvals int64
	var rejected, requested bool
	for _, r := range reviews {
		if !r.Official || r.Dismissed {
			continue
		}
		switch r.State {
		case "APPROVED":
			if !bp.IgnoreStaleApprovals || !r.Stale {
				approvals++
			}
		case "REQUEST_CHANGES":
			rejected = true
		case "REQUEST_REVIEW":
			requested = true
		}
	}
	switch {
	case bp.BlockOnRejectedReviews && rejected:
		return "Changes requested", nil
	case bp.BlockOnOfficialReviewRequests && requested:
		return "Waiting for requested reviews", nil
	case approvals < bp.RequiredApprovals:
		return fmt.Sprintf("Waiting for approvals (%d/%d)", approvals, bp.RequiredApprovals), nil
	}
	return "", nil
}

// openDependencies returns refs to the PR's open dependencies: "#N" in its own
// repository, "owner/name#N" elsewhere. 404 means the repository has
// dependencies disabled, i.e. none.
func (f *giteaForge) openDependencies(ctx context.Context, owner, name string, number int64) ([]string, error) {
	issues, err := f.client.ListIssueDependencies(ctx, owner, name, number)
	if err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var refs []string
	for _, is := range issues {
		if is.State != "open" {
			continue
		}
		ref := fmt.Sprintf("#%d", is.Index)
		if is.Repository != nil && !strings.EqualFold(is.Repository.FullName, owner+"/"+name) {
			ref = is.Repository.FullName + ref
		}
		refs = append(refs, ref)
	}
	return refs, nil
}
