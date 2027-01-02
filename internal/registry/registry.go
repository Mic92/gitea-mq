// Package registry coordinates the lifecycle of managed repos: adding,
// removing, and looking up repos at runtime. It owns per-repo resources
// (poller goroutines, monitor deps) and provides thread-safe access for
// the webhook handler and web dashboard.
package registry

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mic92/gitea-mq/internal/batch"
	"github.com/Mic92/gitea-mq/internal/forge"
	"github.com/Mic92/gitea-mq/internal/merge"
	"github.com/Mic92/gitea-mq/internal/monitor"
	"github.com/Mic92/gitea-mq/internal/poller"
	"github.com/Mic92/gitea-mq/internal/queue"
	"github.com/Mic92/gitea-mq/internal/webhook"
)

type ManagedRepo struct {
	Ref     forge.RepoRef
	RepoID  int64
	Monitor *webhook.RepoMonitor
	cancel  context.CancelFunc
}

type Deps struct {
	Forges              *forge.Set
	Queue               *queue.Service
	WebhookSecret       string
	ExternalURL         string
	PollInterval        time.Duration
	IdlePollInterval    time.Duration // zero picks a default per forge
	CheckTimeout        time.Duration
	FallbackChecks      []string
	TargetBranches      []string
	MergeLabel          string
	PriorityLabel       string
	LabelPrefix         string
	SuccessTimeout      time.Duration
	SkipQueueIfUpToDate bool
	BatchMax            int
	BatchJoinWindow     time.Duration
	BatchLinear         bool
	BisectMaxSteps      int
}

func (d *Deps) idlePollInterval(caps forge.Capabilities) time.Duration {
	switch {
	case d.IdlePollInterval != 0:
		return d.IdlePollInterval
	case caps.AutoMergeWebhook:
		// Only a safety net for deliveries missed during downtime.
		return 15 * time.Minute
	default:
		return d.PollInterval
	}
}

// RepoRegistry manages the set of active repos. Thread-safe for concurrent
// use by the webhook handler, web dashboard, and discovery loop.
type RepoRegistry struct {
	mu    sync.RWMutex
	repos map[string]*ManagedRepo // keyed by forge.RepoRef.String()

	parentCtx context.Context
	deps      *Deps
}

// New creates a new RepoRegistry. The parentCtx is used as the parent for
// per-repo contexts (cancelling it stops all pollers).
func New(parentCtx context.Context, deps *Deps) *RepoRegistry {
	return &RepoRegistry{
		repos:     make(map[string]*ManagedRepo),
		parentCtx: parentCtx,
		deps:      deps,
	}
}

// Add registers a repo and starts its poller. No-op if already managed.
// Setup (forge auto-setup, DB registration, stale-branch cleanup) runs before
// the repo becomes visible to Lookup/List.
func (r *RepoRegistry) Add(ctx context.Context, ref forge.RepoRef) error {
	key := ref.String()

	r.mu.RLock()
	_, exists := r.repos[key]
	r.mu.RUnlock()

	if exists {
		return nil
	}

	f, err := r.deps.Forges.For(ref)
	if err != nil {
		return err
	}

	r.ensureSetup(ctx, f, ref, false)

	repo, err := r.deps.Queue.GetOrCreateRepo(ctx, string(ref.Forge), ref.Owner, ref.Name)
	if err != nil {
		return err
	}

	pollerCtx, cancel := context.WithCancel(r.parentCtx)
	// Buffer one so a webhook never blocks; coalescing is fine because the
	// poller reconciles full state anyway.
	trigger := make(chan struct{}, 1)
	triggerPoll := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}

	var batchEngine *batch.Engine
	if r.deps.BatchMax != 1 {
		batchEngine = &batch.Engine{
			Forge:          f,
			Queue:          r.deps.Queue,
			Owner:          ref.Owner,
			Repo:           ref.Name,
			RepoID:         repo.ID,
			ExternalURL:    r.deps.ExternalURL,
			BatchMax:       r.deps.BatchMax,
			JoinWindow:     r.deps.BatchJoinWindow,
			Linear:         r.deps.BatchLinear,
			BisectMaxSteps: r.deps.BisectMaxSteps,
			CheckTimeout:   r.deps.CheckTimeout,
			FallbackChecks: r.deps.FallbackChecks,
			MergeLabel:     r.deps.MergeLabel,
			SkipIfUpToDate: r.deps.SkipQueueIfUpToDate,
			Advance:        triggerPoll,
		}
	}

	var spare []string
	if batchEngine != nil {
		spare, _ = batchEngine.LiveBranchNames(ctx)
	}
	if err := merge.CleanupStaleBranches(ctx, f, r.deps.Queue, ref.Owner, ref.Name, repo.ID, spare); err != nil {
		slog.Warn("stale branch cleanup failed", "repo", key, "error", err)
	}
	if batchEngine != nil {
		if err := batchEngine.ReconcileLive(ctx); err != nil {
			slog.Warn("batch reconcile failed", "repo", key, "error", err)
		}
	}

	monDeps := &monitor.Deps{
		Forge:          f,
		Queue:          r.deps.Queue,
		Owner:          ref.Owner,
		Repo:           ref.Name,
		RepoID:         repo.ID,
		ExternalURL:    r.deps.ExternalURL,
		CheckTimeout:   r.deps.CheckTimeout,
		FallbackChecks: r.deps.FallbackChecks,
		MergeLabel:     r.deps.MergeLabel,
	}
	if batchEngine != nil {
		monDeps.Batch = batchEngine
	}

	managed := &ManagedRepo{
		Ref:    ref,
		RepoID: repo.ID,
		Monitor: &webhook.RepoMonitor{
			Deps:        monDeps,
			TriggerPoll: triggerPoll,
		},
		cancel: cancel,
	}

	caps := f.Capabilities()
	pollerDeps := &poller.Deps{
		Forge:               f,
		Queue:               r.deps.Queue,
		RepoID:              repo.ID,
		Owner:               ref.Owner,
		Repo:                ref.Name,
		Trigger:             trigger,
		ExternalURL:         r.deps.ExternalURL,
		FallbackChecks:      r.deps.FallbackChecks,
		MergeLabel:          r.deps.MergeLabel,
		TargetBranches:      r.deps.TargetBranches,
		PriorityLabel:       r.deps.PriorityLabel,
		LabelPrefix:         r.deps.LabelPrefix,
		SuccessTimeout:      r.deps.SuccessTimeout,
		CheckTimeout:        r.deps.CheckTimeout,
		SkipQueueIfUpToDate: r.deps.SkipQueueIfUpToDate,
		Batch:               batchEngine,
		IdleGating:          caps.StatusWebhook,
	}
	go poller.Run(pollerCtx, pollerDeps, r.deps.PollInterval, r.deps.idlePollInterval(caps))

	r.mu.Lock()
	if _, exists := r.repos[key]; !exists {
		r.repos[key] = managed
	} else {
		// Another Add won the race; drop our duplicate poller.
		cancel()
	}
	r.mu.Unlock()

	return nil
}

