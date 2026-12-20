package gitcache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Mic92/gitea-mq/internal/forge"
)

// Committer is the identity of every commit the cache writes.
const Committer = "gitea-mq <gitea-mq@localhost>"

// BuildLinear replays picks onto base in order, one commit per pick, and
// returns the tip. A pick that conflicts or fails is marked in its step and
// the next pick applies to the tip before it; tip is "" when none applied.
// Nothing is pushed.
func BuildLinear(run Run, base string, picks []forge.Pick) (tip string, steps []forge.MergeStep) {
	steps = make([]forge.MergeStep, len(picks))
	current := base
	for i, p := range picks {
		// Heads are fetched one by one so a vanished head SHA fails only its
		// own step, not the whole batch.
		if _, err := run("fetch", "--quiet", "--filter=blob:none", "origin", p.Head); err != nil {
			steps[i].Err = fmt.Errorf("fetch %s: %w", short(p.Head), err)
			continue
		}
		sha, conflict, err := Replay(run, current, p)
		switch {
		case err != nil:
			steps[i].Err = err
		case conflict:
			steps[i].Conflict = true
		default:
			current, tip = sha, sha
		}
	}
	return tip, steps
}

// Replay applies p's changes onto base as one commit whose only parent is
// base: the three-way merge of base and p.Head, recorded without a second
// parent, like a squash merge. A PR of one non-merge commit keeps that
// commit's author, date and message (a cherry-pick); any other PR is squashed
// under "<title> (#<number>)" with its commit subjects and the author of its
// first commit. The committer is always Committer.
func Replay(run Run, base string, p forge.Pick) (sha string, conflict bool, err error) {
	baseSHA, err := revParse(run, base+"^{commit}")
	if err != nil {
		return "", false, err
	}
	all, err := revList(run, "--reverse", baseSHA+".."+p.Head)
	if err != nil {
		return "", false, err
	}
	if len(all) == 0 {
		return "", false, fmt.Errorf("%s is already contained in the target", short(p.Head))
	}
	own, err := revList(run, "--reverse", "--no-merges", baseSHA+".."+p.Head)
	if err != nil {
		return "", false, err
	}
	if len(own) == 0 {
		return "", false, fmt.Errorf("%s has only merge commits on top of the target", short(p.Head))
	}

	tree, _, err := mergeTree(run, baseSHA, p.Head)
	if err != nil {
		return "", false, fmt.Errorf("merge %s: %w", short(p.Head), err)
	}
	if tree == "" {
		return "", true, nil
	}

	header, message, err := readCommit(run, own[0])
	if err != nil {
		return "", false, err
	}
	if len(all) > 1 {
		message, err = squashMessage(run, p, own)
		if err != nil {
			return "", false, err
		}
	}
	var meta []string
	for line := range strings.SplitSeq(header, "\n") {
		if strings.HasPrefix(line, "author ") || strings.HasPrefix(line, "encoding ") {
			meta = append(meta, line)
		}
	}
	if len(meta) == 0 || !strings.HasPrefix(meta[0], "author ") {
		return "", false, fmt.Errorf("commit %s has no author", short(own[0]))
	}
	obj := fmt.Sprintf("tree %s\nparent %s\n%s\ncommitter %s %d +0000\n", tree, baseSHA, meta[0], Committer, time.Now().Unix())
	for _, m := range meta[1:] {
		obj += m + "\n"
	}
	sha, err = writeCommit(run, obj+"\n"+message)
	return sha, false, err
}

// squashMessage is GitHub's default squash message: the PR title and number,
// then one bullet per commit subject.
func squashMessage(run Run, p forge.Pick, commits []string) (string, error) {
	title := p.Title
	if title == "" {
		title = fmt.Sprintf("Pull request #%d", p.Number)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (#%d)\n\n", title, p.Number)
	for _, c := range commits {
		subject, err := run("log", "-1", "--format=%s", c)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "* %s\n", strings.TrimSpace(subject))
	}
	return b.String(), nil
}

// readCommit splits a raw commit object into its header and message.
func readCommit(run Run, sha string) (header, message string, err error) {
	raw, err := run("cat-file", "commit", sha)
	if err != nil {
		return "", "", err
	}
	header, message, _ = strings.Cut(raw, "\n\n")
	return header, message, nil
}

// writeCommit stores a raw commit object; hash-object validates its format.
func writeCommit(run Run, obj string) (string, error) {
	gitDir, err := revParse(run, "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(gitDir, "commit-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(obj); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return revParseOut(run("hash-object", "-t", "commit", "-w", filepath.Clean(f.Name())))
}

func revParse(run Run, rev string) (string, error) {
	return revParseOut(run("rev-parse", rev))
}

func revParseOut(out string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func revList(run Run, args ...string) ([]string, error) {
	out, err := run(append([]string{"rev-list"}, args...)...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// BuildLinearBranch fetches base, replays picks onto it (BuildLinear) and
// force-pushes the result to branch, which gitea-mq owns, exactly once, so
// CI starts one run for the batch. Nothing is pushed when no pick applied. A
// push the server refuses is a *forge.PushDeniedError carrying its reason.
func (g *Cache) BuildLinearBranch(ctx context.Context, url string, auth *Auth, owner, repo, base string, picks []forge.Pick, branch string) (tip string, steps []forge.MergeStep, err error) {
	refs := []string{"+refs/heads/" + base + ":refs/heads/" + base}
	err = g.WithRepo(ctx, url, auth, owner, repo, refs, func(run Run) error {
		tip, steps = BuildLinear(run, "refs/heads/"+base, picks)
		if tip == "" {
			return nil
		}
		out, err := run("push", "--porcelain", "origin", "+"+tip+":refs/heads/"+branch)
		if err == nil {
			return nil
		}
		if summary, reason, ok := PushRejection(out); ok && summary == "[remote rejected]" {
			return &forge.PushDeniedError{Branch: branch, Message: reason}
		}
		return fmt.Errorf("push %s: %w", branch, err)
	})
	if err != nil {
		return "", nil, err
	}
	return tip, steps, nil
}
