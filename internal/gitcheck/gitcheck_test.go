package gitcheck_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/philmcc/pgengram/internal/evalfixture"
	"github.com/philmcc/pgengram/internal/gitcheck"
)

func buildFixture(t *testing.T) *evalfixture.Repository {
	t.Helper()
	repository, err := evalfixture.Build(t.TempDir())
	if err != nil {
		t.Fatalf("build fixture: %v", err)
	}
	return repository
}

func checkoutAt(t *testing.T, repository *evalfixture.Repository, snapshotName string) gitcheck.Checkout {
	t.Helper()
	destination := filepath.Join(t.TempDir(), "clone")
	if err := repository.CloneAt(destination, snapshotName); err != nil {
		t.Fatalf("clone: %v", err)
	}
	return gitcheck.Checkout{Directory: destination}
}

func TestAssessVerdictsAcrossFixtureHistory(t *testing.T) {
	repository := buildFixture(t)
	ctx := context.Background()
	builderPaths := []string{"report/builder.go", "report/builder_large_test.go"}
	cases := []struct {
		name           string
		snapshot       string
		recordedCommit string
		recordedPaths  []string
		wantVerdict    string
		wantApplies    bool
	}{
		{"same revision applies", "failing_test", repository.Commits["failing_test"], builderPaths, "same_revision", true},
		{"unrelated README edit keeps evidence relevant", "readme_edit", repository.Commits["failing_test"], builderPaths, "paths_unchanged", true},
		{"recorded path changed means stale", "cap_removed", repository.Commits["failing_test"], builderPaths, "paths_changed", false},
		{"diverged branch does not contain the work", "legacy_branch", repository.Commits["failing_test"], builderPaths, "diverged", false},
		{"reverted commit needs revalidation", "dependency_revert", repository.Commits["dependency_bump"], []string{"deps.lock"}, "reverted", false},
		{"no recorded paths and changes means unscoped", "readme_edit", repository.Commits["failing_test"], nil, "changed_unscoped", false},
		{"short commit prefix resolves", "failing_test", repository.Commits["failing_test"][:12], builderPaths, "same_revision", true},
		{"commit missing from checkout is unknown", "failing_test", "0123456789abcdef0123456789abcdef01234567", builderPaths, "unknown_commit", false},
		{"no recorded commit is unknown", "failing_test", "", builderPaths, "unknown", false},
		{"option-like commit is never passed to git", "failing_test", "--upload-pack=touch /tmp/x", builderPaths, "unknown", false},
		{"directory path matches files below it", "cap_removed", repository.Commits["failing_test"], []string{"report/"}, "paths_changed", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			checkout := checkoutAt(t, repository, testCase.snapshot)
			verdict := checkout.Assess(ctx, testCase.recordedCommit, testCase.recordedPaths)
			if verdict.Verdict != testCase.wantVerdict || verdict.StillApplies != testCase.wantApplies {
				t.Fatalf("got verdict=%s applies=%v detail=%q", verdict.Verdict, verdict.StillApplies, verdict.Detail)
			}
		})
	}
}

func TestHeadOutsideRepositoryFails(t *testing.T) {
	if _, _, err := (gitcheck.Checkout{Directory: t.TempDir()}).Head(context.Background()); err == nil {
		t.Fatal("expected an error outside a git repository")
	}
}

func TestWorkingStateCountsUncommittedFilesAndUnpushedCommits(t *testing.T) {
	runGit := func(directory string, arguments ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, arguments...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", arguments, err, output)
		}
	}
	root := t.TempDir()
	origin, clone := filepath.Join(root, "origin.git"), filepath.Join(root, "clone")
	runGit(root, "init", "-q", "--bare", "-b", "main", origin)
	runGit(root, "clone", "-q", origin, clone)
	runGit(clone, "commit", "-q", "--allow-empty", "-m", "first")
	runGit(clone, "push", "-q", "-u", "origin", "HEAD")
	runGit(clone, "commit", "-q", "--allow-empty", "-m", "second")
	if err := os.WriteFile(filepath.Join(clone, "a name with spaces.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := gitcheck.Checkout{Directory: clone}.WorkingState(context.Background())
	if err != nil || state.UncommittedFiles != 1 || state.UnpushedCommits == nil || *state.UnpushedCommits != 1 {
		t.Fatalf("clone: %v %+v", err, state)
	}
	runGit(clone, "checkout", "-q", "-b", "local-only")
	if state, err = (gitcheck.Checkout{Directory: clone}).WorkingState(context.Background()); err != nil || state.UnpushedCommits != nil {
		t.Fatalf("no upstream: %v %+v", err, state)
	}
	if _, err = (gitcheck.Checkout{Directory: root}).WorkingState(context.Background()); err == nil {
		t.Fatal("a folder outside a repository must be an error")
	}
}