func (r *RepoRegistry) ensureSetup(ctx context.Context, f forge.Forge, ref forge.RepoRef, rerun bool) {
	if err := f.EnsureRepoSetup(ctx, ref.Owner, ref.Name, forge.SetupConfig{
		ExternalURL:   r.deps.ExternalURL,
		WebhookSecret: r.deps.WebhookSecret,
		Rerun:         rerun,
	}); err != nil {
		slog.Warn("auto-setup failed", "repo", ref.String(), "error", err)
	}
}

// RerunSetup repeats the setup of managed Gitea repos, because Gitea does not
// report new branch protection rules or a deleted webhook. GitHub repos are
// skipped: new rules there do not lift the gitea-mq ruleset, and their setup
// writes on every call.
func (r *RepoRegistry) RerunSetup(ctx context.Context) {
	// The discovery loop waits for all repos together.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	var wg sync.WaitGroup
	slots := make(chan struct{}, 16) // Gitea gets slower with more at once.
	for _, ref := range r.List() {
		f, err := r.deps.Forges.For(ref)
		if err != nil || ref.Forge != forge.KindGitea {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			r.ensureSetup(ctx, f, ref, true)
		})
	}
	wg.Wait()
}

// Remove stops a repo's poller, cleans up merge branches and DB entries,
// and removes the repo from the registry. No-op if the repo is not managed.
func (r *RepoRegistry) Remove(ref forge.RepoRef) {
	key := ref.String()

	r.mu.Lock()
	managed, exists := r.repos[key]
	if exists {
		delete(r.repos, key)
	}
	r.mu.Unlock()

	if !exists {
		return
	}

	managed.cancel()

	f, err := r.deps.Forges.For(ref)
	if err != nil {
		slog.Warn("no forge for repo on removal", "repo", key, "error", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	entries, err := r.deps.Queue.ListActiveEntries(ctx, managed.RepoID)
	if err != nil {
		slog.Warn("failed to list entries for cleanup", "repo", key, "error", err)
	} else {
		for _, entry := range entries {
			merge.CleanupMergeBranch(ctx, f, ref.Owner, ref.Name, &entry)
		}
	}

	if err := r.deps.Queue.CancelLiveBatches(ctx, managed.RepoID); err != nil {
		slog.Warn("failed to cancel batches on removal", "repo", key, "error", err)
	}
	if err := r.deps.Queue.DequeueAll(ctx, managed.RepoID); err != nil {
		slog.Warn("failed to dequeue entries on removal", "repo", key, "error", err)
	} else {
		for _, entry := range entries {
			merge.SkipPendingMirroredChecks(ctx, f, ref.Owner, ref.Name, entry.PrHeadSha)
		}
	}

	slog.Info("removed repo from registry", "repo", key)
}

// Lookup returns the ManagedRepo for a given "<forge>:<owner>/<name>" key.
func (r *RepoRegistry) Lookup(key string) (*ManagedRepo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	m, ok := r.repos[key]
	return m, ok
}

// LookupMonitor implements webhook.RepoLookup.
func (r *RepoRegistry) LookupMonitor(key string) (*webhook.RepoMonitor, bool) {
	m, ok := r.Lookup(key)
	if !ok {
		return nil, false
	}
	return m.Monitor, true
}

// List returns a snapshot of all currently managed repo refs.
func (r *RepoRegistry) List() []forge.RepoRef {
	r.mu.RLock()
	defer r.mu.RUnlock()

	refs := make([]forge.RepoRef, 0, len(r.repos))
	for _, m := range r.repos {
		refs = append(refs, m.Ref)
	}
	slices.SortFunc(refs, func(a, b forge.RepoRef) int {
		return strings.Compare(a.String(), b.String())
	})
	return refs
}

func (r *RepoRegistry) Contains(key string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, ok := r.repos[key]
	return ok
}

func (r *RepoRegistry) Keys() map[string]struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()

	keys := make(map[string]struct{}, len(r.repos))
	for k := range r.repos {
		keys[k] = struct{}{}
	}
	return keys
}
