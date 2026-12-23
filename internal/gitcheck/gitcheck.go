// Package gitcheck compares recorded source revisions with a local checkout.
// Git ancestry and changed paths are signals only. The package runs a fixed
// set of read-only git subcommands; it never executes anything found in
// memory, and recorded commits are validated as hex before use.
package gitcheck

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/philmcc/pgengram"
)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// Checkout is a local git working tree.
type Checkout struct {
	Directory string
}

func (c Checkout) git(ctx context.Context, arguments ...string) (string, error) {
	fullArguments := append([]string{"-C", c.Directory, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, arguments...)
	command := exec.CommandContext(ctx, "git", fullArguments...)
	command.Env = environmentWithoutGitRedirects()
	var standardOutput, standardError bytes.Buffer
	command.Stdout, command.Stderr = &standardOutput, &standardError
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w", arguments[0], err)
	}
	return strings.TrimSpace(standardOutput.String()), nil
}

// Head returns the current commit and branch ("" when detached).
func (c Checkout) Head(ctx context.Context) (commit string, branch string, err error) {
	commit, err = c.git(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", err
	}
	branch, branchErr := c.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if branchErr != nil {
		branch = ""
	}
	return commit, branch, nil
}

// WorkingState is what a checkout holds that others cannot see yet.
type WorkingState struct {
	UncommittedFiles int
	// UnpushedCommits is nil when the branch follows no remote branch.
	UnpushedCommits *int
}

// WorkingState counts changed and untracked files (a new folder counts once)
// and commits the followed branch does not have. It takes no lock, so it does
// not get in the way of a git command the agent runs.
func (c Checkout) WorkingState(ctx context.Context) (WorkingState, error) {
	output, err := c.git(ctx, "--no-optional-locks", "status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--ignore-submodules=dirty")
	if err != nil {
		return WorkingState{}, err
	}
	var state WorkingState
	for _, line := range splitLines(output) {
		if ahead, isTracking := strings.CutPrefix(line, "# branch.ab +"); isTracking {
			ahead, _, _ = strings.Cut(ahead, " ")
			if commits, err := strconv.Atoi(ahead); err == nil {
				state.UnpushedCommits = &commits
			}
		} else if !strings.HasPrefix(line, "#") {
			state.UncommittedFiles++
		}
	}
	return state, nil
}

// Assess compares a recorded commit and the paths a record depends on with
// the checkout's HEAD.
func (c Checkout) Assess(ctx context.Context, recordedCommit string, recordedPaths []string) pgengram.Applicability {
	verdict := pgengram.Applicability{RecordedCommit: recordedCommit}
	if recordedCommit == "" {
		verdict.Verdict, verdict.Detail = "unknown", "No source revision was recorded; verify against the current code."
		return verdict
	}
	if !commitPattern.MatchString(recordedCommit) {
		verdict.Verdict, verdict.Detail = "unknown", "The recorded source revision is not a commit id."
		return verdict
	}
	head, _, err := c.Head(ctx)
	if err != nil {
		verdict.Verdict, verdict.Detail = "unknown", "The current checkout could not be read."
		return verdict
	}
	verdict.Head = head
	fullRecordedCommit, err := c.git(ctx, "rev-parse", "--verify", "--quiet", recordedCommit+"^{commit}")
	if err != nil {
		verdict.Verdict = "unknown_commit"
		verdict.Detail = "The recorded commit is not in this checkout. Fetch it or treat the record as unverified here."
		return verdict
	}
	if fullRecordedCommit == head {
		verdict.Verdict, verdict.StillApplies = "same_revision", true
		verdict.Detail = "Recorded at the current commit."
		return verdict
	}
	if _, err := c.git(ctx, "merge-base", "--is-ancestor", fullRecordedCommit, head); err != nil {
		verdict.Verdict = "diverged"
		verdict.Detail = "The recorded commit is not an ancestor of HEAD. This branch may not contain that work; verify ancestry and rerun the test before crediting it."
		return verdict
	}
	if c.isReverted(ctx, fullRecordedCommit, head) {
		verdict.Verdict = "reverted"
		verdict.Detail = "A later commit reverts the recorded commit. Earlier results for it need revalidation."
		return verdict
	}
	changedOutput, err := c.git(ctx, "diff", "--name-only", fullRecordedCommit, head)
	if err != nil {
		verdict.Verdict, verdict.Detail = "unknown", "Changed paths could not be computed."
		return verdict
	}
	changedFiles := splitLines(changedOutput)
	if len(recordedPaths) == 0 {
		if len(changedFiles) == 0 {
			verdict.Verdict, verdict.StillApplies = "paths_unchanged", true
			verdict.Detail = "HEAD differs but no files changed."
			return verdict
		}
		verdict.Verdict = "changed_unscoped"
		verdict.ChangedPaths = capList(changedFiles, 10)
		verdict.Detail = "HEAD moved and the record lists no paths. Inspect the diff before relying on it."
		return verdict
	}
	relevantChanges := intersectPaths(changedFiles, recordedPaths)
	if len(relevantChanges) == 0 {
		verdict.Verdict, verdict.StillApplies = "paths_unchanged", true
		verdict.Detail = "HEAD moved but none of the recorded paths changed."
		return verdict
	}
	verdict.Verdict = "paths_changed"
	verdict.ChangedPaths = capList(relevantChanges, 10)
	verdict.Detail = "Recorded paths changed since this was recorded. Inspect the current implementation and rerun the test; do not reapply the earlier fix unchecked."
	return verdict
}

// isReverted reports whether a commit after recorded reverts it, using git's
// standard "This reverts commit <sha>" trailer.
func (c Checkout) isReverted(ctx context.Context, fullRecordedCommit, head string) bool {
	logOutput, err := c.git(ctx, "log", "--format=%B%x00", fullRecordedCommit+".."+head)
	if err != nil {
		return false
	}
	return strings.Contains(logOutput, "This reverts commit "+fullRecordedCommit)
}

func splitLines(output string) []string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func capList(items []string, maximum int) []string {
	sort.Strings(items)
	if len(items) > maximum {
		return items[:maximum]
	}
	return items
}

// intersectPaths returns changed files that equal a recorded path or lie
// under a recorded directory.
func intersectPaths(changedFiles, recordedPaths []string) []string {
	var matches []string
	for _, changedFile := range changedFiles {
		for _, recordedPath := range recordedPaths {
			normalised := strings.TrimSuffix(strings.TrimPrefix(recordedPath, "./"), "/")
			if normalised == "" {
				continue
			}
			if changedFile == normalised || strings.HasPrefix(changedFile, normalised+"/") {
				matches = append(matches, changedFile)
				break
			}
		}
	}
	return matches
}

// environmentWithoutGitRedirects drops inherited variables that would make
// git read a different repository than the checkout directory.
func environmentWithoutGitRedirects() []string {
	var environment []string
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GIT_DIR=") || strings.HasPrefix(entry, "GIT_WORK_TREE=") ||
			strings.HasPrefix(entry, "GIT_COMMON_DIR=") || strings.HasPrefix(entry, "GIT_INDEX_FILE=") {
			continue
		}
		environment = append(environment, entry)
	}
	return environment
}
