package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// Options selects the Git revisions and the dependency files to retain.
type Options struct {
	Base             string
	Range            string
	IncludeUnchanged bool // populate Inventory for dependency browsing and scans
	Env              Env  // process environment for Git, Go, and workspaces
}

// Comparison describes the two dependency states compared in a session.
type Comparison struct {
	Range        string // original -range expression, empty for working-tree comparisons
	Base         string // base revision label (default "HEAD")
	Target       string // target revision label, empty for the working tree
	MergeBase    bool   // true for three-dot (A...B) comparisons
	BaseCommit   string // resolved base or merge-base commit hash when available
	TargetCommit string // resolved target commit hash when comparing a revision
}

// RangeSpec is a parsed base..target or base...target revision range.
type RangeSpec struct {
	Base      string
	Target    string
	MergeBase bool
}

// ParseRange validates a Git revision range with explicit endpoints.
func ParseRange(spec string) (RangeSpec, error) {
	if strings.Contains(spec, "....") {
		return RangeSpec{}, fmt.Errorf("invalid revision range %q: expected <base>..<target> or <base>...<target>", spec)
	}
	var left, right string
	var mergeBase, ok bool
	if left, right, ok = strings.Cut(spec, "..."); ok {
		mergeBase = true
	} else if left, right, ok = strings.Cut(spec, ".."); !ok {
		return RangeSpec{}, fmt.Errorf("invalid revision range %q: expected <base>..<target> or <base>...<target>", spec)
	}
	if left == "" || right == "" || strings.TrimSpace(left) != left || strings.TrimSpace(right) != right {
		return RangeSpec{}, fmt.Errorf("invalid revision range %q: specify both endpoints (for example, main..feature or main...feature)", spec)
	}
	if strings.Contains(left, "..") || strings.Contains(right, "..") || strings.HasSuffix(left, ".") || strings.HasPrefix(right, ".") {
		return RangeSpec{}, fmt.Errorf("invalid revision range %q: expected <base>..<target> or <base>...<target>", spec)
	}
	return RangeSpec{Base: left, Target: right, MergeBase: mergeBase}, nil
}

// snapshot captures one side of a dependency comparison.
type snapshot struct {
	live     bool             // true only for the live working tree
	rel      string           // project root relative to the Git repository
	revision string           // requested revision label (empty for working tree)
	commit   string           // resolved commit hash when available
	tree     string           // resolved Git tree hash (empty for live working tree or unborn base)
	source   dependencySource // vendorSource, generatedSource, or emptySource
	manifest string           // "go.mod" or "go.work" when generated
}

// repoSlashPath joins repo-relative directory rel and name with forward slashes
// for Git pathspecs.
func repoSlashPath(rel, name string) string {
	rel = filepath.ToSlash(rel)
	if rel == "" || rel == "." {
		return name
	}
	return path.Join(rel, name)
}

// shortHash returns up to the first 7 characters of Git object hash h.
func shortHash(h string) string {
	return h[:min(7, len(h))]
}

