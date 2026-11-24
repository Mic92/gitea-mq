// Package web provides the server-rendered HTML dashboard for gitea-mq.
// No JavaScript frameworks — pages are functional with JS disabled, using
// <meta http-equiv="refresh"> for auto-refresh.
package web

import (
	"embed"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/monitor"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

//go:embed templates/*.html templates/*.css
var templateFS embed.FS

// funcMap provides template helper functions.
var funcMap = template.FuncMap{
	"inc": func(i int) int { return i + 1 },
	"relativeTime": func(t time.Time) string {
		return RelativeTime(t, time.Now())
	},
	"checkIcon": func(state pg.CheckState) string {
		switch state {
		case pg.CheckStateSuccess:
			return "✅"
		case pg.CheckStateFailure, pg.CheckStateError:
			return "❌"
		default:
			return "⏳"
		}
	},
	"forgeName": func(k forge.Kind) string {
		switch k {
		case forge.KindGithub:
			return "GitHub"
		default:
			return "Gitea"
		}
	},
}

var templates = template.Must(
	template.New("").Funcs(funcMap).ParseFS(templateFS, "templates/*.html"),
)

// RelativeTime returns a human-readable relative duration between t and now,
// e.g. "3 minutes ago" for the past or "in 3 minutes" for the future.
// Exported so it can be unit-tested.
func RelativeTime(t, now time.Time) string {
	future := t.After(now)
	d := now.Sub(t)
	if d < 0 {
		d = -d
	}

	format := func(mag string) string {
		if future {
			return "in " + mag
		}
		return mag + " ago"
	}

	switch {
	case d < 5*time.Second:
		return "just now"
	case d < time.Minute:
		return format(pluralize(int(d.Seconds()), "second"))
	case d < time.Hour:
		return format(pluralize(int(d.Minutes()), "minute"))
	case d < 24*time.Hour:
		return format(pluralize(int(d.Hours()), "hour"))
	case d < 30*24*time.Hour:
		return format(pluralize(int(d.Hours()/24), "day"))
	case d < 365*24*time.Hour:
		return format(pluralize(int(d.Hours()/(24*30)), "month"))
	default:
		return format(pluralize(int(d.Hours()/(24*365)), "year"))
	}
}

func pluralize(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

// RepoOverview holds the data for one repo in the overview page.
type RepoOverview struct {
	Forge     forge.Kind
	Owner     string
	Name      string
	QueueSize int
}

// OverviewData is the template data for the overview page.
type OverviewData struct {
	BasePath        string
	Repos           []RepoOverview
	RefreshInterval int // seconds
}

// RepoDetailEntry holds one queue entry for the repo detail page.
type RepoDetailEntry struct {
	PrNumber     int64
	Author       string
	Title        string
	TargetBranch string
	State        string
	BatchBucket  string // current/pending/landed when in a live batch
	Priority     bool
}

// RepoDetailBatch surfaces a live batch on the repo detail page.
type RepoDetailBatch struct {
	ID           int64
	TargetBranch string
	BranchName   string
	BranchURL    string
	Builds       int32
	Current      int
	Members      int
}

// RepoDetailData is the template data for the repo detail page.
type RepoDetailData struct {
	Forge           forge.Kind
	BasePath        string
	Owner           string
	Name            string
	RepoURL         string // link to the repo on the forge
	Entries         []RepoDetailEntry
	Batches         []RepoDetailBatch
	RefreshInterval int // seconds
}

// PRDetailData is the template data for the PR detail page.
type PRDetailData struct {
	Forge           forge.Kind
	BasePath        string
	Owner           string
	Name            string
	PrNumber        int64
	Title           string
	Author          string
	State           string
	Position        int
	Priority        bool
	EnqueuedAt      time.Time
	CheckStatuses   []pg.CheckStatus
	InQueue         bool
	PRURL           string
	MergeBranchURL  string
	BatchID         int64
	BatchBucket     string
	BatchPRs        []int64
	RefreshInterval int // seconds
}

// RepoLister abstracts how the dashboard gets the current managed repo set.
// Implementations include the RepoRegistry (dynamic) and static lists (tests).
type RepoLister interface {
	List() []forge.RepoRef
	Contains(key string) bool
}

// Deps holds the dependencies the web handlers need.
type Deps struct {
	Queue           *queue.Service
	Repos           RepoLister
	Forges          *forge.Set
	FallbackChecks  []string // from GITEA_MQ_REQUIRED_CHECKS
	RefreshInterval int      // seconds
	BasePath        string
}

// NewMux creates an http.ServeMux with the dashboard routes registered.
func NewMux(deps *Deps) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/static/style.css", staticCSSHandler)
	mux.HandleFunc("/{$}", overviewHandler(deps))
	repo := repoHandler(deps)
	mux.HandleFunc("/repo/{forge}/{owner}/{name}", repo)
	mux.HandleFunc("/repo/{forge}/{owner}/{name}/pr/{number}", repo)
	// Legacy paths without {forge} resolve as gitea so existing MQStatus
	// target_urls and bookmarks keep working.
	mux.HandleFunc("/repo/{owner}/{name}", repo)
	mux.HandleFunc("/repo/{owner}/{name}/pr/{number}", repo)
	return mux
}

// staticCSSHandler serves the shared stylesheet from the embedded FS.
func staticCSSHandler(w http.ResponseWriter, _ *http.Request) {
	data, err := templateFS.ReadFile("templates/style.css")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(data)
}

// overviewHandler serves the overview page at GET /.
func overviewHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		data := OverviewData{
			BasePath:        deps.BasePath,
			RefreshInterval: deps.RefreshInterval,
		}

		for _, ref := range deps.Repos.List() {
			overview := RepoOverview{Forge: ref.Forge, Owner: ref.Owner, Name: ref.Name}

			repo, err := deps.Queue.GetOrCreateRepo(ctx, string(ref.Forge), ref.Owner, ref.Name)
			if err != nil {
				slog.Error("failed to get repo", "repo", ref, "error", err)
				data.Repos = append(data.Repos, overview)
				continue
			}

			entries, err := deps.Queue.ListActiveEntries(ctx, repo.ID)
			if err != nil {
				slog.Error("failed to list active entries", "repo", ref, "error", err)
				data.Repos = append(data.Repos, overview)
				continue
			}

			overview.QueueSize = len(entries)
			data.Repos = append(data.Repos, overview)
		}

		renderHTML(w, "overview.html", data)
	}
}

