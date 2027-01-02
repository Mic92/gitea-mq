package gitcache

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Mic92/gitea-mq/internal/forge"
)

// BuildLinear implements forge.LinearBuilder.
func (g *Cache) BuildLinear(ctx context.Context, url string, auth Auth, owner, repo, base string, picks []forge.Pick, branch string) (tip string, steps []forge.MergeStep, err error) {
	baseRef := "refs/heads/" + base
	steps = make([]forge.MergeStep, len(picks))
	err = g.WithRepo(ctx, url, auth, owner, repo, []string{"+" + baseRef + ":" + baseRef}, func(run Run) error {
		current := baseRef
		for i, p := range picks {
			sha, conflict, err := replay(run, current, p)
			steps[i] = forge.MergeStep{Conflict: conflict, Err: err}
			if sha != "" {
				current, tip = sha, sha
			}
		}
		if tip == "" {
			return nil
		}
		out, err := run("push", "--porcelain", "origin", "+"+tip+":refs/heads/"+branch)
		if summary, reason, ok := PushRejection(out); err != nil && ok && summary == "[remote rejected]" {
			return &forge.PushDeniedError{Branch: branch, Message: reason}
		}
		return err
	})
	return tip, steps, err
}

// replay squashes p onto base. A single commit keeps its message. For several,
// the message is the PR title followed by a list of them, as on GitHub.
func replay(run Run, base string, p forge.Pick) (sha string, conflict bool, err error) {
	// Fetched separately so that a missing head only fails this PR.
	if _, err := run("fetch", "--quiet", "--filter=blob:none", "origin", p.Head); err != nil {
		return "", false, err
	}
	tree, _, err := mergeTree(run, base, p.Head)
	if err != nil || tree == "" {
		return "", err == nil, err
	}
	baseTree, err := run("rev-parse", base+"^{tree}")
	if err != nil {
		return "", false, err
	}
	out, err := run("rev-list", "--reverse", "--no-merges", base+".."+p.Head)
	if err != nil {
		return "", false, err
	}
	commits := strings.Fields(out)
	if len(commits) == 0 || tree == strings.TrimSpace(baseTree) {
		return "", false, errors.New("the target branch already contains these changes")
	}

	out, err = run("log", "-1", "--format=%an%x00%ae%x00%B", commits[0])
	if err != nil {
		return "", false, err
	}
	meta := strings.SplitN(out, "\x00", 3)
	name, email, msg := meta[0], meta[1], meta[2]
	if len(commits) > 1 {
		subjects, err := run("log", "--reverse", "--no-merges", "--format=* %s", base+".."+p.Head)
		if err != nil {
			return "", false, err
		}
		msg = fmt.Sprintf("%s (#%d)\n\n%s", p.Title, p.Number, subjects)
	}
	out, err = run("-c", "author.name="+name, "-c", "author.email="+email,
		"commit-tree", tree, "-p", base, "-m", strings.TrimSpace(msg))
	return strings.TrimSpace(out), false, err
}