// resolveTree pins rev to a Git tree object and its commit hash when rev refers
// to a commit or tag. Resolve the commit first and derive the tree from that
// immutable hash so a moving ref cannot mismatch the reviewed tree and commit.
func (git gitTool) resolveTree(ctx context.Context, repo, rev string, allowUnborn bool) (tree, commit string, err error) {
	ref := cmp.Or(rev, "HEAD")
	out, err := git.output(ctx, repo, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err == nil {
		commit = strings.TrimSpace(string(out))
		treeOut, err := git.output(ctx, repo, "rev-parse", "--verify", "--quiet", "--end-of-options", commit+"^{tree}")
		if err != nil {
			return "", "", fmt.Errorf("resolve Git tree for commit %s: %w", shortHash(commit), err)
		}
		return strings.TrimSpace(string(treeOut)), commit, nil
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	out, err = git.output(ctx, repo, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{tree}")
	if err != nil {
		if allowUnborn && rev == "" && exitCode(err, 1) {
			return "", "", nil // unborn branch
		}
		return "", "", fmt.Errorf("resolve Git revision %q: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), "", nil
}

// resolveCommit resolves rev in repo to its immutable Git commit hash.
func (git gitTool) resolveCommit(ctx context.Context, repo, rev string) (string, error) {
	out, err := git.output(ctx, repo, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve Git commit %q: %w", rev, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// resolveMergeBase finds the unique merge-base commit and tree for leftCommit and rightCommit.
func (git gitTool) resolveMergeBase(ctx context.Context, repo, leftLabel, rightLabel, leftCommit, rightCommit string) (commit, tree string, err error) {
	out, err := git.output(ctx, repo, "merge-base", "--all", "--", leftCommit, rightCommit)
	if err != nil {
		if exitCode(err, 1) {
			return "", "", fmt.Errorf("no common ancestor found between %q and %q; fetch full Git history or use %s..%s to compare them directly", leftLabel, rightLabel, leftLabel, rightLabel)
		}
		return "", "", fmt.Errorf("find merge base between %q and %q: %w", leftLabel, rightLabel, err)
	}
	var bases []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			bases = append(bases, line)
		}
	}
	if len(bases) == 0 {
		return "", "", fmt.Errorf("no common ancestor found between %q and %q; fetch full Git history or use %s..%s to compare them directly", leftLabel, rightLabel, leftLabel, rightLabel)
	}
	if len(bases) > 1 {
		shorts := make([]string, len(bases))
		for i, b := range bases {
			shorts[i] = shortHash(b)
		}
		return "", "", fmt.Errorf("multiple merge bases found between %q and %q (%s); compare an explicit commit range with .. (for example, %s..%s)", leftLabel, rightLabel, strings.Join(shorts, ", "), shorts[0], rightLabel)
	}
	commit = bases[0]
	tree, _, err = git.resolveTree(ctx, repo, commit, false)
	if err != nil {
		return "", "", err
	}
	return commit, tree, nil
}

// resolveComparison resolves Options into pinned base and target snapshots and
// their Comparison metadata.
func (git gitTool) resolveComparison(ctx context.Context, repo string, opts Options) (base, target snapshot, comp Comparison, err error) {
	if opts.Base != "" && opts.Range != "" {
		return base, target, comp, errors.New("cannot use -base and -range together")
	}
	if opts.Range == "" {
		baseLabel := cmp.Or(opts.Base, "HEAD")
		tree, commit, err := git.resolveTree(ctx, repo, opts.Base, true)
		if err != nil {
			return base, target, comp, err
		}
		base = snapshot{revision: baseLabel, commit: commit, tree: tree}
		target = snapshot{live: true}
		comp = Comparison{Base: baseLabel, BaseCommit: commit}
		return base, target, comp, nil
	}
	spec, err := ParseRange(opts.Range)
	if err != nil {
		return base, target, comp, err
	}
	if !spec.MergeBase {
		baseTree, baseCommit, err := git.resolveTree(ctx, repo, spec.Base, false)
		if err != nil {
			return base, target, comp, err
		}
		targetTree, targetCommit, err := git.resolveTree(ctx, repo, spec.Target, false)
		if err != nil {
			return base, target, comp, err
		}
		base = snapshot{revision: spec.Base, commit: baseCommit, tree: baseTree}
		target = snapshot{revision: spec.Target, commit: targetCommit, tree: targetTree}
		comp = Comparison{
			Range: opts.Range, Base: spec.Base, Target: spec.Target,
			BaseCommit: baseCommit, TargetCommit: targetCommit,
		}
		return base, target, comp, nil
	}
	leftCommit, err := git.resolveCommit(ctx, repo, spec.Base)
	if err != nil {
		return base, target, comp, err
	}
	targetCommit, err := git.resolveCommit(ctx, repo, spec.Target)
	if err != nil {
		return base, target, comp, err
	}
	mergeCommit, mergeTree, err := git.resolveMergeBase(ctx, repo, spec.Base, spec.Target, leftCommit, targetCommit)
	if err != nil {
		return base, target, comp, err
	}
	targetTree, _, err := git.resolveTree(ctx, repo, targetCommit, false)
	if err != nil {
		return base, target, comp, err
	}
	base = snapshot{revision: spec.Base, commit: mergeCommit, tree: mergeTree}
	target = snapshot{revision: spec.Target, commit: targetCommit, tree: targetTree}
	comp = Comparison{
		Range: opts.Range, Base: spec.Base, Target: spec.Target, MergeBase: true,
		BaseCommit: mergeCommit, TargetCommit: targetCommit,
	}
	return base, target, comp, nil
}
