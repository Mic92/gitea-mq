// Package queue implements merge queue operations on top of the PostgreSQL store.
// All state lives in the database — there is no in-memory copy.
// Multi-step operations use transactions to prevent races.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Mic92/gitea-mq/internal/store/pg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EnqueueResult describes what happened when enqueueing a PR.
type EnqueueResult struct {
	Position int64 // 1-based position in queue
	IsNew    bool
	Entry    pg.QueueEntry
}

// Service provides merge queue operations backed by the database.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates a new queue service.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// queries returns a non-transactional Queries handle for single-statement operations.
func (s *Service) queries() *pg.Queries {
	return pg.New(s.pool)
}

// withTx uses READ COMMITTED with explicit row locks: SERIALIZABLE tracks
// reads per table on these small tables and aborted unrelated writers.
func (s *Service) withTx(ctx context.Context, fn func(q *pg.Queries) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if err := fn(pg.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Enqueue adds a PR to its repo+branch queue, ahead of normal PRs if priority.
// If the PR is already queued, it is a no-op and returns the existing entry.
func (s *Service) Enqueue(ctx context.Context, repoID, prNumber int64, prHeadSHA, targetBranch string, priority bool, author, title string) (*EnqueueResult, error) {
	q := s.queries()
	var (
		entry pg.QueueEntry
		isNew bool
		err   error
	)
	// Retry if the conflicting row is dequeued before the lookup.
	for range 3 {
		entry, err = q.EnqueuePR(ctx, pg.EnqueuePRParams{
			RepoID:       repoID,
			PrNumber:     prNumber,
			PrHeadSha:    prHeadSHA,
			TargetBranch: targetBranch,
			Priority:     priority,
			PrAuthor:     author,
			PrTitle:      title,
		})
		isNew = err == nil
		if errors.Is(err, pgx.ErrNoRows) {
			entry, err = q.GetQueueEntry(ctx, pg.GetQueueEntryParams{RepoID: repoID, PrNumber: prNumber})
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("enqueue PR #%d: %w", prNumber, err)
	}

	pos, err := s.Position(ctx, repoID, entry.TargetBranch, prNumber)
	if err != nil {
		return nil, fmt.Errorf("count position for PR #%d: %w", prNumber, err)
	}

	if isNew {
		slog.Info("enqueued PR", "pr", prNumber, "position", pos)
	} else {
		slog.Debug("PR already in queue", "pr", prNumber, "position", pos)
	}
	return &EnqueueResult{Position: pos, IsNew: isNew, Entry: entry}, nil
}

// Dequeue removes a PR from the queue; a missing PR is not an error.
func (s *Service) Dequeue(ctx context.Context, repoID, prNumber int64) error {
	if err := s.queries().DequeuePR(ctx, pg.DequeuePRParams{RepoID: repoID, PrNumber: prNumber}); err != nil {
		return fmt.Errorf("dequeue PR #%d: %w", prNumber, err)
	}
	slog.Info("dequeued PR", "pr", prNumber)
	return nil
}

// Head returns the head-of-queue entry for a (repo, branch), or nil if empty.
func (s *Service) Head(ctx context.Context, repoID int64, targetBranch string) (*pg.QueueEntry, error) {
	entry, err := s.queries().GetHeadOfQueue(ctx, pg.GetHeadOfQueueParams{
		RepoID:       repoID,
		TargetBranch: targetBranch,
	})
	if err != nil {
		return nil, nil //nolint:nilerr // empty queue is not an error
	}

	return &entry, nil
}

// Position returns the PR's 1-based position in its target branch queue, or 0
// when the PR is not queued.
func (s *Service) Position(ctx context.Context, repoID int64, targetBranch string, prNumber int64) (int64, error) {
	return s.queries().CountQueuePosition(ctx, pg.CountQueuePositionParams{
		RepoID:       repoID,
		TargetBranch: targetBranch,
		PrNumber:     prNumber,
	})
}

// SetPriority re-ranks a still-queued entry; in-flight entries are left alone.
func (s *Service) SetPriority(ctx context.Context, repoID, prNumber int64, priority bool) error {
	return s.queries().SetEntryPriority(ctx, pg.SetEntryPriorityParams{
		RepoID:   repoID,
		PrNumber: prNumber,
		Priority: priority,
	})
}

// UpdateState transitions a queue entry to a new state.
func (s *Service) UpdateState(ctx context.Context, repoID, prNumber int64, state pg.EntryState) error {
	return s.queries().UpdateEntryState(ctx, pg.UpdateEntryStateParams{
		RepoID:   repoID,
		PrNumber: prNumber,
		State:    state,
	})
}

// SetMergeBranch records the merge branch name and SHA for an entry.
func (s *Service) SetMergeBranch(ctx context.Context, repoID, prNumber int64, branchName, branchSHA string) error {
	return s.queries().UpdateEntryMergeBranch(ctx, pg.UpdateEntryMergeBranchParams{
		RepoID:          repoID,
		PrNumber:        prNumber,
		MergeBranchName: pgtype.Text{String: branchName, Valid: true},
		MergeBranchSha:  pgtype.Text{String: branchSHA, Valid: true},
	})
}

// SetError records an error message on an entry.
func (s *Service) SetError(ctx context.Context, repoID, prNumber int64, msg string) error {
	return s.queries().UpdateEntryError(ctx, pg.UpdateEntryErrorParams{
		RepoID:       repoID,
		PrNumber:     prNumber,
		ErrorMessage: pgtype.Text{String: msg, Valid: true},
	})
}

// GetEntry returns a queue entry by repo and PR number, or nil if not found.
func (s *Service) GetEntry(ctx context.Context, repoID, prNumber int64) (*pg.QueueEntry, error) {
	entry, err := s.queries().GetQueueEntry(ctx, pg.GetQueueEntryParams{
		RepoID:   repoID,
		PrNumber: prNumber,
	})
	if err != nil {
		return nil, nil //nolint:nilerr // not-found is not an error
	}

	return &entry, nil
}

// SaveCheckStatus records or updates a check status for an entry.
func (s *Service) SaveCheckStatus(ctx context.Context, entryID int64, checkContext string, state pg.CheckState, targetURL string) error {
	return s.queries().SaveCheckStatus(ctx, pg.SaveCheckStatusParams{
		QueueEntryID: entryID,
		Context:      checkContext,
		State:        state,
		TargetUrl:    targetURL,
	})
}

// GetCheckStatuses returns all check statuses for a queue entry.
func (s *Service) GetCheckStatuses(ctx context.Context, entryID int64) ([]pg.CheckStatus, error) {
	return s.queries().GetCheckStatuses(ctx, entryID)
}

// ListActiveEntries returns all entries for a repo in queue order.
func (s *Service) ListActiveEntries(ctx context.Context, repoID int64) ([]pg.QueueEntry, error) {
	return s.queries().ListActiveEntriesByRepo(ctx, repoID)
}

// GetOrCreateRepo ensures a repo row exists and returns it.
func (s *Service) GetOrCreateRepo(ctx context.Context, forge, owner, name string) (pg.Repo, error) {
	return s.queries().GetOrCreateRepo(ctx, pg.GetOrCreateRepoParams{
		Forge: forge,
		Owner: owner,
		Name:  name,
	})
}

// DequeueAll removes all queue entries for a repo. Used when a repo is
// removed from the registry to avoid leaving orphaned entries in the DB.
func (s *Service) DequeueAll(ctx context.Context, repoID int64) error {
	return s.queries().DequeueAllByRepo(ctx, repoID)
}

// EntryStats returns entry counts and oldest enqueue time per repo and state.
func (s *Service) EntryStats(ctx context.Context) ([]pg.QueueEntryStatsRow, error) {
	return s.queries().QueueEntryStats(ctx)
}

// LiveBatchStats returns live (forming/testing) batch counts per repo and state.
func (s *Service) LiveBatchStats(ctx context.Context) ([]pg.LiveBatchStatsRow, error) {
	return s.queries().LiveBatchStats(ctx)
}
