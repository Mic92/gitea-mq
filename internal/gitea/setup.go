package gitea

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
)

// EnsureBranchProtection makes `gitea-mq` a required status check in every
// branch-protection rule. With no rules present it logs a warning (debug on a
// rerun) and returns nil — gitea-mq can still run, the user just won't get
// gating.
func EnsureBranchProtection(ctx context.Context, client Client, owner, repo string, rerun bool) error {
	bps, err := client.ListBranchProtections(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("list branch protections for %s/%s: %w", owner, repo, err)
	}

	if len(bps) == 0 {
		level := slog.LevelWarn
		if rerun {
			level = slog.LevelDebug
		}
		slog.Log(ctx, level, "no branch protection rules found, gitea-mq requires branch protection with status checks",
			"owner", owner, "repo", repo)
		return nil
	}

	for _, bp := range bps {
		listed := slices.Contains(bp.StatusCheckContexts, "gitea-mq")
		if listed && bp.EnableStatusCheck {
			slog.Debug("gitea-mq already in required checks",
				"owner", owner, "repo", repo, "rule", bp.RuleName)
			continue
		}

		newContexts := slices.Clone(bp.StatusCheckContexts)
		if !listed {
			newContexts = append(newContexts, "gitea-mq")
		}
		enable := true
		opts := EditBranchProtectionOpts{
			EnableStatusCheck:   &enable,
			StatusCheckContexts: newContexts,
		}

		if err := client.EditBranchProtection(ctx, owner, repo, bp.RuleName, opts); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode/100 == 4 {
				slog.Warn("server refused to add gitea-mq to branch protection",
					"owner", owner, "repo", repo, "rule", bp.RuleName, "error", err)
				continue
			}
			return fmt.Errorf("add gitea-mq to branch protection %q in %s/%s: %w",
				bp.RuleName, owner, repo, err)
		}

		slog.Info("made gitea-mq a required status check",
			"owner", owner, "repo", repo, "rule", bp.RuleName)
	}

	return nil
}

// PR events trigger an immediate reconcile instead of waiting for the next poll.
// EnsureWebhook only checks for status and pull_request, so extend it when adding
// events that those do not cover.
var webhookEvents = []string{
	"status",
	"pull_request",
	"pull_request_label",
	"pull_request_sync",
	"pull_request_review_approved",
	"pull_request_review_rejected",
}

// EnsureWebhook creates a webhook pointing at webhookURL, or adds our events to
// an existing one that lacks them. An inactive webhook stays inactive, as
// someone may have turned it off on purpose.
func EnsureWebhook(ctx context.Context, client Client, owner, repo, webhookURL, secret string, statusWebhook bool) error {
	hooks, err := client.ListWebhooks(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("list webhooks for %s/%s: %w", owner, repo, err)
	}

	for _, h := range hooks {
		if h.Config["url"] != webhookURL {
			continue
		}

		// Sending "pull_request" turns on all pull request events, so it stands
		// for them. Servers without status webhooks never report "status".
		if slices.Contains(h.Events, "pull_request") && (!statusWebhook || slices.Contains(h.Events, "status")) {
			slog.Debug("webhook already exists",
				"owner", owner, "repo", repo, "url", webhookURL)
			return nil
		}

		opts := EditWebhookOpts{
			Events:              slices.Concat(h.Events, webhookEvents),
			BranchFilter:        h.BranchFilter,
			AuthorizationHeader: h.AuthorizationHeader,
		}
		if err := client.EditWebhook(ctx, owner, repo, h.ID, opts); err != nil {
			return fmt.Errorf("add events to webhook for %s/%s: %w", owner, repo, err)
		}

		slog.Info("added missing events to webhook", "owner", owner, "repo", repo, "url", webhookURL)
		return nil
	}

	opts := CreateWebhookOpts{
		Type:   "gitea",
		Events: webhookEvents,
		Active: true,
		Config: map[string]string{
			"url":          webhookURL,
			"content_type": "json",
			"secret":       secret,
		},
	}

	if err := client.CreateWebhook(ctx, owner, repo, opts); err != nil {
		return fmt.Errorf("create webhook for %s/%s: %w", owner, repo, err)
	}

	slog.Info("created webhook", "owner", owner, "repo", repo, "url", webhookURL)
	return nil
}