// forgeFor resolves the forge for ref, returning nil when no forge set is
// configured or the ref's forge is unknown.
func forgeFor(deps *Deps, ref forge.RepoRef) forge.Forge {
	if deps.Forges == nil {
		return nil
	}
	f, _ := deps.Forges.For(ref)
	return f
}

// serverError logs err with the given message/args and replies 500.
func serverError(w http.ResponseWriter, msg string, err error, args ...any) {
	slog.Error(msg, append(args, "error", err)...)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// renderHTML executes the named template with data, replying 500 on failure.
func renderHTML(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.ExecuteTemplate(w, name, data); err != nil {
		serverError(w, "failed to render "+name, err)
	}
}

// repoHandler serves repo and PR detail pages:
//   - GET /repo/{forge}/{owner}/{name} — repo queue listing
//   - GET /repo/{forge}/{owner}/{name}/pr/{number} — PR detail
//
// When the {forge} path value is absent (legacy routes) the forge defaults to
// gitea.
func repoHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		kind := forge.KindGitea
		if k := r.PathValue("forge"); k != "" {
			kind = forge.Kind(k)
			if !kind.Valid() {
				http.NotFound(w, r)
				return
			}
		}

		ref := forge.RepoRef{Forge: kind, Owner: r.PathValue("owner"), Name: r.PathValue("name")}
		if !deps.Repos.Contains(ref.String()) {
			http.NotFound(w, r)
			return
		}

		if prNumberStr := r.PathValue("number"); prNumberStr != "" {
			servePRDetail(w, r, deps, ref, prNumberStr)
		} else {
			serveRepoDetail(w, r, deps, ref)
		}
	}
}

