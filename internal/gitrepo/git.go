// Package gitrepo inspects local Git repositories without modifying the working tree
// or checking out branches, using `git show`, `git diff`, `git merge-base`, and `git merge-tree`.
package gitrepo

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// Repo wraps a local Git repository path for read-only inspection.
type Repo struct {
	Path string
}

// Open validates that `path` is inside a Git repository and returns a Repo handle.
func Open(path string) (*Repo, error) {
	r := &Repo{Path: path}
	top, err := r.run("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("not a git repository (%s): %w", path, err)
	}
	r.Path = strings.TrimSpace(top)
	return r, nil
}

// DefaultBaseBranch detects `main` or `master` (or falls back to current HEAD branch).
func (r *Repo) DefaultBaseBranch() string {
	for _, cand := range []string{"main", "master"} {
		if _, err := r.run("rev-parse", "--verify", "--quiet", cand); err == nil {
			return cand
		}
	}
	out, err := r.run("rev-parse", "--abbrev-ref", "HEAD")
	if err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	return "main"
}

// ListFeatureBranches returns all local branch names excluding `baseBranch`.
func (r *Repo) ListFeatureBranches(baseBranch string) ([]string, error) {
	out, err := r.run("for-each-ref", "--format=%(refname:short)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || name == baseBranch {
			continue
		}
		branches = append(branches, name)
	}
	return branches, nil
}

// MergeBase returns the common ancestor commit SHA of `a` and `b`.
func (r *Repo) MergeBase(a, b string) (string, error) {
	out, err := r.run("merge-base", a, b)
	if err != nil {
		return "", fmt.Errorf("merge-base %s %s: %w", a, b, err)
	}
	return strings.TrimSpace(out), nil
}

// FileChange describes a file changed between two refs.
type FileChange struct {
	Status string // A, M, D, R
	Path   string
}

// DiffFiles returns the list of files added, modified, or deleted between `baseRef` and `headRef`.
func (r *Repo) DiffFiles(baseRef, headRef string) ([]FileChange, error) {
	out, err := r.run("diff", "--name-status", "--no-renames", baseRef, headRef)
	if err != nil {
		return nil, fmt.Errorf("diff %s..%s: %w", baseRef, headRef, err)
	}
	var changes []FileChange
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		changes = append(changes, FileChange{
			Status: strings.TrimSpace(parts[0]),
			Path:   strings.TrimSpace(parts[1]),
		})
	}
	return changes, nil
}

// ShowFile reads the exact contents of `filePath` at `ref` without checking out `ref`.
// Returns `(content, true, nil)` if present, or `("", false, nil)` if the file does not exist at `ref`.
func (r *Repo) ShowFile(ref, filePath string) (string, bool, error) {
	cmd := exec.Command("git", "-C", r.Path, "show", fmt.Sprintf("%s:%s", ref, filePath))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if strings.Contains(msg, "does not exist") || strings.Contains(msg, "exists on disk, but not in") || strings.Contains(msg, "invalid object name") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("git show %s:%s: %s", ref, filePath, strings.TrimSpace(msg))
	}
	return stdout.String(), true, nil
}

// ListFiles returns all tracked file paths in `ref` without checking out `ref`.
func (r *Repo) ListFiles(ref string) ([]string, error) {
	out, err := r.run("ls-tree", "-r", "--name-only", ref)
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s: %w", ref, err)
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.TrimSpace(line); f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// HasCleanMerge runs `git merge-tree --write-tree branchA branchB` in memory (zero working-tree changes)
// to test whether Git itself reports zero text merge conflicts between `branchA` and `branchB`.
// Falls back to legacy 3-way `git merge-tree <base> <a> <b>` on Git < 2.38.
func (r *Repo) HasCleanMerge(branchA, branchB string) bool {
	cmd := exec.Command("git", "-C", r.Path, "merge-tree", "--write-tree", branchA, branchB)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true
	}
	errMsg := strings.ToLower(stderr.String())
	if strings.Contains(errMsg, "unrecognized") || strings.Contains(errMsg, "unknown option") || strings.Contains(errMsg, "usage:") {
		base, mbErr := r.MergeBase(branchA, branchB)
		if mbErr != nil {
			return false
		}
		legacy := exec.Command("git", "-C", r.Path, "merge-tree", base, branchA, branchB)
		var out bytes.Buffer
		legacy.Stdout = &out
		if legacy.Run() != nil {
			return false
		}
		return !strings.Contains(out.String(), "<<<<<<<")
	}
	return false
}

func (r *Repo) run(args ...string) (string, error) {
	fullArgs := append([]string{"-C", r.Path}, args...)
	cmd := exec.Command("git", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