// serveRepoDetail renders the repo queue listing page.
func serveRepoDetail(w http.ResponseWriter, r *http.Request, deps *Deps, ref forge.RepoRef) {
	owner, name := ref.Owner, ref.Name
	ctx := r.Context()
	repo, err := deps.Queue.GetOrCreateRepo(ctx, string(ref.Forge), owner, name)
	if err != nil {
		serverError(w, "failed to get repo", err, "owner", owner, "name", name)
		return
	}

	entries, err := deps.Queue.ListActiveEntries(ctx, repo.ID)
	if err != nil {
		serverError(w, "failed to list active entries", err, "owner", owner, "name", name)
		return
	}

	data := RepoDetailData{
		Forge:           ref.Forge,
		BasePath:        deps.BasePath,
		Owner:           owner,
		Name:            name,
		RefreshInterval: deps.RefreshInterval,
	}
	f := forgeFor(deps, ref)
	if f != nil {
		data.RepoURL = f.RepoHTMLURL(owner, name)
	}

	batches, err := deps.Queue.ListLiveBatches(ctx, repo.ID)
	if err != nil {
		slog.Warn("list live batches", "error", err)
	}
	byID := make(map[int64]*pg.Batch, len(batches))
	for i := range batches {
		b := &batches[i]
		byID[b.ID] = b
		rb := RepoDetailBatch{
			ID:           b.ID,
			TargetBranch: b.TargetBranch,
			BranchName:   b.BranchName.String,
			Builds:       b.Builds,
			Current:      len(b.CurrentIds),
			Members:      len(b.MemberIds),
		}
		if f != nil && rb.BranchName != "" {
			rb.BranchURL = f.BranchHTMLURL(owner, name, rb.BranchName)
		}
		data.Batches = append(data.Batches, rb)
	}

	for _, e := range entries {
		de := RepoDetailEntry{
			PrNumber:     e.PrNumber,
			Author:       e.PrAuthor,
			Title:        e.PrTitle,
			TargetBranch: e.TargetBranch,
			State:        string(e.State),
			Priority:     e.Priority,
		}
		if e.ActiveBatchID.Valid {
			if b := byID[e.ActiveBatchID.Int64]; b != nil {
				de.BatchBucket = string(batch.Bucket(b, e.ID))
			}
		}
		data.Entries = append(data.Entries, de)
	}

	renderHTML(w, "repo.html", data)
}

// servePRDetail renders the PR detail page.
func servePRDetail(w http.ResponseWriter, r *http.Request, deps *Deps, ref forge.RepoRef, prNumberStr string) {
	owner, name := ref.Owner, ref.Name
	prNumber, err := strconv.ParseInt(prNumberStr, 10, 64)
	if err != nil || prNumber <= 0 {
		http.NotFound(w, r)
		return
	}

	ctx := r.Context()
	repo, err := deps.Queue.GetOrCreateRepo(ctx, string(ref.Forge), owner, name)
	if err != nil {
		serverError(w, "failed to get repo", err, "owner", owner, "name", name)
		return
	}

	entry, err := deps.Queue.GetEntry(ctx, repo.ID, prNumber)
	if err != nil {
		serverError(w, "failed to get entry", err, "pr", prNumber)
		return
	}

	data := PRDetailData{
		Forge:           ref.Forge,
		BasePath:        deps.BasePath,
		Owner:           owner,
		Name:            name,
		PrNumber:        prNumber,
		Title:           "—",
		Author:          "—",
		RefreshInterval: deps.RefreshInterval,
	}

	if entry == nil {
		// PR not in queue — render friendly page.
		data.InQueue = false
		renderHTML(w, "pr.html", data)
		return
	}

	data.InQueue = true
	data.State = string(entry.State)
	data.Priority = entry.Priority
	if entry.EnqueuedAt.Valid {
		data.EnqueuedAt = entry.EnqueuedAt.Time.UTC()
	}

	pos, err := deps.Queue.Position(ctx, repo.ID, entry.TargetBranch, prNumber)
	if err != nil {
		slog.Error("failed to compute queue position", "pr", prNumber, "error", err)
	}
	data.Position = int(pos)

	// Fetch PR title/author from the forge (graceful degradation).
	f := forgeFor(deps, ref)
	if f != nil {
		pr, err := f.GetPR(ctx, owner, name, prNumber)
		if err != nil {
			slog.Warn("failed to fetch PR from forge", "pr", prNumber, "error", err)
		} else {
			data.Title = pr.Title
			data.PRURL = pr.HTMLURL
			if pr.AuthorLogin != "" {
				data.Author = pr.AuthorLogin
			}
			if entry.MergeBranchName.Valid && entry.MergeBranchName.String != "" {
				data.MergeBranchURL = f.BranchHTMLURL(owner, name, entry.MergeBranchName.String)
			}
		}
	}

	if entry.ActiveBatchID.Valid {
		if b, _ := deps.Queue.GetBatch(ctx, entry.ActiveBatchID.Int64); b != nil {
			data.BatchID = b.ID
			data.BatchBucket = string(batch.Bucket(b, entry.ID))
			members, _ := deps.Queue.GetEntriesByIDs(ctx, b.MemberIds)
			for _, m := range members {
				if m.PrNumber != prNumber {
					data.BatchPRs = append(data.BatchPRs, m.PrNumber)
				}
			}
			if f != nil && b.BranchName.Valid {
				data.MergeBranchURL = f.BranchHTMLURL(owner, name, b.BranchName.String)
			}
		}
	}

	// Fetch check statuses if head-of-queue in testing state.
	// Resolve required checks so unreported ones appear as pending.
	if data.Position == 1 && entry.State == pg.EntryStateTesting {
		recorded, err := deps.Queue.GetCheckStatuses(ctx, entry.ID)
		if err != nil {
			slog.Error("failed to get check statuses", "pr", prNumber, "error", err)
		}

		var required []string
		if f != nil {
			required, err = monitor.ResolveRequiredChecks(ctx, f, owner, name, entry.TargetBranch, deps.FallbackChecks)
			if err != nil {
				slog.Warn("failed to resolve required checks", "pr", prNumber, "error", err)
			}
		}

		data.CheckStatuses = mergeCheckStatuses(recorded, required)
	}

	renderHTML(w, "pr.html", data)
}

// mergeCheckStatuses combines recorded check statuses with the required checks
// list. Any required check that hasn't reported yet appears as pending.
// If required is empty (meaning "any single success"), only recorded statuses
// are returned.
func mergeCheckStatuses(recorded []pg.CheckStatus, required []string) []pg.CheckStatus {
	if len(required) == 0 {
		return recorded
	}

	result := make([]pg.CheckStatus, 0, len(required))
	// Add required checks in order, using recorded state or pending.
	recordedMap := make(map[string]pg.CheckStatus, len(recorded))
	for _, s := range recorded {
		recordedMap[s.Context] = s
	}
	for _, ctx := range required {
		if s, ok := recordedMap[ctx]; ok {
			result = append(result, s)
		} else {
			result = append(result, pg.CheckStatus{Context: ctx, State: pg.CheckStatePending})
		}
	}
	// Append any recorded checks not in the required list (unexpected extras).
	for _, s := range recorded {
		found := false
		for _, req := range required {
			if s.Context == req {
				found = true
				break
			}
		}
		if !found {
			result = append(result, s)
		}
	}
	return result
}
